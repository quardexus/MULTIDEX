// Inspect saved tool data only. Expanding a chip never dispatches or replays a tool.
export function createConversationToolDetails(host, chip, { api, t, current, preserveLayout }) {
  let record = null, root = null, requestView = null, responseView = null, open = false, disposed = false;
  const node = (tag, className, parent) => { const value = document.createElement(tag); value.className = className; parent.appendChild(value); return value; };
  const valid = saved => !disposed && record === saved && current(saved);
  // Opening or closing keeps the chip where it was clicked; a later fill of
  // the open card keeps it there only until the user scrolls the list.
  const layout = (work, fill = false) => { const restore = preserveLayout(chip, fill); work(); restore(); };
  const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);
  function reset() {
    record = null; open = false; root?.remove(); root = requestView = responseView = null;
    host.classList.remove('agent-tool-card'); host.classList.remove('agent-tool-card--open');
    for (const name of ['role', 'tabindex', 'aria-expanded', 'aria-controls']) chip.removeAttribute(name);
  }
  function section() {
    const element = node('div', 'agent-tool-section', root);
    return { label: node('div', 'agent-tool-label', element), note: node('div', 'agent-tool-note', element), body: node('pre', 'agent-tool-json', element) };
  }
  function content(view, value, note = '') {
    const text = value === undefined ? '' : JSON.stringify(value, null, 2);
    if (view.body.textContent !== text) view.body.textContent = text;
    view.body.classList.toggle('hidden', value === undefined);
    if (view.note.textContent !== note) view.note.textContent = note;
    view.note.classList.toggle('hidden', !note);
  }
  // While a step is saved again or its full text is re-read, an open card
  // keeps what it already shows: emptying it would collapse the card and
  // reset its scroll. Identical data then replaces nothing.
  function pending(view, note) {
    if (view.body.textContent && !view.body.classList.contains('hidden')) return;
    content(view, undefined, note);
  }
  async function readSaved(saved, field) {
    const route = `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}`;
    let offset = 0, total = null, bytes = 0;
    const chunks = [];
    while (valid(saved) && open) {
      const part = await api('GET', `${route}/turns/${encodeURIComponent(saved.turn)}/text?field=${encodeURIComponent(`step:${saved.step}:${field}`)}&offset=${offset}&limit=16384`);
      if (!valid(saved) || !open) return;
      const count = typeof part.text === 'string' ? [...part.text].length : -1;
      if (count < 0 || !Number.isSafeInteger(part.total) || part.total < 0 || part.offset !== offset || !Number.isSafeInteger(part.next_offset) || part.next_offset !== offset + count || part.next_offset > part.total || (total !== null && total !== part.total) || (!count && offset < part.total)) throw new Error(t('chat.result_changed'));
      bytes += new TextEncoder().encode(part.text).length;
      if (bytes > 16 * 1024 * 1024 || part.total > 16 * 1024 * 1024) throw new Error(t('chat.result_read_error'));
      chunks.push(part.text); offset = part.next_offset; total = part.total;
      if (offset === total) break;
    }
    if (!valid(saved) || !open) return;
    // Text windows carry no revision. Check the owning saved step after the read.
    const snapshot = await api('GET', `${route}?before=${saved.number + 1}&limit=1`);
    if (!valid(saved) || !open) return;
    const turn = [...(snapshot.turns || []), ...(snapshot.active ? [snapshot.active] : [])].find(item => item.id === saved.turn);
    const step = turn?.steps?.find(item => item.id === saved.step);
    if (snapshot.id !== saved.session || step?.revision !== saved.revision || step.state !== saved.value.state || !Number.isSafeInteger(snapshot.durable_revision) || snapshot.durable_revision < saved.revision) throw new Error(t('chat.result_changed'));
    const value = JSON.parse(chunks.join(''));
    if (field === 'reply') {
      // Only a previously accepted request can reach here. No repair or execution.
      if (!object(value) || value.type !== 'tool_call' || value.tool !== saved.value.request?.tool || !object(value.args)) throw new Error(t('chat.result_read_error'));
      return { tool: value.tool, args: value.args };
    }
    return value;
  }
  function load(field) {
    const saved = record;
    let entry = saved.reads.get(field);
    if (entry) return entry;
    entry = { state: 'loading' }; saved.reads.set(field, entry);
    void (async () => {
      try {
        const value = await readSaved(saved, field);
        if (!valid(saved)) return;
        if (value === undefined) saved.reads.delete(field);
        else { entry.state = 'ready'; entry.value = value; }
      } catch (error) {
        if (valid(saved)) { entry.state = 'error'; entry.error = error.message || t('chat.result_read_error'); }
      } finally { if (valid(saved) && open) layout(paint, true); }
    })();
    return entry;
  }
  function loaded(view, field, apply, note = '') {
    const entry = load(field);
    if (entry.state === 'ready') content(view, apply(entry.value), note);
    else if (entry.state === 'error') content(view, undefined, entry.error);
    else pending(view, t('home.loading'));
  }
  function paint() {
    if (!record) return;
    if (chip.getAttribute('aria-expanded') !== String(open)) chip.setAttribute('aria-expanded', String(open));
    host.classList.toggle('agent-tool-card--open', open);
    root.classList.toggle('hidden', !open);
    if (!open) return;
    if (!requestView) { requestView = section(); responseView = section(); }
    for (const [view, key] of [[requestView, 'chat.tool_request'], [responseView, 'chat.tool_response']]) if (view.label.textContent !== t(key)) view.label.textContent = t(key);
    if (!record.saved) {
      pending(requestView, t('chat.tool_saving'));
      pending(responseView, t('chat.tool_saving'));
      return;
    }
    const step = record.value;
    if (!step.request) content(requestView, undefined, t('chat.tool_no_request'));
    else if (step.args_truncated && !object(step.request.args)) loaded(requestView, 'reply', value => value);
    else content(requestView, step.request);
    const receipt = step.receipt, note = receipt?.error?.truncated ? t('chat.tool_partial') : '';
    if (!receipt) content(responseView, undefined, t(step.state === 'dispatch_intent' ? 'agent.stage_tool' : 'chat.tool_no_response'));
    else if (step.result_truncated) loaded(responseView, 'result', result => ({ ...receipt, result }), note);
    else content(responseView, receipt, note);
  }
  function toggle() {
    if (!record || !valid(record)) return;
    layout(() => {
      open = !open;
      if (open) for (const [field, entry] of record.reads) if (entry.state === 'error') record.reads.delete(field);
      paint();
    });
  }
  const keydown = event => { if (record && (event.key === 'Enter' || event.key === ' ')) { event.preventDefault(); toggle(); } };
  chip.addEventListener('click', toggle); chip.addEventListener('keydown', keydown);
  return {
    clear() { reset(); chip.removeAttribute('title'); chip.removeAttribute('aria-label'); },
    update(session, turn, step, durable) {
      if (['apps.stage', 'apps.dependencies', 'apps.build', 'apps.install'].includes(step.request?.tool)) { if (record) reset(); return; }
      const owner = `${session}:${turn.id}:${step.id}`, key = `${owner}:${step.revision}:${step.state}`;
      if (record?.owner !== owner) {
        reset(); root = node('div', 'agent-tool-details hidden', host);
        root.id = `agent-tool-${encodeURIComponent(owner)}`;
      }
      if (record?.key !== key) {
        // An accepted request never changes when the step is saved again, so
        // its full text is not read a second time.
        const reads = new Map(), reply = record?.owner === owner && record.value?.request?.tool === step.request?.tool ? record.reads.get('reply') : null;
        if (reply?.state === 'ready') reads.set('reply', reply);
        record = { owner, key, session, turn: turn.id, number: turn.number, step: step.id, revision: step.revision, reads };
      }
      record.value = step;
      record.saved = Number.isSafeInteger(step.revision) && step.revision > 0 && Number.isSafeInteger(durable) && step.revision <= durable;
      host.classList.toggle('agent-tool-card', true);
      for (const [name, value] of [['role', 'button'], ['tabindex', '0'], ['aria-controls', root.id]]) if (chip.getAttribute(name) !== value) chip.setAttribute(name, value);
      paint();
    },
    dispose() { disposed = true; reset(); chip.removeEventListener('click', toggle); chip.removeEventListener('keydown', keydown); },
  };
}
