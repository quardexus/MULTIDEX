const contextFinal = state => ['completed', 'incomplete', 'failed', 'interrupted'].includes(state);

// A chip belongs to one durable local action. Polling observes its existing
// child only; neither a visibility change nor a GET starts optimization.
export function createConversationContextChip(host, chip, { api, t, current, visible, preserveLayout }) {
  let record = null, job = null, timer = 0, task = null, epoch = 0, disposed = false, lastVisible = visible();
  const owned = saved => !disposed && record === saved && current(saved);
  const valid = (saved, generation) => owned(saved) && generation === epoch && visible() && saved.pending;
  const layout = change => { const restore = preserveLayout(); change(); restore(); };
  function reset() { epoch++; clearTimeout(timer); timer = 0; task = null; job = null; }
  function paint() {
    if (!record || !owned(record)) return;
    const state = record.pending ? 'compacting' : record.activated ? 'compacted' : 'unchanged';
    host.classList.toggle('agent-mode-tag', true);
    // Repainted on every chat render: write only what changed.
    const className = `agent-mode-chip agent-mode-chip--context${record.pending ? ' is-compacting' : ''}`;
    if (chip.className !== className) chip.className = className;
    if (chip.dataset.state !== state) chip.dataset.state = state;
    const text = record.pending ? t('agent.context_compacting') : record.activated ? `✓ ${t('agent.context_compacted')}` : t('chat.context_unchanged');
    if (chip.textContent !== text) chip.textContent = text;
    const facts = [text];
    if (job) {
      facts.push(`${t('agent.memory_provider')}: ${job.provider || '?'} / ${job.model || '?'}`);
      if (job.result?.reported_model) facts.push(`${t('agent.capacity_reported')}: ${job.result.reported_model}`);
      if (Number.isFinite(job.result?.elapsed_ms) && job.result.elapsed_ms >= 0) facts.push(`${t('agent.memory_elapsed')}: ${job.result.elapsed_ms / 1000} s`);
      for (const [field, key] of [['input_tokens', 'agent.memory_input'], ['output_tokens', 'agent.memory_output']]) {
        const count = job.result?.usage?.[field];
        facts.push(`${t(key)}: ${Number.isSafeInteger(count) && count >= 0 ? count : '?'}`);
      }
      if (record.pending && !contextFinal(job.state) && ['prefill', 'streaming', 'tool', 'queued'].includes(job.live?.phase)) facts.push(t(`agent.stage_${job.live.phase}`));
      if (job.error) facts.push(job.error);
    }
    const title = facts.join(' · ');
    if (chip.title !== title) chip.title = title;
    if (chip.getAttribute('aria-label') !== title) chip.setAttribute('aria-label', title);
  }
  function schedule() {
    clearTimeout(timer); timer = 0;
    if (record?.pending && owned(record) && visible()) timer = setTimeout(() => { timer = 0; void refresh(); }, 1500);
  }
  async function refresh() {
    const saved = record, generation = epoch;
    if (!saved || !valid(saved, generation) || task) return;
    const pending = {}; task = pending;
    try {
      const status = await api('GET', `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}/context`);
      if (!valid(saved, generation)) return;
      const candidate = status.latest_job;
      if (status.session_id !== saved.session) throw new Error(t('chat.result_changed'));
      if (candidate && candidate.parent_session_id === saved.session && candidate.parent_turn_id === saved.turn && candidate.parent_step_id === saved.step && candidate.purpose === 'context_optimization') {
        job = candidate; layout(paint);
      }
    } catch (error) {
      if (valid(saved, generation)) layout(() => { chip.title = `${t('agent.memory_unavailable')}: ${error.message || t('chat.result_read_error')}`; chip.setAttribute('aria-label', chip.title); });
    } finally { if (task === pending) { task = null; schedule(); } }
  }
  function update(session, turn, step, durable, active) {
    if (step.request?.tool !== 'context.optimize') { if (record) { reset(); record = null; } return; }
    const saved = Number.isSafeInteger(step.revision) && step.revision > 0 && step.revision <= durable;
    const pending = saved && active && step.state === 'dispatch_intent' && step.intent?.capability === 'context.optimize';
    const result = step.receipt?.result;
    const ownedReceipt = saved && step.state === 'completed' && step.receipt?.ok === true && step.receipt.may_have_executed !== true && !step.result_truncated &&
      result?.parent_session_id === session && result.parent_turn_id === turn.id && result.parent_step_id === step.id;
    const cp = result?.checkpoint;
    const activated = ownedReceipt && result.state === 'activated' && result.durable === true && typeof result.job_id === 'string' && !!result.job_id &&
      typeof cp?.id === 'string' && !!cp.id && /^[a-f0-9]{64}$/.test(cp.sha256) && cp.worker_job_id === result.job_id &&
      typeof result.child?.session_id === 'string' && !!result.child.session_id && typeof result.child.turn_id === 'string' && !!result.child.turn_id && typeof result.child.call_id === 'string' && !!result.child.call_id;
    const unchanged = ownedReceipt && result.state === 'unchanged';
    if (!pending && !activated && !unchanged) { if (record) { reset(); record = null; } return; }
    if (!record || record.session !== session || record.turn !== turn.id || record.step !== step.id) {
      reset(); record = { session, turn: turn.id, step: step.id };
    }
    record.pending = pending; record.activated = activated;
    if (!pending) { epoch++; clearTimeout(timer); timer = 0; task = null; }
    paint(); if (pending) void refresh();
  }
  return { update, ownsChip: () => !!record && owned(record), visibilityChanged() { const next = visible(); if (next === lastVisible) return; lastVisible = next; epoch++; clearTimeout(timer); timer = 0; task = null; if (next) void refresh(); }, dispose() { disposed = true; reset(); record = null; } };
}
