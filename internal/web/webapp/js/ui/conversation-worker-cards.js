import { renderPlainTextInto } from './conversation-markdown.js';
import { createWorkerProgress } from './conversation-worker-progress.js';
import { prefillPercent } from './conversation-prefill.js';

const workerFinal = state => ['completed', 'incomplete', 'failed', 'interrupted'].includes(state);
const workerBytes = text => new TextEncoder().encode(text).length;

export function createConversationWorkerCards(host, chip, { api, t, current, visible, preserveLayout }) {
  let record = null, job = null, root = null, meta = null, details = null, summary = null, body = null, size = null;
  let disposed = false, epoch = 0, timer = 0, task = null, readTask = null, fullText = null, fullBytes = 0, readError = '';
  let lastVisible = visible();
  let progress = null, progressHost = null, progressTask = null, childRevision = -1, childSession = '', childTurn = '';
  let sawRunning = false, terminalCollapsed = false, progressFinal = false;
  let stopButton = null, stopping = false, stopError = '';
  const node = (tag, className, parent) => { const item = document.createElement(tag); item.className = className; parent.appendChild(item); return item; };
  const owned = saved => !disposed && record === saved && current(saved);
  const valid = (saved, generation) => owned(saved) && generation === epoch && visible();
  // Text arriving for a result the user just opened keeps its header in
  // place until the user scrolls the list.
  const layout = change => { const restore = preserveLayout(details?.open ? summary : null, true); change(); restore(); };
  // Every chat render repaints: rewrite only what changed, so a selection in
  // the result survives and a large result is not laid out again.
  const put = (element, value) => { if (element.textContent !== value) renderPlainTextInto(element, value); };
  const status = state => t(({ queued: 'agent.memory_queued', running: 'agent.history_busy', stopping: 'chat.stopping', completed: 'agent.history_final', incomplete: 'chat.incomplete', interrupted: 'chat.interrupted', failed: 'agent.history_error' })[state] || 'agent.memory_unavailable');
  function reset() {
    epoch++; clearTimeout(timer); timer = 0; task = readTask = null;
    progress?.dispose(); progress = progressHost = progressTask = null; childRevision = -1; childSession = childTurn = ''; sawRunning = terminalCollapsed = progressFinal = false;
    root?.remove(); root = meta = details = summary = body = size = stopButton = null; job = fullText = null; fullBytes = 0; readError = stopError = ''; stopping = false;
  }
  function paint() {
    if (!record || !root) return;
    put(chip, `◈ ${t('chat.worker')}: ${record.objective.slice(0, 40)}`);
    const title = job ? status(job.state) : t('home.loading');
    if (chip.title !== title) chip.title = title;
    const label = `${chip.textContent}: ${title}`;
    if (chip.getAttribute('aria-label') !== label) chip.setAttribute('aria-label', label);
    root.dataset.jobId = record.jobID;
    put(details.querySelector('.agent-file-name'), t('chat.worker_result'));
    stopButton.classList.toggle('hidden', !job || workerFinal(job.state));
    if (!job) return;
    stopButton.disabled = stopping || job.state === 'stopping';
    put(stopButton, t(stopButton.disabled ? 'chat.stopping' : 'agent.stop'));
    const parts = [status(job.state), `${t('agent.memory_provider')}: ${job.provider || '?'} / ${job.model || '?'}`];
    if (job.result?.reported_model) parts.push(`${t('agent.capacity_reported')}: ${job.result.reported_model}`);
    const elapsed = job.result?.elapsed_ms;
    if (Number.isFinite(elapsed) && elapsed >= 0) parts.push(`${t('agent.memory_elapsed')}: ${(elapsed / 1000).toFixed(1)} s`);
    for (const [field, key] of [['input_tokens', 'agent.memory_input'], ['output_tokens', 'agent.memory_output']]) {
      const value = job.result?.usage?.[field];
      parts.push(`${t(key)}: ${Number.isSafeInteger(value) && value >= 0 ? value : '?'}`);
    }
    const live = job.live;
    if (!workerFinal(job.state) && live?.phase) {
      if (['prefill', 'streaming', 'tool', 'queued', 'waiting_approval'].includes(live.phase)) parts.push(t(`agent.stage_${live.phase}`));
      const percent = prefillPercent(live);
      if (percent !== null) parts.push(`${percent}%`);
    }
    if (job.result?.uncertain || job.durable === false) parts.push(t('chat.worker_uncertain'));
    if (job.error) parts.push(job.error);
    if (stopError) parts.push(stopError);
    put(meta, parts.join(' · '));
    const ids = [job.id, job.child?.session_id, job.child?.turn_id, job.child?.call_id].filter(Boolean).join('\n');
    if (meta.title !== ids) meta.title = ids;
    if (fullText !== null) { put(body, fullText); put(size, `${fullBytes} B`); }
    else if (!readTask) { put(body, readError || (workerFinal(job.state) ? t('home.loading') : status(job.state))); put(size, ''); }
  }
  function schedule() {
    clearTimeout(timer); timer = 0;
    if (record && owned(record) && visible() && (!job || !workerFinal(job.state))) timer = setTimeout(() => { timer = 0; void refresh(); }, 1500);
  }
  async function refresh() {
    const saved = record, generation = epoch;
    if (!saved || !valid(saved, generation) || task) return;
    if (job && workerFinal(job.state)) { paint(); if (details.open) void readContent(); return; }
    const pending = {}; task = pending;
    try {
      const value = await api('GET', `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}/jobs/${encodeURIComponent(saved.jobID)}`);
      if (!valid(saved, generation)) return;
      if (value.id !== saved.jobID || value.parent_session_id !== saved.session || value.parent_turn_id !== saved.turn || value.parent_step_id !== saved.step) throw new Error(t('chat.result_changed'));
      if (childSession && (value.child?.session_id !== childSession || value.child?.turn_id !== childTurn)) throw new Error(t('chat.result_changed'));
      job = value;
      layout(() => {
        if (!workerFinal(job.state) && !sawRunning) { sawRunning = true; details.open = true; }
        if (workerFinal(job.state) && sawRunning && !terminalCollapsed) { terminalCollapsed = true; details.open = false; }
        paint();
      });
      if (details.open) void readContent();
      else if (terminalCollapsed && progress) void readProgress(true);
    } catch (error) {
      if (valid(saved, generation)) layout(() => { put(meta, error.message || t('chat.result_read_error')); });
    } finally { if (task === pending) { task = null; schedule(); } }
  }
  async function stop() {
    const saved = record;
    if (!saved || !job || workerFinal(job.state) || stopping) return;
    stopping = true; stopError = ''; paint();
    try {
      const value = await api('POST', `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}/jobs/${encodeURIComponent(saved.jobID)}/stop`);
      if (owned(saved) && value.id === saved.jobID) job = value;
    } catch (error) {
      if (owned(saved)) stopError = error.message || t('chat.result_read_error');
    } finally {
      if (owned(saved)) { stopping = false; layout(paint); void refresh(); }
    }
  }
  async function readProgress(final = false) {
    const saved = record, generation = epoch;
    if (!saved || !valid(saved, generation) || (!details.open && !final) || progressTask || progressFinal || !job?.child?.session_id || !job.child.turn_id || (!sawRunning && !progress && job.tool_scope !== 'agent')) return;
    const child = job.child, pending = {}; progressTask = pending;
    try {
      const snapshot = await api('GET', `/api/v1/agent/sessions/${encodeURIComponent(child.session_id)}?limit=20`);
      if (!valid(saved, generation) || (!details.open && !final)) return;
      if (snapshot.id !== child.session_id || !Number.isSafeInteger(snapshot.revision) || snapshot.revision < 0) throw new Error(t('chat.result_changed'));
      const turn = snapshot.active?.id === child.turn_id ? snapshot.active : snapshot.turns?.find(item => item.id === child.turn_id);
      if (!turn || snapshot.revision < childRevision) return;
      childSession = child.session_id; childTurn = child.turn_id; childRevision = snapshot.revision;
      progressFinal = workerFinal(job.state) && workerFinal(turn.state);
      layout(() => {
        if (!progress) {
          progressHost = node('div', 'agent-worker-progress', details);
          progress = createWorkerProgress(progressHost, {api, t, visible: () => visible() && !!details?.open, preserveLayout});
        }
        body.classList.add('hidden'); size.classList.add('hidden');
        progress.update(snapshot, turn);
      });
    } catch (error) {
      if (valid(saved, generation)) layout(() => { put(meta, error.message || t('chat.result_read_error')); });
    } finally { if (progressTask === pending) progressTask = null; }
  }
  async function readContent() {
    // Agent progress owns its full projected output. The raw result reader is
    // only a fallback when no child transcript renderer is available.
    await readProgress();
    if (!progress && !progressTask) void read();
  }
  async function read() {
    const saved = record, generation = epoch;
    // A failed read stays visible and is retried when the result is reopened,
    // not on every render.
    if (!saved || !valid(saved, generation) || !details.open || progress || progressTask || readTask || readError || fullText !== null || !job || !workerFinal(job.state) || !job.durable || !job.result?.durable) return;
    const child = job.child, field = job.result.ref?.field;
    if (!child?.session_id || !child.turn_id || !['output', 'draft'].includes(field)) return;
    const pending = {}; readTask = pending; layout(() => { put(size, t('home.loading')); });
    const reading = () => valid(saved, generation) && details.open && !progress;
    try {
      let offset = 0, total = null, bytes = 0;
      const chunks = [];
      while (reading()) {
        const url = `/api/v1/agent/sessions/${encodeURIComponent(child.session_id)}/turns/${encodeURIComponent(child.turn_id)}/text?field=${field}&offset=${offset}&limit=4096`;
        const part = await api('GET', url);
        if (!reading()) return;
        const count = typeof part.text === 'string' ? [...part.text].length : -1;
        if (count < 0 || !Number.isSafeInteger(part.total) || part.total < 0 || part.offset !== offset || part.next_offset !== offset + count || part.next_offset > part.total || (total !== null && total !== part.total) || (!count && offset < part.total)) throw new Error(t('chat.result_changed'));
        bytes += workerBytes(part.text); chunks.push(part.text); total = part.total; offset = part.next_offset;
        if (bytes > 16 * 1024 * 1024) throw new Error(t('chat.result_read_error'));
        if (offset === total) break;
      }
      if (!reading()) return;
      fullText = chunks.join(''); fullBytes = bytes; layout(paint);
    } catch (error) {
      if (reading()) { readError = error.message || t('chat.result_read_error'); layout(() => { put(body, readError); }); }
    } finally { if (readTask === pending) { readTask = null; if (reading()) layout(() => { put(size, fullText === null ? '' : `${fullBytes} B`); }); } }
  }
  function update(session, turn, step, durable) {
    const result = step.receipt?.result;
    const eligible = step.request?.tool === 'workers.start' && step.state === 'completed' && step.receipt?.ok === true && step.receipt?.may_have_executed !== true && !step.result_truncated && step.revision > 0 && step.revision <= durable && typeof result?.id === 'string' && result.parent_session_id === session && result.parent_turn_id === turn.id && result.parent_step_id === step.id;
    if (!eligible) { if (record) { reset(); record = null; } return; }
    if (!record || record.session !== session || record.turn !== turn.id || record.step !== step.id || record.jobID !== result.id) {
      reset();
      const objective = step.intent?.args?.objective || step.request.args?.objective;
      record = { session, turn: turn.id, step: step.id, jobID: result.id, objective: typeof objective === 'string' ? objective : '' };
      root = node('div', 'agent-worker', host); meta = node('div', 'settings-desc', root);
      stopButton = node('button', 'btn btn--sm btn--danger agent-worker-stop hidden', root); stopButton.type = 'button';
      stopButton.addEventListener('click', () => { void stop(); });
      details = node('details', 'agent-file', root);
      summary = node('summary', '', details); node('span', 'agent-file-name', summary); size = node('span', 'agent-file-size', summary); body = node('pre', 'agent-file-body', details);
      const header = summary, disclosure = details;
      let restore = null;
      header.addEventListener('click', () => { restore = preserveLayout(header); });
      disclosure.addEventListener('toggle', () => { restore?.(); restore = null; progress?.visibilityChanged(); if (disclosure.open) { readError = ''; void readContent(); } });
    }
    paint(); void refresh();
  }
  return { update, ownsChip: () => !!record && !!root, visibilityChanged() { const next = visible(); if (next === lastVisible) return; lastVisible = next; epoch++; clearTimeout(timer); timer = 0; task = readTask = progressTask = null; progress?.visibilityChanged(); if (next) void refresh(); }, dispose() { disposed = true; reset(); record = null; } };
}
