let scheduleLogsSequence = 0;

export function scheduleQuery(job) {
  const kind = job.kind === 'module_cron' ? 'module_cron' : 'agent';
  const fields = {kind, id: job.id};
  if (kind === 'agent') fields.session_id = job.session_id;
  else fields.owner = job.owner?.id || job.owner;
  return Object.entries(fields).map(([key, value]) => `${key}=${encodeURIComponent(value || '')}`).join('&');
}

// Owns only presentation and read-only requests. Epochs isolate late responses
// after closing, switching tasks or disposing the conversation panel.
export function createScheduleLogs({api, t, fallbackFocus}) {
  let dialog, title, subtitle, hint, refreshButton, closeButton, body, pageStatus;
  let selected = null, previousFocus = null, epoch = 0, disposed = false;
  let loading = false, error = '', result = null;
  let loadingMore = false, moreError = '', moreWarning = '', nextCursor = '';
  const expanded = new Set(), runIDs = new Set(), loadedCursors = new Set();
  const pageSize = 20;
  const node = (tag, cls, parent, value) => {
    const el = document.createElement(tag); el.className = cls;
    if (value !== undefined) el.textContent = value;
    parent?.appendChild(el); return el;
  };
  const text = (key, fallback) => t(key, fallback);
  function close() {
    if (!selected) return;
    selected = null; epoch++; loading = false; loadingMore = false;
    if (dialog.open && dialog.close) dialog.close();
    else dialog.removeAttribute('open');
    const focus = previousFocus?.isConnected ? previousFocus : fallbackFocus?.();
    if (focus?.isConnected) focus.focus({preventScroll: true});
    previousFocus = null;
  }
  function ensureDialog() {
    if (dialog) return;
    dialog = node('dialog', 'modal-panel schedule-logs-dialog', document.body);
    dialog.setAttribute('aria-modal', 'true');
    const headingID = `scheduleLogsTitle${++scheduleLogsSequence}`;
    dialog.setAttribute('aria-labelledby', headingID);
    const header = node('header', 'modal-header', dialog);
    const heading = node('div', 'schedule-logs-heading', header);
    title = node('h2', '', heading); title.id = headingID;
    subtitle = node('p', 'muted', heading);
    closeButton = node('button', 'modal-close', header, '×'); closeButton.type = 'button';
    closeButton.addEventListener('click', close);
    const toolbar = node('div', 'schedule-logs-toolbar', dialog);
    hint = node('p', 'muted', toolbar);
    refreshButton = node('button', 'btn btn--sm', toolbar); refreshButton.type = 'button';
    refreshButton.addEventListener('click', () => void refresh());
    body = node('div', 'modal-body schedule-logs-body', dialog);
    body.addEventListener('scroll', () => maybeLoadMore());
    dialog.addEventListener('cancel', event => { event.preventDefault(); close(); });
    dialog.addEventListener('close', () => { if (!dialog.open) close(); });
    dialog.addEventListener('keydown', event => {
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(); }
      if (event.key !== 'Tab') return;
      // Native inertness excludes the workspace; wrap the endpoints explicitly
      // so keyboard focus cannot move into browser chrome on desktop webviews.
      const focusable = [...dialog.querySelectorAll('button, summary')].filter(el => !el.disabled && el.getClientRects().length);
      const first = focusable[0], last = focusable.at(-1);
      if (event.shiftKey && document.activeElement === first || !event.shiftKey && document.activeElement === last) {
        event.preventDefault(); (event.shiftKey ? last : first)?.focus({preventScroll: true});
      }
    });
    // A backdrop click is retargeted to the native dialog. Padding inside the
    // panel is not a backdrop, so only coordinates outside its box dismiss it.
    dialog.addEventListener('click', event => {
      if (event.target !== dialog) return;
      const box = dialog.getBoundingClientRect();
      if (event.clientX < box.left || event.clientX > box.right || event.clientY < box.top || event.clientY > box.bottom) close();
    });
  }
  function stateLabel(state) {
    const keys = {completed:'agent.plan_completed', success:'agent.plan_completed', ok:'agent.plan_completed',
      failed:'engine.status_error', error:'engine.status_error', running:'apps.state_running',
      waiting:'agent.plan_pending', accepted:'agent.memory_queued', queued:'agent.memory_queued', pending:'agent.plan_pending',
      quota_wait:'agent.quota_pending', stopping:'agent.memory_cancelling', interrupted:'chat.interrupted',
      canceled:'agent.memory_cancelled', cancelled:'agent.memory_cancelled', unknown:'agent.schedule_logs_unknown'};
    return keys[state] ? t(keys[state]) : String(state || '—');
  }
  function timeLabel(value) {
    if (!value) return '';
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? '' : date.toLocaleString(document.documentElement?.lang || 'en');
  }
  function pretty(value, format) {
    if (value == null) return '';
    if (typeof value !== 'string') return JSON.stringify(value, null, 2);
    if (format === 'json' || /^[\s]*[\[{]/.test(value)) {
      try { return JSON.stringify(JSON.parse(value), null, 2); } catch {}
    }
    return value;
  }
  function details(parent, cls, key, label) {
    const el = node('details', cls, parent); el.open = expanded.has(key);
    const summary = node('summary', '', el, label); summary.dataset.focusKey = key;
    el.addEventListener('toggle', () => { if (el.open) expanded.add(key); else expanded.delete(key); });
    return el;
  }
  function payload(parent, run, key) {
    for (const [field, label, empty] of [['request','chat.tool_request','chat.tool_no_request'], ['response','chat.tool_response','chat.tool_no_response'], ['error','engine.status_error','']]) {
      if (field === 'error' && !run.error) continue;
      const section = details(parent, 'schedule-log-field', `${key}:${field}`, t(label));
      node('pre', '', section, pretty(run[field], run[`${field}_format`]) || (empty ? t(empty) : ''));
    }
    if (run.truncated_fields?.length) node('p', 'muted', parent, text('agent.schedule_logs_truncated', 'Some details were shortened.'));
  }
  function renderRun(run, index) {
    const key = `run:${run.id || index}`;
    const entry = details(body, 'schedule-run', key, '');
    if (pageStatus?.parentNode === body) body.insertBefore(entry, pageStatus);
    if (run.id) entry.dataset.runId = run.id;
    const summary = entry.firstChild;
    const started = timeLabel(run.started_at), finished = timeLabel(run.finished_at), attempt = timeLabel(run.last_attempt_at);
    const dates = node('span', 'schedule-run-times', summary);
    node('time', '', dates, started || (attempt ? `${text('agent.schedule_logs_attempt', 'Start attempt')}: ${attempt}` : finished ? `${t('agent.schedule_last')}: ${finished}` : text('agent.schedule_logs_unknown_time', 'Time unavailable')));
    if (finished && (started || attempt)) node('time', 'muted', dates, `→ ${finished}`);
    const badge = node('span', 'schedule-run-state', summary, stateLabel(run.state)); badge.dataset.state = run.state;
    const content = node('div', 'schedule-run-content', entry); payload(content, run, key);
  }
  function renderPageStatus() {
    if (!selected || !pageStatus) return;
    body.setAttribute('aria-busy', String(loading || loadingMore));
    pageStatus.replaceChildren();
    const count = result?.runs.filter(run => run.source !== 'scheduler_snapshot').length || 0;
    if (loadingMore) { const notice = node('p', 'schedule-logs-notice muted', pageStatus, t('home.loading')); notice.setAttribute('role', 'status'); }
    if (moreError) {
      const notice = node('div', 'schedule-logs-notice schedule-logs-error', pageStatus); notice.setAttribute('role', 'alert');
      node('strong', '', notice, text('agent.schedule_logs_load_error', 'Could not load run history.'));
      node('p', '', notice, moreError);
      const retry = node('button', 'btn btn--sm schedule-logs-retry', notice, t('modal.retry')); retry.type = 'button';
      retry.addEventListener('click', () => void loadMore(true));
    }
    if (!count && !loading && !loadingMore && !error && !moreError && !nextCursor) node('p', 'schedule-logs-notice muted', pageStatus, text('agent.schedule_logs_empty', 'No recorded runs yet.'));
    if (moreWarning) node('p', 'schedule-logs-notice muted', pageStatus, moreWarning);
    if (result?.has_more) {
      node('p', 'schedule-logs-notice muted', pageStatus, text('agent.schedule_logs_more', 'Showing the latest {count} runs.').replace('{count}', String(count)));
    }
  }
  function render() {
    if (!selected) return;
    title.textContent = text('agent.schedule_logs_title', 'Run history');
    subtitle.textContent = selected.title || selected.session_title || selected.id;
    hint.textContent = text('agent.schedule_logs_hint', 'Saved runs and the latest known task status. Earlier runs may not be available.');
    closeButton.title = t('agent.close'); closeButton.setAttribute('aria-label', closeButton.title);
    refreshButton.textContent = t('modal.refresh'); refreshButton.disabled = loading;
    body.setAttribute('aria-busy', String(loading || loadingMore));
    const focusKey = document.activeElement?.dataset?.focusKey, scrollTop = body.scrollTop;
    body.replaceChildren();
    if (loading) { const notice = node('p', 'schedule-logs-notice muted', body, t('home.loading')); notice.setAttribute('role', 'status'); }
    if (error) {
      const notice = node('div', 'schedule-logs-notice schedule-logs-error', body); notice.setAttribute('role', 'alert');
      node('strong', '', notice, text('agent.schedule_logs_load_error', 'Could not load run history.'));
      node('p', '', notice, error);
    }
    if (result?.warning) node('p', 'schedule-logs-notice muted', body, result.warning);
    const runs = Array.isArray(result?.runs) ? result.runs : [];
    for (const run of runs.filter(run => run.source === 'scheduler_snapshot')) {
      const current = node('section', 'schedule-logs-current', body);
      node('h3', '', current, text('agent.schedule_logs_current', 'Current task status'));
      const badge = node('span', 'schedule-run-state', current, stateLabel(run.state)); badge.dataset.state = run.state;
      const started = timeLabel(run.started_at), finished = timeLabel(run.finished_at), attempt = timeLabel(run.last_attempt_at);
      node('p', 'muted', current, started || (finished ? `${t('agent.schedule_last')}: ${finished}` : text('agent.schedule_logs_not_started', 'The task has not started.')));
      if (!started && !finished && attempt) node('p', 'muted', current, `${text('agent.schedule_logs_attempt', 'Start attempt')}: ${attempt}`);
      if (run.error) node('p', 'schedule-logs-current-error', current, pretty(run.error));
      payload(current, run, `current:${run.id}`);
    }
    const recorded = runs.filter(run => run.source !== 'scheduler_snapshot');
    for (const [index, run] of recorded.entries()) renderRun(run, index);
    pageStatus = node('div', 'schedule-logs-pagination', body); renderPageStatus();
    body.scrollTop = scrollTop;
    if (focusKey) [...body.querySelectorAll('summary')].find(el => el.dataset.focusKey === focusKey)?.focus({preventScroll: true});
  }
  function pageCursor(data) {
    return typeof data?.next_cursor === 'string' && !loadedCursors.has(data.next_cursor) ? data.next_cursor : '';
  }
  function maybeLoadMore() {
    if (body?.clientHeight > 0 && body.scrollHeight - body.scrollTop - body.clientHeight <= 120) void loadMore();
  }
  async function loadMore(retry = false) {
    if (disposed || !selected || loading || loadingMore || !nextCursor || moreError && !retry) return;
    const token = epoch, job = selected, cursor = nextCursor;
    loadingMore = true; moreError = ''; renderPageStatus();
    try {
      const data = await api('GET', `/api/v1/schedules/runs?${scheduleQuery(job)}&limit=${pageSize}&cursor=${encodeURIComponent(cursor)}`);
      if (token !== epoch || disposed || selected !== job) return;
      const scrollTop = body.scrollTop;
      let index = result.runs.filter(run => run.source !== 'scheduler_snapshot').length;
      // Page boundaries belong to the backend's journal sequence. Preserve
      // displayed rows and their order even if newer runs appear meanwhile.
      for (const run of Array.isArray(data?.runs) ? data.runs : []) {
        if (run.source === 'scheduler_snapshot' || run.id && runIDs.has(run.id)) continue;
        if (run.id) runIDs.add(run.id);
        result.runs.push(run); renderRun(run, index++);
      }
      loadedCursors.add(cursor); nextCursor = pageCursor(data);
      result.has_more = Boolean(data?.has_more);
      moreWarning = data?.warning && data.warning !== result.warning ? data.warning : '';
      body.scrollTop = scrollTop;
    } catch (failure) {
      if (token !== epoch || disposed || selected !== job) return;
      moreError = failure?.message || String(failure);
    } finally {
      if (token === epoch && !disposed && selected === job) {
        loadingMore = false; renderPageStatus(); maybeLoadMore();
      }
    }
  }
  async function refresh() {
    if (disposed || !selected || loading) return;
    const token = ++epoch, job = selected;
    loading = true; error = ''; result = null; loadingMore = false;
    moreError = ''; moreWarning = ''; nextCursor = ''; runIDs.clear(); loadedCursors.clear();
    body.scrollTop = 0; render();
    try {
      const data = await api('GET', `/api/v1/schedules/runs?${scheduleQuery(job)}&limit=${pageSize}`);
      if (token !== epoch || disposed || selected !== job) return;
      result = {...data, runs: []};
      for (const run of Array.isArray(data?.runs) ? data.runs : []) {
        if (run.source !== 'scheduler_snapshot' && run.id) {
          if (runIDs.has(run.id)) continue;
          runIDs.add(run.id);
        }
        result.runs.push(run);
      }
      nextCursor = pageCursor(data);
    } catch (failure) {
      if (token !== epoch || disposed || selected !== job) return;
      error = failure?.message || String(failure);
    } finally {
      if (token === epoch && !disposed && selected === job) { loading = false; render(); maybeLoadMore(); }
    }
  }
  const refreshLabels = () => render();
  document.addEventListener('mdx:lang-changed', refreshLabels);
  return {
    open(job, trigger = document.activeElement) {
      if (disposed) return;
      ensureDialog(); epoch++; selected = {...job}; previousFocus = trigger;
      result = null; error = ''; loading = false; loadingMore = false;
      moreError = ''; moreWarning = ''; nextCursor = ''; runIDs.clear(); loadedCursors.clear();
      expanded.clear(); body.scrollTop = 0; render();
      if (!dialog.open) {
        if (dialog.showModal) dialog.showModal(); else dialog.setAttribute('open', '');
      }
      closeButton.focus({preventScroll: true}); void refresh();
    },
    close,
    dispose() { close(); disposed = true; epoch++; dialog?.remove(); document.removeEventListener('mdx:lang-changed', refreshLabels); }
  };
}
