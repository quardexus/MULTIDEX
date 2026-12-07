import { createSelectPicker } from './select-picker.js';

const quotaIntervals = [5, 15, 30, 60, 120, 240, 480, 1440];
const quotaStates = ['waiting', 'paused', 'retrying', 'blocked', 'resolved', 'cancelled'];
const quotaProviders = {'cli:codex': 'Codex', 'cli:claude': 'Claude Code', 'cli:agy': 'Antigravity'};
let quotaControlID = 0;

export function hasProviderQuota(turn) {
  const wait = turn?.quota_wait;
  return !!wait && typeof wait.id === 'string' && !!wait.id && !!quotaProviders[wait.provider] &&
    quotaStates.includes(wait.state) && ['rate_limit', 'usage_limit', 'quota'].includes(wait.kind);
}

const quotaSettingsValid = value => value && typeof value.auto_continue === 'boolean' &&
  quotaIntervals.includes(value.interval_minutes) && Number.isSafeInteger(value.revision) && value.revision >= 0;

// One retained card per turn; only the host schedules or retries work. A GUI
// reconnect, hidden tab, or repeated snapshot never starts a provider request.
export function createConversationQuota({parent, api, t, current = () => true, refresh = () => {}, preserveLayout = () => () => {}}) {
  let root = null, title, status, reset, controls, checkbox, autoLabel, intervalLabel, select, errorNode, picker;
  let record = null, wait = null, settings = null, pending = null, disabled = false, disposed = false, saveError = '', settingsError = '', painted = '';
  const put = (node, value) => { if (node.textContent !== value) node.textContent = value; };
  const owned = saved => !disposed && record === saved && current(saved);
  const node = (tag, className, parent) => {
    const element = document.createElement(tag); element.className = className; parent.appendChild(element); return element;
  };
  function ensure() {
    if (root) return;
    root = node('div', 'agent-msg agent-msg--warn agent-quota', parent);
    title = node('div', 'agent-quota-title', root); title.setAttribute('role', 'status');
    status = node('div', 'agent-quota-status', root);
    reset = node('div', 'agent-quota-reset', root);
    controls = node('div', 'agent-quota-controls', root);
    const auto = node('label', 'agent-quota-auto', controls);
    checkbox = node('input', '', auto); checkbox.type = 'checkbox';
    autoLabel = node('span', '', auto);
    const interval = node('label', 'agent-quota-interval', controls);
    intervalLabel = node('span', '', interval);
    select = node('select', '', interval); select.id = `agentQuotaInterval${++quotaControlID}`;
    for (const minutes of quotaIntervals) {
      const option = node('option', '', select); option.value = String(minutes);
    }
    picker = createSelectPicker(select);
    errorNode = node('div', 'agent-quota-save-error hidden', root); errorNode.setAttribute('role', 'alert');
    checkbox.addEventListener('change', save); select.addEventListener('change', save);
    document.addEventListener('mdx:lang-changed', languageChanged);
  }
  function formatDate(value) {
    if (!value) return '';
    const date = new Date(value);
    if (!Number.isFinite(date.getTime())) return '';
    return new Intl.DateTimeFormat(document.documentElement.lang || 'en', {month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit'}).format(date);
  }
  function paint(force = false) {
    if (!root || !wait || disposed) return;
    const value = pending?.draft || settings;
    const signature = JSON.stringify([document.documentElement.lang, wait.id, wait.state, wait.provider, wait.kind, wait.message,
      wait.next_retry_at, wait.reset_at, value.auto_continue, value.interval_minutes, disabled, !!pending, saveError, settingsError]);
    if (!force && signature === painted) return;
    painted = signature;
    root.dataset.quotaId = wait.id;
    root.dataset.state = wait.state;
    const settled = ['resolved', 'cancelled'].includes(wait.state);
    root.classList.toggle('agent-quota--settled', settled);
    const headline = settled ? t(`agent.quota_${wait.state}`, wait.state === 'resolved'
      ? 'The limit has cleared. Work has resumed.' : 'Automatic continuation was cancelled.')
      : wait.kind === 'rate_limit' ? t('agent.quota_rate_limit', 'The provider is limiting the request rate.')
        : t('agent.quota_limit', 'Provider usage limit reached.');
    put(title, `${quotaProviders[wait.provider]} · ${headline}`);
    root.title = wait.message || '';
    const retryAt = formatDate(wait.next_retry_at);
    const messages = {
      paused: t('agent.quota_paused', 'Automatic continuation is paused.'),
      retrying: t('agent.quota_retrying', 'Continuing the conversation…'),
      blocked: t('agent.quota_blocked', 'Automatic continuation is unavailable: the previous request’s outcome could not be confirmed.'),
    };
    put(status, settled ? '' : messages[wait.state] || (retryAt
      ? t('agent.quota_next_retry', 'Next attempt: {time}').replace('{time}', retryAt)
      : t('agent.quota_pending', 'Waiting to continue…')));
    status.classList.toggle('hidden', !status.textContent);
    const resetsAt = formatDate(wait.reset_at);
    put(reset, !settled && resetsAt ? t('agent.quota_reset', 'Limit resets: {time}').replace('{time}', resetsAt) : '');
    reset.classList.toggle('hidden', !reset.textContent);
    controls.classList.toggle('hidden', settled || !!settingsError);
    checkbox.checked = value.auto_continue;
    checkbox.disabled = disabled || settled || !!pending;
    select.disabled = disabled || settled || !!pending;
    select.value = String(value.interval_minutes);
    put(autoLabel, t('agent.quota_auto_continue', 'Continue automatically'));
    put(intervalLabel, t('agent.quota_interval', 'Retry interval'));
    select.setAttribute('aria-label', intervalLabel.textContent);
    for (const option of select.children) {
      const minutes = Number(option.value), hours = minutes >= 60;
      put(option, new Intl.NumberFormat(document.documentElement.lang || 'en', {
        style: 'unit', unit: hours ? 'hour' : 'minute', unitDisplay: 'short',
      }).format(hours ? minutes / 60 : minutes));
    }
    picker.sync();
    put(errorNode, settingsError ? t('agent.quota_settings_error', 'Could not read saved retry settings.')
      : saveError ? t('agent.quota_save_error', 'Could not save retry settings. Please try again.') : '');
    errorNode.title = settingsError || saveError;
    errorNode.classList.toggle('hidden', !settingsError && !saveError);
  }
  async function save() {
    const saved = record;
    if (!saved || !owned(saved) || disabled || pending || ['resolved', 'cancelled'].includes(wait.state)) { paint(true); return; }
    const draft = {auto_continue: checkbox.checked, interval_minutes: Number(select.value)};
    if (!quotaIntervals.includes(draft.interval_minutes) || draft.auto_continue === settings.auto_continue && draft.interval_minutes === settings.interval_minutes) { paint(true); return; }
    const request = {draft}; pending = request; saveError = ''; paint();
    try {
      const result = await api('PUT', `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}/quota-settings`, {...draft, expected_revision: settings.revision});
      if (!owned(saved) || pending !== request) return;
      if (!quotaSettingsValid(result)) throw new Error('Invalid quota settings response');
      if (result.revision >= settings.revision) settings = result;
    } catch (error) {
      if (owned(saved) && pending === request) saveError = error.message || String(error);
    } finally {
      if (owned(saved) && pending === request) {
        pending = null; const restore = preserveLayout(root, true); paint(); restore();
        // Re-read on conflicts and uncertain network outcomes; never replay PUT
        // from a snapshot or apply a late response to another conversation.
        try { await refresh(); } catch { /* the conversation reader reports it */ }
      }
    }
  }
  const clear = () => {
    document.removeEventListener('mdx:lang-changed', languageChanged);
    picker?.dispose(); root?.remove(); root = picker = null;
    title = status = reset = controls = checkbox = autoLabel = intervalLabel = select = errorNode = null;
    record = wait = settings = pending = null; saveError = settingsError = painted = '';
  };
  const languageChanged = () => { const restore = preserveLayout(root, true); paint(true); restore(); };
  return {
    update(session, turn, value, options = {}) {
      if (disposed) return false;
      if (!session || !hasProviderQuota(turn)) { if (root) clear(); return false; }
      if (!record || record.session !== session || record.turn !== turn.id || record.id !== turn.quota_wait.id) {
        record = {session, turn: turn.id, id: turn.quota_wait.id}; settings = null; pending = null; saveError = '';
      }
      if (quotaSettingsValid(value) && (!settings || value.revision >= settings.revision)) settings = value;
      settings ||= {auto_continue: true, interval_minutes: 60, revision: 0};
      wait = turn.quota_wait; settingsError = options.settingsError || ''; disabled = !!options.disabled || !!settingsError;
      ensure(); paint(); return true;
    },
    dispose() { disposed = true; clear(); },
  };
}
