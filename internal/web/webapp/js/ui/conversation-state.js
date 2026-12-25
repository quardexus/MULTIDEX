import { createRequestID } from '../api.js';

export const HISTORY_PAGE_SIZE = 30;

// The HTTP snapshot is authoritative; SSE only asks for reconciliation.
export function createConversationController({ api, onChange, onPresentation, onDeleted = () => {}, onSubmissionResolved = () => {}, loadPending = () => ({}), savePending = () => {}, loadSelected = () => '', saveSelected = () => {}, seenPresentation = () => '', markPresentation = () => {} }) {
  // Restore this window's selection synchronously, before presentation events
  // or user actions can choose another session. History still loads on opening.
  const restored = loadSelected();
  const selected = typeof restored === 'string' && restored.length <= 256 && restored.trim() === restored ? restored : '';
  const state = { selected, snapshot: null, turns: [], thinking: {}, nextBefore: selected ? null : 0, sessions: [], activeOverflow: [], listTotal: 0, nextCursor: '', loadingMore: false, moreError: '', clearing: false, pending: null, submitting: false, error: '', visible: false, historyVisible: false, listing: false, listLoaded: false, listError: '', creating: false, creatingID: '', createError: '', stopping: false, deleting: [] };
  const pending = loadPending() || {};
  state.pending = pending[selected] || null;
  let selectionEpoch = 0;
  let timer = 0;
  let refreshTask = null, listTask = null, listTimer = 0, disposed = false, deleteChain = Promise.resolve();
  let presentationInitialized = false, baselinePresentation = '';
  let listEpoch = 0;
  const pendingStops = new Set();
  const deletedSessions = new Set();
  const submittingSessions = new Set();
  let foregroundSubmitting = 0;
  const stopKey = (id, turn) => `${id}:${turn}`;
  const syncSubmitting = () => { state.submitting = state.creating || foregroundSubmitting > 0 || submittingSessions.has(state.selected); };
  const emit = () => { state.stopping = pendingStops.has(stopKey(state.selected, state.snapshot?.active?.id)); onChange(state); };
  const persist = () => savePending(pending);
  const requestPath = (id, request) => `/api/v1/agent/sessions/${encodeURIComponent(id)}/requests/${encodeURIComponent(request)}`;
  const sessionPath = id => `/api/v1/agent/sessions/${encodeURIComponent(id)}`;

  function resolveSubmission(id, item, outcome, receipt) {
    // Concurrent receipt probes may finish after the same request was settled
    // or another draft was submitted. Only this exact pending object owns it.
    if (pending[id] !== item) return;
    delete pending[id]; persist();
    if (id === state.selected && state.pending === item) state.pending = null;
    if (!disposed) onSubmissionResolved({sessionID: id, request: item.body, outcome, receipt});
  }

  function presentation(value, live = false) {
    if (disposed || !value?.id || deletedSessions.has(value.session_id)) return;
    presentationInitialized = true;
    // The first list can observe a newly issued command before its live SSE
    // arrives. Unlike that snapshot, SSE never replays historical commands.
    if (value.id === seenPresentation() && !(live && value.id === baselinePresentation)) return;
    baselinePresentation = '';
    markPresentation(value.id);
    onPresentation(value);
    void select(value.session_id);
  }
  function queueList() {
    if (disposed || !state.visible || listTimer) return;
    listTimer = setTimeout(() => { listTimer = 0; void list(); }, 250);
  }
  async function list({more = false, reset = false} = {}) {
    if (disposed || state.clearing) return;
    if (reset) {
      ++listEpoch; listTask = null;
      state.sessions = state.sessions.slice(0,HISTORY_PAGE_SIZE);
      state.nextCursor = ''; state.loadingMore = false; state.moreError = '';
    }
    if (listTask) { if (!more) listTask.dirty = true; return listTask.promise; }
    if (more && !state.nextCursor) return;
    const task = { dirty: false }, presentationAtStart = seenPresentation(), epoch = listEpoch;
    const cursor = more ? state.nextCursor : '';
    listTask = task; state.listing = true; state.loadingMore = more; emit();
    task.promise = (async () => {
      try {
        const result = await api('GET', `/api/v1/agent/sessions?limit=${HISTORY_PAGE_SIZE}${cursor ? '&cursor='+encodeURIComponent(cursor) : ''}`);
        if (disposed || epoch !== listEpoch) return;
        const incoming = (result.sessions || []).filter(session => !deletedSessions.has(session.id));
        const retainOlder = !reset && !more && state.sessions.length > HISTORY_PAGE_SIZE && !!result.next_cursor;
        const merged = new Map((more ? [...state.sessions,...incoming] : retainOlder ? [...incoming,...state.sessions.filter(s=>!incoming.some(next=>next.id===s.id))] : incoming).map(session=>[session.id,session]));
        state.sessions = [...merged.values()];
        if (!more) state.activeOverflow = (result.active || []).filter(session => !deletedSessions.has(session.id));
        state.listTotal = Number.isSafeInteger(result.total) ? result.total : state.sessions.length;
        if (!retainOlder || !state.nextCursor && state.listTotal > state.sessions.length) state.nextCursor = result.next_cursor || '';
        state.listLoaded = true; state.listError = ''; state.moreError = '';
        if (!more && presentationAtStart === seenPresentation()) {
          // An old presentation is only a baseline: it must not replace this
          // window's restored selection or select a session in a fresh window.
          // Live commands and reconnect reconciliation still present their
          // exact session after this initial snapshot.
          if (presentationInitialized) presentation(result.presentation);
          else {
            presentationInitialized = true;
            baselinePresentation = result.presentation?.id || '';
            if (baselinePresentation) markPresentation(baselinePresentation);
          }
        }
      } catch (error) { if (!disposed && epoch === listEpoch) { if (more) state.moreError = error.message; else state.listError = error.message; } }
      finally {
        if (listTask === task) {
          listTask = null;
          if (!disposed) { state.listing = false; state.loadingMore = false; emit(); if (task.dirty) queueList(); }
        }
      }
    })();
    return task.promise;
  }
  function schedule() {
    clearTimeout(timer);
    if (state.visible && !state.deleting.includes(state.selected) && (state.snapshot?.active || state.pending || state.snapshot?.queue?.some(item => ['queued','steering','dispatching','steer_dispatching'].includes(item.state)))) timer = setTimeout(() => { void refresh(); }, 1500);
  }
  function promoteQuestionDurability(saved, incoming, snapshot) {
    if (!saved.questions?.length) return saved;
    const confirmed = new Map((incoming.questions || []).map(question => [question.question_id, question]));
    let changed = false;
    const questions = saved.questions.map(question => {
      const next = confirmed.get(question.question_id);
      if (!next || next.session_id !== snapshot.id || question.session_id !== next.session_id || next.turn_id !== saved.id || question.turn_id !== next.turn_id) return question;
      let updated = question;
      if (updated.durable !== true && next.durable === true &&
          updated.revision === next.revision && updated.state === next.state &&
          Number.isSafeInteger(snapshot.durable_revision) && Number.isSafeInteger(next.revision) && next.revision > 0 && next.revision <= snapshot.durable_revision) {
        updated = {...updated, durable: true};
        changed = true;
      }
      if (updated.state === 'interrupted' && updated.answerable === true && next.state === 'interrupted' && next.answerable !== true) {
        updated = {...updated, answerable: false};
        changed = true;
      }
      return updated;
    });
    // A disk commit or a newer turn can update this server projection without
    // changing the turn's revision. Keep cached content and preserve object
    // identity on unchanged polls. Older pages cannot revoke durability.
    return changed ? {...saved, questions} : saved;
  }
  function merge(snapshot, older = false) {
    const rows = new Map(state.turns.map(turn => [turn.id, turn]));
    for (const turn of [...(snapshot.turns || []), ...(snapshot.active ? [snapshot.active] : [])]) {
      const saved = rows.get(turn.id);
      if (!saved || (saved.revision || 0) < turn.revision) rows.set(turn.id, turn);
      else if (saved.revision === turn.revision) rows.set(turn.id, promoteQuestionDurability(saved, turn, snapshot));
    }
    state.turns = [...rows.values()].sort((a, b) => a.number - b.number);
    if (snapshot.thinking) state.thinking = {...state.thinking, ...snapshot.thinking};
    if (!state.snapshot || !older) state.snapshot = snapshot;
    if (!older) {
      // An acknowledged Stop stays pending even when observing its result fails.
      const prefix = `${snapshot.id}:`, activeKey = stopKey(snapshot.id, snapshot.active?.id);
      for (const key of pendingStops) if (key.startsWith(prefix) && key !== activeKey) pendingStops.delete(key);
    }
    if (older || state.nextBefore === null) state.nextBefore = snapshot.next_before || 0;
  }
  async function resolvePending(id, epoch) {
    const item = pending[id];
    if (!item) return null;
    try {
      const receipt = await api('GET', requestPath(id, item.body.request_id));
      resolveSubmission(id, item, 'accepted', receipt);
      return receipt;
    } catch (error) {
      if (pending[id] === item) {
        item.retryable = error.status === 404;
        if (id === state.selected && epoch === selectionEpoch) {
          state.pending = item;
          if (error.status !== 404) state.error = error.message;
        }
      }
      return null;
    }
  }
  async function refresh() {
    if (!state.selected || state.deleting.includes(state.selected)) return;
    const id = state.selected, epoch = selectionEpoch;
    if (refreshTask?.id === id && refreshTask.epoch === epoch) { refreshTask.dirty = true; return refreshTask.promise; }
    const task = { id, epoch };
    task.promise = (async () => {
      try {
        await resolvePending(id, epoch);
        const snapshot = await api('GET', sessionPath(id) + '?limit=40');
        if (epoch !== selectionEpoch || id !== state.selected || snapshot.revision < (state.snapshot?.revision || 0)) return;
        const wasActive = !!state.snapshot?.active;
        merge(snapshot);
        if (wasActive && !snapshot.active && state.historyVisible) queueList();
        state.error = '';
        emit();
      } catch (error) {
        if (epoch === selectionEpoch && id === state.selected) {
          if (error.status === 404) forget(id);
          else { state.error = error.message; emit(); }
        }
      }
      finally {
        if (refreshTask === task) refreshTask = null;
        if (task.dirty && state.visible && epoch === selectionEpoch) void refresh();
        else schedule();
      }
    })();
    refreshTask = task;
    return task.promise;
  }
  async function select(id) {
    if (disposed || deletedSessions.has(id)) return;
    if (id !== state.selected) {
      ++selectionEpoch;
      state.selected = id; state.createError = '';
      saveSelected(id);
      state.snapshot = null;
      state.turns = []; state.thinking = {};
      state.nextBefore = null;
      state.pending = pending[id] || null;
      state.error = '';
      syncSubmitting();
      emit();
    }
    return refresh();
  }
  function forget(id, notify = true) {
    if (!id || disposed || deletedSessions.has(id)) return;
    deletedSessions.add(id);
    state.sessions = state.sessions.filter(session => session.id !== id);
    state.activeOverflow = state.activeOverflow.filter(session => session.id !== id);
    state.listTotal = Math.max(0,state.listTotal-1);
    if (pending[id]) { delete pending[id]; persist(); }
    submittingSessions.delete(id);
    for (const key of pendingStops) if (key.startsWith(id + ':')) pendingStops.delete(key);
    if (state.selected === id) {
      ++selectionEpoch;
      state.selected = ''; state.snapshot = null; state.turns = []; state.thinking = {};
      saveSelected('');
      state.nextBefore = 0; state.pending = null; state.error = ''; state.createError = '';
      syncSubmitting();
    }
    if (notify) { schedule(); emit(); }
    onDeleted(id);
  }
  async function remove(id) {
    if (disposed || state.clearing || !id || state.deleting.includes(id)) return false;
    if (deletedSessions.has(id)) return true;
    state.deleting = [...state.deleting, id]; emit();
    const run = deleteChain.then(() => {
      if (disposed || deletedSessions.has(id)) return;
      return api('DELETE', sessionPath(id));
    });
    deleteChain = run.catch(() => {});
    try {
      await run;
      forget(id); return true;
    } catch (error) {
      // Another window may have already removed this exact history entry.
      if (error.status === 404) { forget(id); return true; }
      throw error;
    } finally {
      state.deleting = state.deleting.filter(value => value !== id);
      if (!disposed) emit();
    }
  }
  async function removeAll() {
    if (disposed || state.clearing || state.deleting.length) return;
    ++listEpoch; listTask = null; state.listing = false; state.loadingMore = false;
    state.clearing = true; emit();
    try {
      const result = await api('DELETE','/api/v1/agent/sessions',{confirm:true},0);
      if (disposed) return result;
      for (const id of result.deleted_sessions || []) forget(id,false);
      schedule(); emit(); return result;
    } finally {
      state.clearing = false;
      if (!disposed) { emit(); await list({reset:true}); }
    }
  }
  async function create(onCreated, editTarget) {
    if (state.submitting || disposed) return;
    const epoch = selectionEpoch;
    state.submitting = true; state.creating = true; state.createError = ''; emit();
    try {
      const body = { present: false };
      if (editTarget) body.edit_target = { app: editTarget.app, version: editTarget.version,
        ...(['stable', 'beta', 'nightly'].includes(editTarget.channel) ? { channel: editTarget.channel } : {}) };
      const snapshot = await api('POST', '/api/v1/agent/sessions', body);
      if (epoch !== selectionEpoch || disposed) { if (!disposed) void list(); return; }
      // A caller that owns an asynchronous admission (such as a native-model
      // preparation) must claim the exact server-created session before this
      // controller presents it. A cancelled owner may leave the empty session
      // in history, but can never post a message into it.
      if (onCreated && onCreated(snapshot) === false) { void list(); return; }
      // The new-chat composer turns into exactly this chat while it is being
      // selected, whoever created it: a send, New chat, a schedule or an edit.
      state.creatingID = snapshot.id;
      const selection = select(snapshot.id), selectedEpoch = selectionEpoch;
      await selection;
      if (disposed || selectedEpoch !== selectionEpoch || state.selected !== snapshot.id) return;
      void list();
      return snapshot;
    } catch (error) { if (epoch === selectionEpoch && !disposed) { state.error = state.createError = error.message; emit(); } }
    finally { state.creating = false; state.creatingID = ''; syncSubmitting(); emit(); }
  }
  async function createForTarget(allowed) {
    if (disposed) return '';
    const attachToCurrent = state.selected === '' && !state.creating && !submittingSessions.has('');
    const epoch = selectionEpoch;
    if (attachToCurrent) { state.creating = true; state.createError = ''; syncSubmitting(); emit(); }
    try {
      const snapshot = await api('POST', '/api/v1/agent/sessions', { present: false });
      if (disposed) return '';
      if (!allowed(snapshot.id, true)) { void list(); return ''; }
      if (attachToCurrent && epoch === selectionEpoch && state.selected === '') {
        state.creatingID = snapshot.id;
        const selection = select(snapshot.id);
        await selection;
        void list();
        return snapshot.id;
      }
      // User already opened another chat (or switched away while POST /sessions
      // was in flight): keep their current view intact and deliver in background.
      void list();
      return snapshot.id;
    } catch (error) {
      if (attachToCurrent && epoch === selectionEpoch && !disposed) {
        state.error = state.createError = error.message; emit();
      }
      throw error;
    } finally {
      if (attachToCurrent) { state.creating = false; state.creatingID = ''; syncSubmitting(); emit(); }
    }
  }
  async function postPending(id, item, { background = false } = {}) {
    const epoch = selectionEpoch, foreground = !background;
    submittingSessions.add(id);
    if (foreground) ++foregroundSubmitting;
    syncSubmitting();
    if (foreground || id === state.selected) emit();
    try {
      const receipt = await api('POST', sessionPath(id) + '/messages', item.body);
      resolveSubmission(id, item, 'accepted', receipt);
      if (id === state.selected) await refresh();
      void list();
      return receipt;
    } catch (error) {
      // A concurrent receipt probe may already have settled this submission.
      // Its late POST failure must not reject or probe a replacement request.
      if (pending[id] !== item) return;
      if (error.status >= 400 && error.status < 500 && error.status !== 408) {
        resolveSubmission(id, item, 'rejected');
        if (!disposed && id !== state.selected) throw error;
      } else {
        const accepted = await resolvePending(id, id === state.selected ? epoch : selectionEpoch);
        if (accepted) { if (id === state.selected) await refresh(); void list(); return accepted; }
        if (pending[id] !== item) return;
      }
      if (!disposed && id === state.selected) { state.error = error.message; emit(); }
      schedule();
    } finally {
      submittingSessions.delete(id);
      if (foreground) foregroundSubmitting = Math.max(0, foregroundSubmitting - 1);
      syncSubmitting();
      if (!disposed && (foreground || id === state.selected)) emit();
    }
  }
  async function submit(text, route, admission, attachments = [], options = {}) {
    if (disposed || (!text.trim() && !attachments.length)) return;
    const hasTarget = !!options && Object.prototype.hasOwnProperty.call(options, 'targetSession');
    const allowed = (id, created = false) => !disposed && (!admission || admission({sessionID: id, created}) !== false);
    let id;
    if (hasTarget) {
      const target = options.targetSession || '';
      if (target) {
        if (deletedSessions.has(target) || pending[target] || submittingSessions.has(target)) return;
        if (target === state.selected && (state.snapshot?.active || state.snapshot?.origin === 'legacy')) return;
        id = target;
      } else {
        id = await createForTarget(allowed);
        if (!id || disposed || deletedSessions.has(id) || pending[id] || submittingSessions.has(id)) return;
      }
    } else {
      if (state.submitting || state.pending || state.snapshot?.active || state.snapshot?.origin === 'legacy') return;
      id = state.selected;
      if (!id) {
        const created = await create(snapshot => allowed(snapshot.id, true));
        if (!created || disposed || state.selected !== created.id) return;
        id = created.id;
      }
    }
    // This is deliberately immediately before creating the durable pending
    // message and its POST. Stop, New, selection, route and disposal may all
    // happen while create() or native preparation is awaiting.
    if (!allowed(id)) return;
    let requestID;
    try { requestID = createRequestID(); }
    catch (error) {
      if (id === state.selected) { state.error = error.message || String(error); emit(); return; }
      throw error;
    }
    const item = { body: { request_id: requestID, text, provider: route.provider, model: route.model || '', present: false }, retryable: false };
    if (route.effort) item.body.effort = route.effort;
    if (attachments.length) item.body.attachments = [...attachments];
    pending[id] = item;
    const background = hasTarget && id !== state.selected;
    if (id === state.selected) state.pending = item;
    persist();
    if (id === state.selected) emit();
    return postPending(id, item, { background });
  }
  async function retry() {
    const id = state.selected, item = pending[id];
    if (disposed || !item || state.submitting) return;
    const receipt = await resolvePending(id, selectionEpoch);
    if (receipt) { await refresh(); return receipt; }
    // Another Retry can settle this item while this probe is in flight. A
    // stale 404 cannot revive it after rejection, acceptance or disposal.
    if (!disposed && !state.submitting && pending[id] === item && id === state.selected && item.retryable) return postPending(id, item);
  }
  async function stop() {
    const id = state.selected, turn = state.snapshot?.active?.id, epoch = selectionEpoch;
    const key = stopKey(id, turn);
    if (disposed || !turn || pendingStops.has(key) || state.snapshot?.live?.stopping) return;
    const current = () => !disposed && epoch === selectionEpoch && state.selected === id && state.snapshot?.active?.id === turn;
    pendingStops.add(key); emit();
    try {
      await api('POST', sessionPath(id) + `/turns/${encodeURIComponent(turn)}/stop`, {});
      if (current()) await refresh();
    } catch (error) {
      pendingStops.delete(key);
      if (current()) { state.error = error.message; emit(); }
    } finally { if (!disposed) emit(); }
  }
  async function older() {
    const id = state.selected, epoch = selectionEpoch, before = state.nextBefore;
    if (!before) return;
    try {
      const snapshot = await api('GET', sessionPath(id) + `?before=${before}&limit=40`);
      if (epoch !== selectionEpoch) return;
      merge(snapshot, true); emit();
    } catch (error) { if (epoch === selectionEpoch) { state.error = error.message; emit(); } }
  }
  function changed(event) {
    if (Array.isArray(event.deleted_sessions)) {
      for (const id of event.deleted_sessions) forget(id,false);
      schedule(); emit();
      if (state.visible && state.historyVisible) queueList();
      return;
    }
    if (event.deleted) {
      forget(event.session_id);
      if (state.visible && state.historyVisible) queueList();
      return;
    }
    if (deletedSessions.has(event.session_id)) return;
    presentation(event.presentation, true);
    if (state.visible && state.selected === event.session_id) void refresh();
    if (state.visible && (state.historyVisible || !state.selected)) queueList();
  }
  function visible(value) { state.visible = value; if (value) { void list(); void refresh(); } else { clearTimeout(listTimer); listTimer = 0; } schedule(); }
  return { state, list, loadMore: () => list({more:true}), select, create, submit, retry, stop, older, remove, removeAll, changed, visible, refresh, historyVisible(value) { state.historyVisible = !!value; }, dispose() { disposed = true; state.visible = false; clearTimeout(timer); clearTimeout(listTimer); ++selectionEpoch; ++listEpoch; } };
}
