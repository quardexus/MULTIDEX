import { createContextLogReader } from './context-log-data.js';
import { renderMarkdownInto, renderPlainTextInto } from './conversation-markdown.js';
import { reasoningLabel } from './conversation-reasoning-time.js';

// Reasoning belongs to a completion, not to the transient active-turn slot.
// All provider adapters converge on that same live/archive contract. Keep it
// outside conversation history so displaying it never puts it in a prompt.
export function createConversationReasoning({api, t, visible, preserveLayout}) {
  const reader = createContextLogReader(api), queue = [];
  // Session switches discard rows, but a sealed call's verified metadata is
  // immutable. Restore its heading with the tools instead of waiting for two
  // archive requests again. Keep only bounded metadata, never reasoning text.
  const archived = new Map(), metadataLimit = 512;
  const metadataKey = (sessionID, callID) => JSON.stringify([sessionID, callID]);
  function remember(sessionID, entry) {
    if (!entry.id || !entry.prefix?.sealed || entry.prefix.unknown_tail) return;
    const key = metadataKey(sessionID, entry.id);
    archived.delete(key);
    archived.set(key, {sessionID, prefix: {...entry.prefix, fields: {...entry.prefix.fields}}, durationMS: entry.durationMS});
    if (archived.size > metadataLimit) archived.delete(archived.keys().next().value);
  }
  function restore(sessionID, entry) {
    const key = metadataKey(sessionID, entry.id), saved = archived.get(key);
    if (!saved) return;
    archived.delete(key); archived.set(key, saved);
    entry.prefix = {...saved.prefix, fields: {...saved.prefix.fields}};
    entry.durationMS = saved.durationMS; entry.checked = true;
  }
  function forget(sessionID) {
    for (const [key, saved] of archived) if (saved.sessionID === sessionID) archived.delete(key);
  }
  let running = 0;
  function schedule(work) {
    return new Promise((resolve, reject) => { queue.push({work, resolve, reject}); pump(); });
  }
  function pump() {
    while (running < 4 && queue.length) {
      const job = queue.shift(); running++;
      Promise.resolve().then(job.work).then(job.resolve, job.reject).finally(() => { running--; pump(); });
    }
  }
  const text = (node, value) => { if (node.textContent !== value) renderPlainTextInto(node, value); };

  function createRow(answer, changed) {
    const entries = new Map();
    let disposed = false, session = '', targets = new Map(), lastVisible = false;
    const current = entry => !disposed && entries.get(entry.id) === entry;
    const bodyMeasurable = entry => !disposed && !!entry.details?.open && entry.body?.clientHeight > 0;
    const bodyAtBottom = body => body.scrollHeight - body.clientHeight - body.scrollTop <= 6;
    function captureBody(entry) {
      if (!bodyMeasurable(entry) || entry.syncingScroll) return;
      const body = entry.body, top = body.scrollTop;
      const maxTop = Math.max(0, body.scrollHeight - body.clientHeight);
      if (!entry.following) {
        entry.following = bodyAtBottom(body);
      } else if (top < entry.lastTop - 1 && (entry.userInput || maxTop >= entry.lastMaxTop - 1)) {
        entry.following = bodyAtBottom(body);
      }
      entry.userInput = false;
      entry.lastTop = top;
      entry.lastMaxTop = maxTop;
    }
    function followBody(entry) {
      if (!bodyMeasurable(entry)) return;
      entry.syncingScroll = true;
      try {
        if (entry.following) entry.body.scrollTop = entry.body.scrollHeight;
        entry.lastTop = entry.body.scrollTop;
        entry.lastMaxTop = Math.max(0, entry.body.scrollHeight - entry.body.clientHeight);
        entry.userInput = false;
      } finally {
        entry.syncingScroll = false;
      }
    }
    function mount(entry) {
      if (!entry.details) return;
      const step = targets.get(entry.id);
      let host = answer, anchor = null;
      if (step?.response) {
        // Several model calls share a bubble. Keep each thought at its own
        // chronological tool boundary, before that call's prose and tools.
        host = step.group;
        anchor = step.commentary?.element || step.host;
      } else if (step) {
        // Tool cards and instruction tags have their own padding/background.
        // Keep the thought in a normal assistant bubble above that card.
        if (!entry.bubble) {
          entry.bubble = document.createElement('div');
          entry.bubble.className = 'agent-msg agent-msg--assistant';
        }
        const anchor = step.commentary?.element || step.host;
        if (entry.bubble.parentNode !== step.group || entry.bubble.nextSibling !== anchor) {
          step.group.insertBefore(entry.bubble, anchor);
        }
        host = entry.bubble;
      }
      if (entry.details.parentNode !== host || anchor && entry.details.nextSibling !== anchor) {
        const top = entry.body.scrollTop;
        entry.syncingScroll = true;
        try {
          if (anchor) host.insertBefore(entry.details, anchor);
          else host.prepend(entry.details);
          entry.body.scrollTop = entry.details.open && entry.following ? entry.body.scrollHeight : top;
          entry.lastTop = entry.body.scrollTop;
          entry.lastMaxTop = Math.max(0, entry.body.scrollHeight - entry.body.clientHeight);
        } finally {
          entry.syncingScroll = false;
        }
      }
      if (!step || step.response) entry.bubble?.remove();
    }
    function ensure(entry) {
      if (entry.details) return;
      const details = document.createElement('details'); details.className = 'agent-think';
      details.open = !entry.finished;
      const summary = document.createElement('summary'); details.appendChild(summary);
      const body = document.createElement('div'); body.className = 'agent-think-body'; details.appendChild(body);
      Object.assign(entry, {details, summary, body, following: entry.following ?? true, lastTop: 0, lastMaxTop: 0, userInput: false, syncingScroll: false});
      body.addEventListener('scroll', () => captureBody(entry), {passive: true});
      for (const name of ['wheel', 'touchstart', 'keydown', 'mousedown']) {
        body.addEventListener(name, () => { entry.userInput = true; }, {capture: true, passive: true});
      }
      entry.observer = typeof ResizeObserver === 'function' ? new ResizeObserver(() => { captureBody(entry); followBody(entry); }) : null;
      entry.observer?.observe(body);
      let restore = null;
      summary.addEventListener('click', () => { restore = preserveLayout(summary); });
      details.addEventListener('toggle', () => {
        restore?.(); restore = null;
        clearTimeout(entry.timer); entry.timer = null;
        if (details.open) { followBody(entry); entry.retryAt = 0; void sync(entry); }
      });
      mount(entry);
    }
    function paint(entry) {
      if (!entry.text && !(entry.prefix?.fields.reasoning > 0) && !entry.told?.observed) return;
      ensure(entry);
      captureBody(entry);
      const body = entry.body, savedTop = body.scrollTop;
      // Collapse once when this completion ends, including a tool hand-off
      // or interruption. Later archive fills and step -> terminal snapshots
      // must respect a disclosure the user has opened again.
      if (entry.finished && !entry.finalized) {
        entry.finalized = true;
        entry.details.open = false;
      }
      text(entry.summary, reasoningLabel(t, entry.finished, entry.durationMS));
      // The incremental renderer retains completed blocks and text nodes, so
      // code fences can be readable before the model finishes this call.
      const streaming = !entry.finished && !entry.error;
      if (entry.paintedText !== entry.text || entry.paintedStreaming !== streaming) {
        renderMarkdownInto(body, entry.text, {streaming, onFlush: () => { followBody(entry); changed(); }});
        entry.paintedText = entry.text; entry.paintedStreaming = streaming;
      }
      if (entry.error && !entry.notice) {
        entry.notice = document.createElement('small'); entry.notice.className = 'settings-desc';
        entry.notice.setAttribute('role', 'status'); entry.details.appendChild(entry.notice);
      }
      if (entry.notice) {
        text(entry.notice, entry.error?.message || '');
        entry.notice.classList.toggle('hidden', !entry.error);
      }
      mount(entry); changed();
      if (entry.details.open) {
        if (entry.following) followBody(entry);
        else {
          entry.syncingScroll = true;
          try {
            body.scrollTop = savedTop;
            entry.lastTop = body.scrollTop;
            entry.lastMaxTop = Math.max(0, body.scrollHeight - body.clientHeight);
          } finally {
            entry.syncingScroll = false;
          }
        }
      }
    }
    const followingArchive = entry => !!entry.finished || entry.liveTruncated && !!entry.details?.open;
    function later(entry, delay) {
      clearTimeout(entry.timer); entry.timer = null;
      if (current(entry) && visible() && followingArchive(entry)) {
        entry.timer = setTimeout(() => { entry.timer = null; void sync(entry); }, delay);
      }
    }
    async function sync(entry) {
      if (!current(entry) || !visible() || !entry.id || entry.loading || !followingArchive(entry)) return;
      // The conversation came with this heading: its archive is read when it is opened.
      if (entry.told && !entry.prefix && !entry.details?.open) return;
      const now = Date.now(), refresh = !entry.checked || !entry.prefix?.sealed;
      const wait = Math.max(entry.retryAt || 0, refresh ? entry.nextProbeAt || 0 : 0) - now;
      if (wait > 0) { later(entry, wait); return; }
      if (!refresh && (!entry.details?.open || entry.count >= (entry.prefix.fields.reasoning || 0))) return;
      const stage = entry.finished, generation = entry.generation, owner = session;
      const valid = () => current(entry) && visible() && session === owner && entry.generation === generation;
      entry.loading = true;
      try {
        if (refresh) {
          const prefix = await schedule(() => reader.readPrefix(owner, entry.id, valid));
          if (!valid() || !prefix) return;
          if (prefix.unknown_tail) throw new Error(t('chat.result_changed'));
          entry.stalled = entry.finished && !prefix.sealed && entry.prefix?.seq === prefix.seq
            ? (entry.stalled || 0) + 1 : 0;
          entry.prefix = prefix; entry.checked = true; entry.nextProbeAt = Date.now() + 1000;
          if (prefix.sealed && prefix.fields.reasoning > 0 && prefix.fields.terminal > 0 && prefix.fields.terminal <= 4096) {
            const part = await schedule(() => reader.readWindow(owner, entry.id, prefix, 'terminal', 0, valid));
            if (!valid() || !part) return;
            try {
              const ms = JSON.parse(part.text).reasoning_duration_ms;
              if (Number.isSafeInteger(ms) && ms >= 0) entry.durationMS = ms;
            } catch (_) { /* Historical timing is optional. */ }
          }
          remember(owner, entry);
          // The bounded live preview may be ahead of the archive flush. Keep
          // it intact, then resume at its Unicode offset when the log catches up.
          entry.offset = Math.min(entry.count, prefix.fields.reasoning || 0);
          const restore = preserveLayout(entry.summary, true); paint(entry); restore();
        }
        const prefix = entry.prefix;
        let pages = 0;
        while (valid() && entry.details?.open && entry.count < (prefix.fields.reasoning || 0)) {
          const offset = entry.count;
          const part = await schedule(() => reader.readWindow(owner, entry.id, prefix, 'reasoning', offset,
            () => valid() && !!entry.details?.open));
          if (!valid() || !part) return;
          // A newer live preview can arrive while this exact archive page is
          // in flight. Validate its overlap and append only the unseen suffix.
          const chars = [...part.text], overlap = Math.min(chars.length, entry.count - offset);
          if ([...entry.text].slice(offset, offset + overlap).join('') !== chars.slice(0, overlap).join('')) {
            throw new Error(t('chat.result_changed'));
          }
          entry.text += chars.slice(overlap).join(''); entry.count += chars.length - overlap;
          entry.offset = Math.min(entry.count, prefix.fields.reasoning); entry.error = null;
          // Catching up a long archive must not force full text layout for
          // every 4K network window. Paint a bounded batch or the current end.
          if (++pages % 8 === 0 || entry.count >= prefix.fields.reasoning) {
            const restore = preserveLayout(entry.summary, true); paint(entry); restore();
          }
        }
        if (!valid()) return;
        entry.error = null; entry.failures = 0; entry.retryAt = 0;
        { const restore = preserveLayout(entry.summary, true); paint(entry); restore(); }
      } catch (error) {
        if (valid()) {
          entry.error = error; entry.checked = false;
          entry.retryAt = Date.now() + Math.min(15000, 1000 * 2 ** Math.min(entry.failures++, 4));
          const restore = preserveLayout(entry.summary, true); paint(entry); restore();
        }
      } finally {
        entry.loading = false;
        if (current(entry)) {
          if (stage !== entry.finished || generation !== entry.generation) {
            entry.checked = false; entry.nextProbeAt = 0;
            queueMicrotask(() => { void sync(entry); });
          } else if (entry.error) later(entry, Math.max(1, entry.retryAt - Date.now()));
          else if (!entry.prefix?.sealed && !(entry.finished && entry.stalled >= 3)) later(entry, 1000);
        }
      }
    }
    function update(sessionID, turn, live, stepViews, steeringTargets, thinking) {
      session = sessionID; targets = new Map(steeringTargets || []);
      for (const step of turn.steps || []) {
        if (step.completion_id && !targets.has(step.completion_id)) targets.set(step.completion_id, stepViews.get(step.id));
      }
      const ids = new Set([...targets.keys(), ...(turn.completion_id ? [turn.completion_id] : [])]);
      if (live?.reasoning && !turn.completion_id) ids.add(''); // live legacy snapshots
      for (const id of ids) {
        let entry = entries.get(id);
        if (!entry) { entry = {id, text: '', count: 0, offset: 0, generation: 0, failures: 0, checked: false, loading: false}; entries.set(id, entry); }
        const active = live && id === (turn.completion_id || '');
        const finished = !live ? 'terminal' : !active || targets.has(id) ? 'step' : '';
        if (entry.finished !== finished) { entry.finished = finished; entry.checked = false; entry.nextProbeAt = 0; }
        if (finished && !entry.prefix) restore(sessionID, entry);
        if (finished && !entry.prefix && !entry.told && thinking?.[id]) {
          entry.told = thinking[id]; entry.durationMS ??= entry.told.duration_ms;
        }
        if (active && live.reasoning) {
          const preview = live.reasoning;
          // The native snapshot clips a UTF-8 prefix at 64 KiB. Its last rune
          // can leave up to three unused bytes. Never replace archive progress
          // with that same shorter preview on the next render.
          entry.liveTruncated = new TextEncoder().encode(preview).length >= (64 << 10) - 3;
          if (!entry.text.startsWith(preview)) {
            if (!preview.startsWith(entry.text)) { entry.generation++; entry.checked = false; entry.prefix = null; }
            entry.text = preview; entry.count = [...preview].length;
          }
        }
      }
      for (const entry of entries.values()) {
        // Retain observed calls even if an in-flight snapshot briefly lacks a
        // tool link. The next durable snapshot supplies their final placement.
        if (!ids.has(entry.id) && !entry.finished) entry.finished = 'step';
        paint(entry); void sync(entry);
      }
      lastVisible = visible();
    }
    return {
      update,
      syncScroll() { for (const entry of entries.values()) followBody(entry); },
      hasAnswer: () => [...entries.values()].some(entry => entry.details?.parentNode === answer),
      visibilityChanged() {
        const now = visible();
        if (!now) for (const entry of entries.values()) { clearTimeout(entry.timer); entry.timer = null; }
        if (now && !lastVisible) for (const entry of entries.values()) {
          followBody(entry);
          if (entry.error) { entry.checked = false; entry.retryAt = 0; }
          void sync(entry);
        }
        lastVisible = now;
      },
      dispose() { disposed = true; entries.forEach(entry => { clearTimeout(entry.timer); entry.observer?.disconnect(); entry.details?.remove(); entry.bubble?.remove(); }); entries.clear(); },
    };
  }
  return {createRow, forget};
}
