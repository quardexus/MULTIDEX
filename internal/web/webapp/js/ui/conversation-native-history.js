import { renderMarkdownInto, renderPlainTextInto } from './conversation-markdown.js';

// New connections retain their earlier messages with the provider. Only a
// successfully saved legacy archive is a presentation source, never a Turn,
// tool receipt or prompt.
// All requests are owner-scoped reads. Native tool names/URLs cannot dispatch
// host actions, fetch attachments or acquire the local build-card semantics.
export function createConversationNativeHistory({container, api, t, place, preserveLayout, visible, observe = () => {}, unobserve = () => {}}) {
  const node = (tag, className, parent) => { const value = document.createElement(tag); value.className = className; parent?.appendChild(value); return value; };
  const text = (element, value) => { if (element.textContent !== value) renderPlainTextInto(element, value); };
  const root = node('section', 'agent-native-history hidden', container);
  const status = node('div', 'agent-native-status', root);
  status.setAttribute('role', 'status');
  const items = node('div', 'agent-native-items', root);
  const retry = node('button', 'btn btn--sm hidden', root); retry.type = 'button';
  const records = new Map(), cursors = new Set();
  let epoch = 0, disposed = false, session = '', importID = '', snapshotID = '';
  let pageIdentity = '', nextCursor = '', exhausted = false, loading = false, error = '', coverage = null;
  let lastOrdinal = -1, bubble = null, bubbleBranch = '', snapshot = null;
  const blockQueue = []; let blockReads = 0;
  const blockPage = work => new Promise((resolve, reject) => { blockQueue.push({work, resolve, reject}); pumpBlocks(); });
  function pumpBlocks() {
    while (blockReads < 2 && blockQueue.length) {
      const job = blockQueue.shift(); blockReads++;
      Promise.resolve().then(job.work).then(job.resolve, job.reject).finally(() => { blockReads--; pumpBlocks(); });
    }
  }
  const owned = token => !disposed && token === epoch;
  const route = () => `/api/v1/agent/sessions/${encodeURIComponent(session)}/native/history`;
  observe(root);

  function reset() {
    epoch++; for (const record of records.values()) for (const block of record.blocks) block.dispose?.();
    records.clear(); cursors.clear(); items.replaceChildren();
    pageIdentity = ''; nextCursor = ''; exhausted = loading = false; error = ''; coverage = null;
    lastOrdinal = -1; bubble = null; bubbleBranch = '';
  }
  function paintStatus() {
    if (!session) return;
    const message = !snapshotID ? t('chat.native_connected', 'Session connected. Earlier messages remain with the provider.') : error ? error :
      loading || !exhausted ? t('chat.native_history_loading', 'Loading earlier messages…') :
      coverage?.state !== 'complete' ? t('chat.native_history_partial', 'Some earlier messages may be unavailable.') :
      t('chat.native_history', 'Imported conversation');
    text(status, message); text(retry, t('chat.retry', 'Retry'));
    status.classList.toggle('agent-msg--error', !!error);
    retry.classList.toggle('hidden', !error); retry.disabled = loading;
    root.dataset.state = !snapshotID ? 'connected' : loading ? 'loading' : error ? 'error' : exhausted ? 'ready' : 'pending';
    root.setAttribute('aria-busy', String(loading));
  }
  function visibleAnchor() {
    const box = container.getBoundingClientRect();
    for (const record of records.values()) {
      for (const element of record.anchors) {
        const rect = element.getBoundingClientRect();
        if (rect.bottom > box.top && rect.top < box.bottom) return element;
      }
    }
    return container.querySelector('.agent-turn');
  }
  function blockText(block) {
    if (typeof block.text === 'string') return block.text;
    const value = block.type === 'tool_call' ? block.input : block.type === 'tool_result' ? block.output : block.raw;
    if (value !== undefined) return typeof value === 'string' ? value : JSON.stringify(value, null, 2);
    if (block.type === 'image' || block.type === 'file') return [block.name, block.mime_type, block.url].filter(value => typeof value === 'string').join('\n');
    return '';
  }
  function blockLabel(block) {
    if (block.type === 'reasoning') return t('agent.thought', 'Thought');
    if (block.type === 'tool_call' || block.type === 'tool_result') return block.tool || t('groups.tools', 'Tools');
    if (block.type === 'image' || block.type === 'file') return block.name || t('chat.native_attachment', 'Attachment');
    if (block.type === 'compaction') return t('chat.native_compaction', 'Earlier context summary');
    return block.name || t('chat.native_record', 'Saved record');
  }
  function createBlock(parent, item, block) {
    const token = epoch, plain = block.type !== 'text' && block.type !== 'reasoning';
    const inline = block.type === 'text';
    const thought = block.type === 'reasoning';
    const element = node(thought ? 'details' : 'div', thought ? 'agent-think' : inline ?
      item.role === 'user' ? 'agent-native-text' : 'agent-msg agent-msg--assistant agent-tool-commentary' :
      'agent-msg agent-msg--assistant agent-step-card agent-tool-card', parent);
    element.dataset.nativeBlock = block.id;
    let trigger = null, contentHost = element, open = inline;
    if (thought) trigger = node('summary', '', element);
    else if (!inline) {
      trigger = node('button', 'agent-chip', element); trigger.type = 'button'; trigger.setAttribute('role', 'button');
      trigger.setAttribute('aria-expanded', 'false');
      contentHost = node('div', 'agent-tool-details hidden', element);
    }
    const body = node(plain ? 'pre' : 'div', thought ? 'agent-think-body' : plain ? 'agent-tool-json' : 'agent-response-text', contentHost);
    const note = node('div', 'agent-tool-note hidden', contentHost);
    const ref = block.text_ref || block.raw_ref || (block.truncated ? item.raw_ref : '') || '';
    let value = blockText(block), offset = 0, total = null, complete = !ref, pending = false, failure = '';
    let painted = null, timer = null, failures = 0, retryAt = 0;
    // Auto-read the messages near the reader, not every full body in a large
    // imported archive. Explicitly opened disclosures remain immediate.
    let inView = !inline || typeof IntersectionObserver !== 'function';
    const reading = () => owned(token) && visible() && open && (!inline || inView);
    const observer = inline && typeof IntersectionObserver === 'function' ? new IntersectionObserver(entries => {
      inView = entries.some(entry => entry.isIntersecting); if (inView) void read();
    }, {root: container, rootMargin: '480px'}) : null;
    observer?.observe(element);
    function paint() {
      if (trigger) text(trigger, blockLabel(block));
      if (painted !== value) {
        const top = body.scrollTop;
        (plain ? renderPlainTextInto : renderMarkdownInto)(body, value); body.scrollTop = top; painted = value;
      }
      const detail = failure || (!ref && block.truncated ? t('chat.tool_partial', 'Only part of this record is available.') :
        ref && !block.text_ref ? t('chat.native_full_record', 'The full saved record is available.') : '');
      text(note, detail); note.classList.toggle('hidden', !detail);
      element.setAttribute('aria-busy', String(pending));
    }
    async function read() {
      if (!reading() || pending || complete) return;
      if (retryAt > Date.now()) {
        clearTimeout(timer); timer = setTimeout(() => { timer = null; void read(); }, retryAt - Date.now()); return;
      }
      clearTimeout(timer); timer = null;
      pending = true; failure = ''; paint();
      try {
        while (reading() && !complete) {
        const url = `${route()}/text?ref=${encodeURIComponent(ref)}&offset=${offset}&limit=16384`;
        const part = await blockPage(() => reading() ? api('GET', url) : null);
        if (!owned(token) || !part) return;
        if (part.unit === 'bytes' && typeof part.data === 'string' && part.text === undefined) {
          complete = true;
          throw new Error(t('chat.native_binary_record', 'This saved record contains binary data and cannot be displayed as text.'));
        }
        const chunk = typeof part.text === 'string' ? part.text : part.eof && part.total_bytes === offset && part.data === undefined ? '' : null;
        const bytes = chunk === null ? -1 : new TextEncoder().encode(chunk).length;
        if (part.unit !== 'bytes' || bytes < 0 || bytes > 16384 || part.offset !== offset || !Number.isSafeInteger(part.total_bytes) ||
            part.total_bytes < 0 || !Number.isSafeInteger(part.next_offset) || part.next_offset !== offset + bytes ||
            part.next_offset > part.total_bytes || typeof part.eof !== 'boolean' || part.eof !== (part.next_offset === part.total_bytes) ||
            !bytes && !part.eof || total !== null && total !== part.total_bytes) throw new Error(t('chat.result_changed', 'The saved record changed.'));
        const next = (offset ? value : '') + chunk;
        if (new TextEncoder().encode(next).length > 16 * 1024 * 1024) throw new Error(t('chat.result_read_error', 'The saved record is too large to display.'));
        const restore = preserveLayout(trigger || element, true);
        value = next; offset = part.next_offset; total = part.total_bytes; complete = part.eof;
        failures = 0; retryAt = 0; paint(); restore();
        }
      } catch (problem) { if (owned(token)) { failure = problem.message || String(problem); retryAt = Date.now() + Math.min(15000, 1000 * 2 ** Math.min(failures++, 4)); } }
      finally { if (owned(token)) {
        pending = false; paint();
        if (failure && !complete && reading()) timer = setTimeout(() => { timer = null; void read(); }, Math.max(1, retryAt - Date.now()));
      } }
    }
    if (thought) {
      let restore;
      trigger.addEventListener('click', () => { restore = preserveLayout(trigger); queueMicrotask(() => { restore?.(); restore = null; }); });
      element.addEventListener('toggle', () => { open = element.open; restore?.(); restore = null; if (open) void read(); });
    } else if (trigger) trigger.addEventListener('click', () => {
      const restore = preserveLayout(trigger); open = !open;
      element.classList.toggle('agent-tool-card--open', open); contentHost.classList.toggle('hidden', !open);
      trigger.setAttribute('aria-expanded', String(open)); restore(); if (open) void read();
    });
    paint(); if (open) void read();
    return {element, paint, wake() { clearTimeout(timer); timer = null; if (visible()) { retryAt = 0; void read(); } }, dispose() { clearTimeout(timer); timer = null; observer?.disconnect(); }};
  }
  function appendItem(item, fingerprint) {
    const assistant = item.role === 'assistant' || item.role === 'tool';
    const branch = JSON.stringify([item.branch_id || '', !!item.sidechain]);
    let group, branchBoundary = !assistant;
    if (assistant) {
      if (!bubble || bubbleBranch !== branch) {
        bubble = node('div', 'agent-msg agent-msg--assistant agent-tool-response', items); bubbleBranch = branch;
        branchBoundary = true;
      }
      group = node('div', 'agent-tool-step', bubble); group.style.display = 'contents';
    } else {
      bubble = null; bubbleBranch = '';
      group = node('div', item.role === 'user' ? 'agent-msg agent-msg--user' : 'agent-msg', items);
    }
    group.dataset.nativeItem = item.id;
    if (item.timestamp) group.title = item.timestamp;
    // Unknown native variants may have only a raw record reference. Keep that
    // record visible without interpreting it as a local tool or an empty reply.
    const sourceBlocks = item.blocks?.length ? item.blocks : [{id: `${item.id}:raw`, type: 'unknown',
      name: item.native_type, raw: item.raw, raw_ref: item.raw_ref}];
    const blocks = sourceBlocks.map(block => createBlock(group, item, block));
    const anchors = assistant ? blocks.map(block => block.element) : [group];
    if (branchBoundary && (item.branch_id || item.sidechain)) {
      const label = node('div', 'agent-tool-note agent-native-branch', group);
      const paint = () => text(label, item.sidechain ? t('chat.native_sidechain', 'Separate agent conversation') : `${t('chat.native_branch', 'Branch')}: ${item.branch_id}`);
      paint(); blocks.push({paint});
    }
    records.set(item.id, {fingerprint, group, blocks, anchors});
  }
  async function loadPage() {
    if (disposed || !visible() || !snapshotID || loading || exhausted || error) return;
    const token = epoch, cursor = nextCursor;
    loading = true; paintStatus();
    try {
      const path = `${route()}?view=archive&limit=50${cursor ? '&cursor=' + encodeURIComponent(cursor) : ''}`;
      const page = await api('GET', path);
      if (!owned(token)) return;
      if (!page?.snapshot?.id || page.snapshot.view !== 'archive' || snapshotID && page.snapshot.id !== snapshotID ||
          page.session_id && page.session_id !== session || !Array.isArray(page.items) ||
          page.next_cursor != null && typeof page.next_cursor !== 'string') throw new Error(t('chat.result_changed', 'The saved record changed.'));
      const identity = JSON.stringify([page.snapshot.id, page.snapshot.revision, page.snapshot.view]);
      if (pageIdentity && identity !== pageIdentity || cursors.has(cursor) || page.next_cursor && (page.next_cursor === cursor || cursors.has(page.next_cursor))) {
        throw new Error(t('chat.result_changed', 'The saved record changed.'));
      }
      const added = [], seen = new Set(); let ordinal = lastOrdinal;
      for (const item of page.items) {
        const blocks = item?.blocks ?? [];
        if (typeof item?.id !== 'string' || !item.id || seen.has(item.id) || !Number.isSafeInteger(item.ordinal) || item.ordinal < 0 || !Array.isArray(blocks) ||
            blocks.some(block => typeof block?.id !== 'string' || !block.id || typeof block.type !== 'string') || new Set(blocks.map(block => block.id)).size !== blocks.length) {
          throw new Error(t('chat.result_changed', 'The saved record changed.'));
        }
        seen.add(item.id);
        const fingerprint = JSON.stringify(item), existing = records.get(item.id);
        if (existing) {
          if (existing.fingerprint !== fingerprint) throw new Error(t('chat.result_changed', 'The saved record changed.'));
        } else {
          if (item.ordinal <= ordinal) throw new Error(t('chat.result_changed', 'The saved record changed.'));
          ordinal = item.ordinal; added.push([item, fingerprint]);
        }
      }
      // Preserve a detached reader; a reader already following the tail keeps
      // following it as the remaining archive arrives.
      const detached = container.scrollHeight - container.clientHeight - container.scrollTop > 6;
      const restore = preserveLayout(detached ? visibleAnchor() : null);
      for (const [item, fingerprint] of added) appendItem(item, fingerprint);
      pageIdentity = identity; coverage = page.snapshot.coverage; lastOrdinal = ordinal;
      cursors.add(cursor); nextCursor = page.next_cursor || ''; exhausted = !nextCursor;
      paintStatus(); restore();
    } catch (problem) { if (owned(token)) error = problem.message || String(problem); }
    finally {
      if (owned(token)) { loading = false; paintStatus(); if (!error && !exhausted) queueMicrotask(() => { if (owned(token)) void loadPage(); }); }
    }
  }
  retry.addEventListener('click', () => { error = ''; void loadPage(); });
  return {
    update(value) {
      snapshot = value;
      const native = value?.native?.origin === 'imported' ? value.native : null;
      const nextSession = native ? value.id : '', nextImport = native?.import?.id || '';
      const nextSnapshot = native?.import?.state === 'ready' && typeof native.import.snapshot_id === 'string' ? native.import.snapshot_id : '';
      if (nextSession !== session || nextImport !== importID || nextSnapshot !== snapshotID) reset();
      session = nextSession; importID = nextImport; snapshotID = nextSnapshot;
      root.classList.toggle('hidden', !native); if (!native) return;
      items.classList.toggle('hidden', !snapshotID);
      paintStatus(); void loadPage();
    },
    placeAfter(previous) { return place(container, root, previous); },
    visibilityChanged() { if (snapshot?.native?.origin === 'imported') { void loadPage(); for (const record of records.values()) for (const block of record.blocks) block.wake?.(); } },
    relabel() { paintStatus(); for (const record of records.values()) for (const block of record.blocks) block.paint(); },
    dispose() { disposed = true; reset(); unobserve(root); root.remove(); },
  };
}
