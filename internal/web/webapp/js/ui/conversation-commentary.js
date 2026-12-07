import { renderMarkdownInto } from './conversation-markdown.js';

const commentaryQueue = []; let commentaryReads = 0;
function commentaryPage(work) {
  return new Promise((resolve, reject) => { commentaryQueue.push({work, resolve, reject}); pumpCommentary(); });
}
function pumpCommentary() {
  while (commentaryReads < 2 && commentaryQueue.length) {
    const job = commentaryQueue.shift(); commentaryReads++;
    Promise.resolve().then(job.work).then(job.resolve, job.reject).finally(() => { commentaryReads--; pumpCommentary(); });
  }
}

// Read-only prose before a tool. The control reply stays in its own disclosure;
// paging this saved field never parses or executes any part of that reply.
export function createConversationCommentary(group, anchor, {api, t, current, preserveLayout, visible = () => true}) {
  let record = null, element = null, content = null, error = null, disposed = false, timer = null, observer = null;
  let inView = typeof IntersectionObserver !== 'function';
  const valid = saved => !disposed && record === saved && current(saved);
  function clear() { clearTimeout(timer); timer = null; observer?.disconnect(); observer = null; record = null; element?.remove(); element = content = error = null; }
  function paint() {
    if (!record || !element) return;
    if (content._sourceText !== record.text) { renderMarkdownInto(content, record.text); content._sourceText = record.text; }
    element.setAttribute('aria-busy', String(record.loading));
    if (error.textContent !== record.error) error.textContent = record.error;
    error.classList.toggle('hidden', !record.error);
  }
  async function read() {
    const saved = record;
    if (!saved || saved.loading || saved.complete || !valid(saved) || !visible() || !inView) return;
    if (saved.retryAt > Date.now()) {
      clearTimeout(timer); timer = setTimeout(() => { timer = null; void read(); }, saved.retryAt - Date.now()); return;
    }
    clearTimeout(timer); timer = null;
    saved.loading = true; saved.error = ''; paint();
    try {
      while (valid(saved) && visible() && inView && !saved.complete) {
        const offset = [...saved.text].length, field = `step:${saved.step}:commentary`;
        const url = `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}/turns/${encodeURIComponent(saved.turn)}/text?field=${encodeURIComponent(field)}&offset=${offset}&limit=16384`;
        const part = await commentaryPage(() => valid(saved) && visible() && inView ? api('GET', url) : null);
        if (!valid(saved) || !part) return;
        const count = typeof part.text === 'string' ? [...part.text].length : -1;
        if (count < 0 || count > 16384 || part.offset !== offset || !Number.isSafeInteger(part.total) || part.total < offset || part.total > 16 * 1024 * 1024 ||
            part.next_offset !== offset + count || part.next_offset > part.total || !count && offset < part.total || saved.total !== null && saved.total !== part.total) throw new Error(t('chat.result_changed'));
        const restore = preserveLayout(element, true);
        saved.text += part.text; saved.total = part.total; saved.complete = part.next_offset === part.total;
        saved.failures = 0; saved.retryAt = 0; paint(); restore();
      }
    } catch (failure) {
      if (valid(saved)) {
        saved.error = failure.message || t('chat.result_read_error');
        saved.retryAt = Date.now() + Math.min(15000, 1000 * 2 ** Math.min(saved.failures++, 4));
      }
    } finally {
      if (valid(saved)) {
        saved.loading = false; paint();
        if (saved.error && visible() && inView) timer = setTimeout(() => { timer = null; void read(); }, Math.max(1, saved.retryAt - Date.now()));
      }
    }
  }
  return {
    get element() { return element; },
    update(session, turn, step) {
      if (disposed) return;
      const prefix = step.commentary || '';
      if (!prefix && !step.commentary_truncated) { clear(); return; }
      if (!element) {
        element = document.createElement('div'); element.className = 'agent-msg agent-msg--assistant agent-tool-commentary';
        content = document.createElement('div'); content.className = 'agent-response-text'; element.appendChild(content);
        error = document.createElement('small'); error.className = 'settings-desc hidden'; element.appendChild(error);
        group.insertBefore(element, anchor);
        if (typeof IntersectionObserver === 'function') {
          inView = false;
          observer = new IntersectionObserver(entries => { inView = entries.some(entry => entry.isIntersecting); if (inView) void read(); },
            {root: group.closest('.agent-worker-progress, .agent-messages'), rootMargin: '480px'});
          observer.observe(element);
        }
      }
      if (!record || record.session !== session || record.turn !== turn.id || record.step !== step.id || record.revision !== step.revision || record.prefix !== prefix || record.truncated !== !!step.commentary_truncated) {
        clearTimeout(timer); timer = null;
        record = {session, turn: turn.id, step: step.id, revision: step.revision, prefix, truncated: !!step.commentary_truncated,
          text: prefix, total: null, complete: !step.commentary_truncated, loading: false, error: '', failures: 0, retryAt: 0};
      }
      paint(); void read();
    },
    visibilityChanged() { clearTimeout(timer); timer = null; if (visible()) { if (record) record.retryAt = 0; void read(); } },
    dispose() { disposed = true; clear(); },
  };
}
