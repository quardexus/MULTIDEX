import { createResultsReviewSettings } from './conversation-results-review.js';

// Smart Memory view over the rebuilt, session-owned operation status.
// The backend is the only authority for enablement and committed memory.
let activeView = null;

export function renderConversationMemorySettings(container) {
  activeView?.renderSettings(container);
}

export function createConversationMemory({api, t, composer, session, visible, preserveLayout = () => () => {}}) {
  const resultsReview = createResultsReviewSettings({api, t});
  const make = (tag, className = '') => { const node = document.createElement(tag); node.className = className; return node; };
  const toggle = composer.querySelector('#agentMemoryToggle');
  const autosearchLabel = make('label', 'agent-memory-setting-heading agent-memory-autosearch'), autosearchToggle = make('input'), autosearchText = make('span');
  autosearchToggle.type = 'checkbox'; autosearchToggle.id = 'agentMemoryAutosearch'; autosearchToggle.disabled = true;
  autosearchText.textContent = 'Autosearch'; autosearchLabel.append(autosearchText, autosearchToggle);
  const card = make('section', 'agent-memory hidden'); card.id = 'agentMemory';
  card.setAttribute('aria-labelledby', 'agentMemoryHeading');
  const header = make('div', 'agent-memory-header'), title = make('h3', 'agent-memory-title'); title.id = 'agentMemoryHeading';
  const badge = make('span', 'agent-memory-state'), close = make('button', 'agent-memory-close');
  badge.setAttribute('role', 'status'); close.type = 'button'; close.textContent = '×';
  header.append(title, badge, close);
  const body = make('div', 'agent-memory-body'); body.id = 'agentMemoryBody';
  const overview = make('div', 'agent-memory-overview'), failure = make('div', 'agent-memory-error hidden');
  const failureText = make('div'), retry = make('button', 'btn btn--sm hidden'); retry.type = 'button';
  failure.setAttribute('role', 'status'); failure.append(failureText, retry);
  // Keep the native disclosure and its focus stable while live counters update.
  const log = make('details', 'agent-memory-log'), logTitle = make('summary'), logLabel = make('span'), logCount = make('span', 'agent-memory-call-count');
  const entries = make('div', 'agent-memory-calls'); logTitle.append(logLabel, logCount); log.append(logTitle, entries);
  body.append(overview, failure, log); card.append(header, autosearchLabel, body); composer.before(card);
  let owner = session() || '', epoch = 0, known = false, enabled = false, autosearch = false, pending = false;
  // null: the host has no self-improvement setting and the control is hidden.
  let selfImprovement = null;
  let error = '', operations = [], busy = false, again = false, timer = 0, disposed = false;
  let desiredRoute = null, routePromise = null, confirmedRoute = '', routeError = '', statusError = '', routeEpoch = 0;
  let settings = null, currentVisible = !!visible(), expanded = false, lastOperation = '', lastRevision = '';
  let bodyTop = 0;
  const count = value => Number.isSafeInteger(value) && value >= 0 ? String(value) : '—';
  const active = op => ['queued', 'running', 'selecting', 'applying', 'reflecting', 'committing'].includes(op.state) || op.state === 'completed' && !op.durable;
  const statusProblem = value => value.enabled && typeof value.error === 'string' ? value.error : '';
  const composerVisible = () => currentVisible && !composer.classList.contains('hidden') && !composer.parentNode.classList.contains('agent-history-open');
  function toggleExpanded() {
    if (disposed || !known || !enabled || !composerVisible()) return;
    expanded = !expanded; render();
  }
  toggle.addEventListener('click', toggleExpanded);
  autosearchToggle.addEventListener('change', () => { void setPreference('autosearch', autosearchToggle.checked); });
  close.addEventListener('click', () => { expanded = false; render(); toggle.focus(); });
  card.addEventListener('keydown', event => {
    if (event.key === 'Escape') { event.preventDefault(); expanded = false; render(); toggle.focus(); }
  });
  const retryStatus = async () => { await refresh(); void syncRoute().catch(() => {}); };
  retry.addEventListener('click', () => { void retryStatus(); });
  const metric = (parent, key, value) => {
    const row = make('div', 'agent-memory-metric'), label = make('dt'), text = make('dd');
    label.textContent = t(key); text.textContent = value; row.append(label, text); parent.append(row);
  };
  const duration = ms => Number.isFinite(ms) && ms >= 0
    ? new Intl.NumberFormat(document.documentElement?.lang || 'en', {style: 'unit', unit: 'second', unitDisplay: 'narrow', maximumFractionDigits: 1}).format(ms / 1000) : '—';
  function operationState(op) {
    if (op.state === 'completed' && !op.durable) return t('agent.memory_saving');
    if (op.state === 'need_more_data') return t('agent.memory_no_data');
    return t(({queued: 'agent.memory_queued', running: 'agent.memory_running', selecting: 'agent.memory_running', applying: 'agent.memory_running', reflecting: 'agent.memory_running',
      committing: 'agent.memory_saving', completed: 'agent.memory_complete', failed: 'agent.memory_error', conflict: 'agent.memory_error',
      cancelled: 'agent.memory_cancelled', interrupted: 'agent.memory_cancelled', stale: 'agent.memory_error'})[op.state] || 'agent.memory_unavailable');
  }
  function render() {
    if (disposed) return;
    resultsReview.relabel();
    const availabilityError = enabled ? routeError || statusError : '', problemStatus = error || availabilityError;
    autosearchToggle.checked = known && enabled && autosearch;
    autosearchToggle.disabled = pending || !known || !enabled;
    autosearchLabel.title = t(enabled ? 'agent.memory_autosearch_desc' : 'agent.memory_autosearch_disabled');
    autosearchToggle.title = autosearchLabel.title;
    if (settings?.panel.isConnected !== false) {
      if (settings) {
        settings.toggle.checked = enabled;
        settings.toggle.disabled = pending || !known;
        settings.title.textContent = t('agent.memory_title');
        settings.description.textContent = t('agent.memory_desc');
        const settingStatus = pending ? 'agent.memory_saving' : !known ? error ? 'agent.memory_unavailable' : 'agent.memory_loading' : enabled && problemStatus ? 'agent.memory_unavailable' : '';
        settings.state.textContent = settingStatus ? t(settingStatus) : '';
        settings.state.classList.toggle('hidden', !settingStatus);
        settings.toggle.setAttribute('aria-describedby', settings.description.id);
        settings.error.textContent = problemStatus; settings.error.classList.toggle('hidden', !problemStatus);
        settings.retry.textContent = t('modal.retry'); settings.retry.disabled = pending;
        settings.retry.classList.toggle('hidden', !problemStatus);
        // Self-improvement lives inside Smart Memory: inactive and unchecked
        // while memory is off; its saved choice returns with memory.
        const self = settings.selfImprovement;
        self.row.classList.toggle('hidden', selfImprovement === null);
        self.toggle.checked = known && enabled && selfImprovement === true;
        self.toggle.disabled = pending || !known || !enabled;
        self.title.textContent = t('agent.memory_self_improvement');
        self.description.textContent = t(enabled ? 'agent.memory_self_improvement_desc' : 'agent.memory_self_improvement_disabled');
      }
    }
    // Cursor-only bookkeeping must not replace the last useful memory activity.
    const op = operations.find(active) || operations.find(op => op.trigger !== 'completed_turn' || op.jobs.length ||
      op.commit?.notes?.length || op.error && op.state !== 'need_more_data') || operations[0];
    const available = known && enabled && composerVisible(), show = available && expanded;
    toggle.title = t('agent.memory_title'); toggle.setAttribute('aria-label', toggle.title);
    toggle.setAttribute('aria-expanded', String(show));
    toggle.classList.toggle('agent-memory-toggle--active', !!(available && !problemStatus && op && active(op)));
    if (!show && card.classList.contains('hidden') && toggle.classList.contains('hidden') === !available) return;
    const restore = preserveLayout();
    if (!card.classList.contains('hidden')) {
      bodyTop = body.scrollTop;
    }
    toggle.classList.toggle('hidden', !available);
    card.classList.toggle('hidden', !show);
    if (!show) { restore(); return; }
    title.textContent = t('agent.memory_title'); close.title = t('agent.close'); close.setAttribute('aria-label', close.title);
    const unavailable = !!problemStatus, working = !unavailable && !!op && active(op);
    badge.textContent = unavailable ? t('agent.memory_unavailable') : pending ? t('agent.memory_saving') : op ? operationState(op) : t('agent.memory_ready');
    badge.className = 'agent-memory-state' + (unavailable || op && ['failed', 'conflict', 'stale'].includes(op.state) ? ' agent-memory-state--error' : working ? ' agent-memory-state--active' : '');
    const problem = String(problemStatus || (op?.state !== 'need_more_data' ? op?.error : '') || '').slice(0, 500);
    failureText.textContent = problem; failure.classList.toggle('hidden', !problem);
    retry.textContent = t('modal.retry'); retry.disabled = pending; retry.classList.toggle('hidden', !unavailable);
    overview.replaceChildren(); entries.replaceChildren();
    const jobs = op?.jobs || [];
    const noDataReason = op?.state === 'need_more_data' && op.error;
    log.classList.toggle('hidden', !jobs.length && !noDataReason); logLabel.textContent = t(jobs.length ? 'agent.memory_calls' : 'chat.result_details');
    logCount.textContent = String(jobs.length); logCount.classList.toggle('hidden', !jobs.length);
    if ((op?.id || '') !== lastOperation) { log.open = false; bodyTop = 0; }
    if (!op) {
      const description = make('p', 'agent-memory-empty'); description.textContent = t('agent.memory_idle'); overview.append(description);
      lastOperation = ''; body.scrollTop = bodyTop; restore(); return;
    }
    const heading = make('div', 'agent-memory-operation');
    if (working) { const spinner = make('span', 'btn-spinner'); spinner.setAttribute('aria-hidden', 'true'); heading.append(spinner); }
    const kind = make('span'); kind.textContent = t(op.kind === 'recall' ? 'agent.memory_recall' : 'agent.memory_record'); heading.append(kind); overview.append(heading);
    const route = make('div', 'agent-memory-route'); route.textContent = `${op.provider || '—'} / ${op.model || '—'}`;
    route.title = t('agent.memory_provider') + ': ' + route.textContent; overview.append(route);
    const stats = make('dl', 'agent-memory-stats'); overview.append(stats);
    const current = jobs.find(job => ['queued', 'running'].includes(job.state)) || jobs[jobs.length - 1];
    const progress = current?.live, phase = progress?.phase === 'decode' ? 'streaming' : progress?.phase;
    const started = Date.parse(op.started_at), finished = Date.parse(op.finished_at);
    if (Number.isFinite(started) && (finished >= started || active(op))) {
      metric(stats, 'agent.memory_elapsed', duration(Math.max(0, (finished >= started ? finished : Date.now()) - started)));
    }
    if (working && current?.state === 'running' && progress) {
      const processed = progress.prompt_processed ?? (progress.progress_mode === 'exact' ? 0 : null);
      if (progress.progress_mode === 'exact' && Number.isSafeInteger(progress.prompt_total) && progress.prompt_total > 0 && Number.isSafeInteger(processed) && processed >= 0 && processed <= progress.prompt_total) {
        metric(stats, 'agent.memory_prefill', `${count(processed)} / ${count(progress.prompt_total)}`);
        if (phase === 'prefill') {
          const bar = make('progress', 'agent-memory-progress'); bar.max = progress.prompt_total; bar.value = processed;
          bar.setAttribute('aria-label', t('agent.memory_prefill')); overview.append(bar);
        }
      }
      if (progress.completion_tokens > 0) metric(stats, 'agent.memory_live_output', count(progress.completion_tokens));
    } else if (jobs.length && !active(op)) {
      for (const [field, key] of [['input_tokens', 'agent.memory_input'], ['output_tokens', 'agent.memory_output']]) {
        const values = jobs.map(job => job.result?.usage?.[field]);
        metric(stats, key, values.every(value => Number.isSafeInteger(value) && value >= 0) ? count(values.reduce((sum, value) => sum + value, 0)) : '—');
      }
    }
    if (jobs.length) {
      jobs.forEach((job, index) => {
        const entry = make('div', 'agent-memory-call'), name = make('div', 'agent-memory-call-heading');
        const label = make('span'), state = make('span'), elapsed = make('span');
        label.textContent = `${t('agent.memory_call')} ${index + 1}`; state.textContent = operationState({...job, kind: op.kind});
        elapsed.textContent = duration(job.result?.elapsed_ms); name.append(label, state, elapsed); entry.append(name);
        const metrics = make('dl', 'agent-memory-stats agent-memory-stats--details'); entry.append(metrics);
        const usage = job.result?.usage;
        metric(metrics, 'agent.memory_input', count(usage?.input_tokens));
        metric(metrics, 'agent.memory_output', count(usage?.output_tokens));
        metric(metrics, 'agent.memory_cache_read', count(usage?.cache_read_tokens));
        if (usage?.uncached_input_tokens != null) metric(metrics, 'agent.memory_uncached', count(usage.uncached_input_tokens));
        metric(metrics, 'agent.memory_cache_write', count(usage?.cache_write_tokens));
        metric(metrics, 'agent.memory_usage_source', usage?.source || '—');
        for (const [tokens, duration, key] of [[usage?.uncached_input_tokens, usage?.prefill_duration_ns, 'agent.memory_prefill_actual_rate'],
          [usage?.output_tokens, usage?.decode_duration_ns, 'agent.memory_decode_actual_rate']]) {
          if (Number.isSafeInteger(tokens) && tokens >= 0 && Number.isSafeInteger(duration) && duration > 0) metric(metrics, key, (tokens * 1e9 / duration).toFixed(1));
        }
        if (working && job === current && job.state === 'running' && progress?.progress_mode === 'exact' && Number.isFinite(progress.tokens_per_second) && progress.tokens_per_second > 0) {
          metric(metrics, phase === 'prefill' ? 'agent.memory_prefill_rate' : 'agent.memory_decode_rate', progress.tokens_per_second.toFixed(1));
        }
        entries.append(entry);
      });
    }
    if (noDataReason) { const reason = make('p', 'agent-memory-empty'); reason.textContent = String(noDataReason).slice(0, 1024); entries.append(reason); }
    body.scrollTop = bodyTop;
    lastOperation = op.id; restore();
  }
  function schedule() {
    clearTimeout(timer); timer = 0;
    if (!disposed && !pending && enabled && currentVisible && owner) timer = setTimeout(() => { void refresh(); }, 1500);
  }
  function ownedOperations(value, id) {
    if (!Array.isArray(value) || value.length > 16) throw new Error('Invalid memory operation status');
    // Go status projections encode an empty job slice as null before the first
    // worker and for operations that finish without inference.
    return value.map(op => op && ({...op, jobs: op.jobs ?? []})).filter(op => op && op.session_id === id && typeof op.id === 'string' && typeof op.parent_turn_id === 'string' && Array.isArray(op.jobs) && op.jobs.length <= 16 &&
      op.jobs.every(job => job?.parent_session_id === id && job.parent_turn_id === op.parent_turn_id && job.purpose === `memory_${op.kind}` &&
        job.provider === op.provider && (job.model || '') === (op.model || '')));
  }
  async function refresh() {
    if (disposed || pending || !currentVisible) return;
    const nextOwner = session() || '';
    if (nextOwner !== owner) { owner = nextOwner; epoch++; expanded = false; operations = []; lastOperation = ''; lastRevision = ''; render(); }
    if (busy) { again = true; return; }
    busy = true; const token = epoch, id = owner, routeToken = routeEpoch;
    try {
      const view = await api('GET', '/api/v1/agent/memory' + (id ? `?session_id=${encodeURIComponent(id)}` : ''));
      if (disposed || token !== epoch || id !== (session() || '') || !currentVisible) return;
      if (typeof view?.enabled !== 'boolean' || String(view.session_id || '') !== id) throw new Error('Memory status ownership differs');
      if (view.autosearch !== undefined && typeof view.autosearch !== 'boolean') throw new Error('Invalid memory autosearch setting');
      if (view.self_improvement !== undefined && typeof view.self_improvement !== 'boolean') throw new Error('Invalid self-improvement setting');
      const next = view.enabled && id ? ownedOperations(view.operations, id) : [];
      const becameEnabled = view.enabled && (!known || !enabled);
      known = true; enabled = view.enabled; autosearch = view.autosearch === true; operations = next; error = '';
      selfImprovement = typeof view.self_improvement === 'boolean' ? view.self_improvement : null;
      // A GET begun before a route acknowledgement can describe the old
      // provider. Its preferences/operations remain valid, its warning does not.
      if (routeToken === routeEpoch && (!desiredRoute?.provider || confirmedRoute === JSON.stringify(desiredRoute))) statusError = statusProblem(view);
      if (!enabled) { expanded = false; confirmedRoute = ''; routeError = statusError = ''; }
      if (becameEnabled) void syncRoute().catch(() => {});
      const revision = JSON.stringify([enabled, autosearch, selfImprovement, next, error, statusError]);
      if (revision !== lastRevision || next.some(active)) { lastRevision = revision; render(); }
    } catch (failure) { if (!disposed && token === epoch) { error = failure.message || String(failure); lastRevision = ''; render(); } }
    finally { busy = false; if (again && !disposed) { again = false; queueMicrotask(() => { void refresh(); }); } else schedule(); }
  }
  async function setPreference(key, value) {
    if (disposed || pending) return;
    pending = true; error = ''; epoch++; const token = epoch; clearTimeout(timer); render();
    try {
      let result;
      try { result = await api('PUT', '/api/v1/agent/memory', {[key]: !!value}); }
      catch (failure) {
        // The preference may already be saved when its acknowledgement is lost.
        // Reconcile with one read, without repeating the write or starting work.
        try { result = await api('GET', '/api/v1/agent/memory'); } catch {}
        if (result?.[key] !== !!value || String(result.session_id || '') !== '') throw failure;
      }
      if (disposed) return;
      if (typeof result?.enabled !== 'boolean' || result[key] !== !!value) throw new Error('Memory setting was not confirmed');
      enabled = result.enabled; autosearch = result.autosearch === true; known = true;
      selfImprovement = typeof result.self_improvement === 'boolean' ? result.self_improvement : null;
      // Global preference acknowledgements cannot clear the selected route's
      // availability, but an explicit backend warning must still be shown.
      if (token === epoch && statusProblem(result)) statusError = statusProblem(result);
      if (!enabled) { expanded = false; operations = []; confirmedRoute = ''; routeError = statusError = ''; }
    } catch (failure) { if (!disposed) error = failure.message || String(failure); }
    finally { if (!disposed) { pending = false; render(); if (!error) { void syncRoute().catch(() => {}); void refresh(); } else schedule(); } }
  }
  // Serialize selection acknowledgements: a slow old PUT must never arrive
  // after the latest choice and replace its backend route fence.
  function syncRoute() {
    if (routePromise) return routePromise;
    if (disposed || pending || !known || !enabled || !desiredRoute?.session_id || !desiredRoute.provider) return Promise.resolve();
    routePromise = (async () => {
      while (!disposed && !pending && enabled && desiredRoute?.session_id && desiredRoute.provider) {
        const target = desiredRoute, key = JSON.stringify(target);
        if (target.session_id !== (session() || '') || key === confirmedRoute) return;
        confirmedRoute = ''; // A failed acknowledgement may follow a committed PUT.
        try {
          const result = await api('PUT', `/api/v1/agent/sessions/${encodeURIComponent(target.session_id)}/memory/route`, {provider: target.provider, model: target.model});
          if (disposed) return;
          if (key !== JSON.stringify(desiredRoute) || target.session_id !== (session() || '')) continue;
          if (pending || !enabled) return;
          if (result?.session_id !== target.session_id || typeof result.enabled !== 'boolean') throw new Error('Memory route was not confirmed');
          if (!result.enabled) { enabled = false; expanded = false; operations = []; confirmedRoute = ''; routeError = statusError = ''; render(); return; }
          confirmedRoute = key; routeError = ''; routeEpoch++; statusError = statusProblem(result); render();
        } catch (failure) {
          if (disposed) return;
          if (key !== JSON.stringify(desiredRoute) || target.session_id !== (session() || '')) continue;
          routeError = failure.message || String(failure); render(); throw failure;
        }
      }
    })().finally(() => { routePromise = null; });
    return routePromise;
  }
  const view = {
    refresh,
    routeChanged(route) {
      const next = {session_id: session() || '', provider: String(route?.provider || ''), model: String(route?.model || '')};
      if (JSON.stringify(next) !== JSON.stringify(desiredRoute)) { routeEpoch++; statusError = ''; }
      desiredRoute = next;
      routeError = ''; render(); return syncRoute();
    },
    routeReady: syncRoute,
    changed() { epoch++; routeEpoch++; expanded = false; operations = []; desiredRoute = null; error = ''; routeError = ''; statusError = ''; lastOperation = ''; lastRevision = ''; render(); void refresh(); },
    visibilityChanged() {
      const next = !!visible();
      // The chat panel calls this on every render. Re-render only when the
      // toggle's availability flipped (mode or composer change); memory
      // content has its own refresh.
      if (next === currentVisible) { if ((known && enabled && composerVisible()) === toggle.classList.contains('hidden')) render(); return; }
      currentVisible = next; epoch++; clearTimeout(timer); render();
      if (currentVisible) void refresh();
    },
    renderSettings(container) {
      const panel = make('div', 'panel agent-memory-settings'), label = make('label', 'agent-memory-setting-heading'), toggle = make('input'), title = make('span');
      resultsReview.mount(panel);
      toggle.type = 'checkbox'; toggle.id = 'agentMemoryEnabled'; toggle.disabled = true;
      title.className = 'agent-memory-title'; label.append(title, toggle);
      const description = make('p', 'settings-desc'), state = make('div', 'agent-memory-setting-state'), failure = make('div', 'agent-memory-error hidden');
      description.id = 'agentMemoryDescription';
      const retry = make('button', 'btn btn--sm hidden'); retry.type = 'button'; retry.addEventListener('click', () => { void retryStatus(); });
      const content = make('div'); content.id = 'agentMemorySettingsBody';
      state.setAttribute('role', 'status'); failure.setAttribute('role', 'status'); content.append(state, description, failure, retry);
      // Self-improvement: right after Smart Memory, which it depends on.
      const selfRow = make('div', 'agent-memory-self-improvement hidden'), selfLabel = make('label', 'agent-memory-setting-heading');
      const selfToggle = make('input'), selfTitle = make('span', 'agent-memory-title'), selfDescription = make('p', 'settings-desc');
      selfToggle.type = 'checkbox'; selfToggle.id = 'agentMemorySelfImprovement'; selfToggle.disabled = true;
      selfDescription.id = 'agentMemorySelfImprovementDescription'; selfToggle.setAttribute('aria-describedby', selfDescription.id);
      selfLabel.append(selfTitle, selfToggle); selfRow.append(selfLabel, selfDescription);
      panel.append(label, content, selfRow); container.append(panel);
      settings = {panel, toggle, title, description, state, error: failure, retry,
        selfImprovement: {row: selfRow, toggle: selfToggle, title: selfTitle, description: selfDescription}};
      toggle.addEventListener('change', () => { void setPreference('enabled', toggle.checked); });
      selfToggle.addEventListener('change', () => { void setPreference('self_improvement', selfToggle.checked); }); render(); void refresh();
    },
    relabel: render,
    dispose() {
      disposed = true; epoch++; clearTimeout(timer); card.remove();
      resultsReview.dispose();
      toggle.removeEventListener('click', toggleExpanded); toggle.classList.toggle('hidden', true);
      toggle.classList.toggle('agent-memory-toggle--active', false); toggle.setAttribute('aria-expanded', 'false');
      if (activeView === view) activeView = null;
    },
  };
  activeView = view;
  render();
  return view;
}
