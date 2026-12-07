// A composer's unsent route belongs to its conversation, not the global picker.
// Host persistence is shared by native and web; async writes retain their owner.
const normalizeConversationRoute = value => {
  const route = value?.fallback_switch?.to || value;
  return {provider: String(route?.provider || ''), model: String(route?.model || ''), effort: String(value?.execution_effort ?? route?.effort ?? '')};
};
const sameConversationRoute = (a, b) => !!a && !!b && a.provider === b.provider && a.model === b.model && a.effort === b.effort;

export function createConversationRoutes({api, apply, invalidate = () => {}, fallback = () => ({}), fallbackReady = () => true, fallbackOrigin = () => 'inherited', onError = () => {}}) {
  const records = new Map(); let selected = null, disposed = false, adopted = false, displayedActive = '', userSinceEntry = false, applied = null, initialPin = null;
  const entry = id => {
    if (!records.has(id)) records.set(id, {revision: 0, saved: null, draft: null, sequence: 0, dirty: false, writing: false, blocked: false, writable: false, loaded: false, error: ''});
    return records.get(id);
  };
  const path = id => `/api/v1/agent/sessions/${encodeURIComponent(id)}/route`;
  const report = error => { if (!disposed) onError(error?.message || String(error)); };
  function observe(record, saved) {
    if (!saved || !Number.isSafeInteger(saved.revision) || saved.revision < record.revision) return;
    if (saved.revision > record.revision && !record.dirty) record.draft = null;
    record.revision = saved.revision;
    record.saved = saved.revision ? {...normalizeConversationRoute(saved), updated_at: saved.updated_at} : null;
  }
  function show(route, modelOrigin = 'explicit') {
    if (disposed || !route?.provider) return;
    const next = normalizeConversationRoute(route);
    if (sameConversationRoute(applied, next) && applied.modelOrigin === modelOrigin) return;
    applied = {...next, modelOrigin};
    // apply's provider/model requests have their own route revision fence.
    return Promise.resolve(apply(next, {modelOrigin})).catch(report);
  }
  async function persist(id, record) {
    if (disposed || !id || !record.writable || !record.loaded || !record.dirty || record.writing || record.blocked) return;
    const sequence = record.sequence, route = {...record.draft}, expected = record.revision;
    record.writing = true;
    try {
      const saved = await api('PUT', path(id), {...route, expected_revision: expected});
      if (record.retired) return;
      observe(record, saved);
      if (record.sequence === sequence) { record.dirty = false; record.draft = {...route, updated_at: saved.updated_at}; }
    } catch (error) {
      if (record.retired) return;
      // An uncertain acknowledgement is reconciled by a read, never by blindly
      // overwriting a later selection in another browser or native window.
      let recovered = false;
      if (!disposed) {
        try {
          const saved = await api('GET', path(id)); observe(record, saved);
          if (sameConversationRoute(normalizeConversationRoute(saved), route) && saved.revision > 0) {
            recovered = true;
            if (record.sequence === sequence) { record.dirty = false; record.draft = {...route, updated_at: saved.updated_at}; }
          }
        } catch (_) { /* The original save failure is the useful user-facing error. */ }
      }
      if (!recovered && !record.retired) { record.blocked = true; report(error); }
    } finally {
      record.writing = false;
      if (!disposed && record.sequence !== sequence && record.dirty && !record.blocked) void persist(id, record);
    }
  }
  function preferred(record, state) {
    const snapshot = state.snapshot;
    const latest = state.turns?.at(-1) || snapshot?.turns?.at(-1);
    const draft = record.draft || record.saved;
    // A choice made before a newer admitted turn is historical, not an unsent
    // override. A user choice during that turn remains their next-message draft.
    const recentDraft = record.dirty || draft && (!latest?.accepted_at || Date.parse(draft.updated_at || '') >= Date.parse(latest.accepted_at));
    // Saved composer preferences may have inherited an obsolete configured ID.
    // Validate them on entry, without rewriting the model of an admitted turn.
    const draftChoice = {route: draft, modelOrigin: record.draft ? record.draftModelOrigin || 'explicit' : 'inherited'};
    return recentDraft && draft?.provider ? draftChoice
      : latest?.provider ? {route: latest}
      : snapshot?.provider ? {route: snapshot}
      : snapshot?.instance?.provider ? {route: snapshot.instance}
      : draft?.provider ? draftChoice : {route: fallback(), modelOrigin: fallbackOrigin(), fallback: true};
  }
  return {
    hasChoice() { return adopted && !!applied?.provider; },
    intent() {
      if (disposed || selected === null) return;
      // A provider click owns this conversation while its catalog is pending;
      // only changed(user:true) can publish the completed route afterward.
      initialPin = null; userSinceEntry = true; displayedActive = ''; adopted = true; applied = null;
    },
    update(state) {
      if (disposed) return;
      const id = state.selected || '', switched = selected !== id;
      if (switched) { const from = selected; selected = id; adopted = false; displayedActive = ''; userSinceEntry = false; applied = null; initialPin = null; invalidate({from, to: id}); }
      const record = entry(id), snapshot = state.snapshot?.id === id ? state.snapshot : null;
      if (snapshot) {
        record.loaded = true; record.writable = snapshot.origin !== 'legacy' && !snapshot.storage_error && !snapshot.internal && !snapshot.composer_route_error;
        observe(record, snapshot.composer_route);
        if (snapshot.composer_route_error && record.error !== snapshot.composer_route_error) { record.error = snapshot.composer_route_error; report(record.error); }
      }
      const pending = state.pending?.body, active = snapshot?.active;
      if (!adopted && (snapshot || pending || !id || record.loaded)) {
        const choice = active?.provider ? {route: active} : pending?.provider ? {route: pending} : preferred(record, {...state, snapshot});
        // Observe this conversation's ownership now, but never pin an origin-
        // local fallback while the host's persisted default is still unknown.
        if (choice.fallback && !fallbackReady()) return;
        adopted = true; displayedActive = active?.id || '';
        const initial = choice.route;
        const resolution = show(initial, choice.modelOrigin);
        if (id && snapshot && record.writable && !record.saved && !record.draft && !snapshot.provider && !snapshot.instance?.provider && !state.turns?.length && !snapshot.turns?.length && initial?.provider) {
          const pin = route => { record.draft = normalizeConversationRoute(route); record.draftModelOrigin = choice.modelOrigin || 'explicit'; record.sequence++; record.dirty = true; };
          if (choice.modelOrigin === 'inherited' && /^(api|local):/.test(initial.provider)) {
            // Never turn an unchecked fallback into a durable explicit model.
            // Discovery may finish after switching chats or a new user choice.
            const sequence = record.sequence, application = applied;
            const finish = route => {
              if (initialPin !== finish || disposed || selected !== id || records.get(id) !== record || !record.writable || record.saved || record.draft || record.sequence !== sequence || applied !== application || route?.provider !== initial.provider || !route.model) return;
              initialPin = null; pin(route); void persist(id, record);
            };
            initialPin = finish;
            Promise.resolve(resolution).then(finish);
          } else pin(initial);
        }
      } else if (adopted && snapshot && !userSinceEntry && !pending) {
        // A forced input may update effort inside the same turn. show() skips
        // unchanged values; a user's unsent choice still wins until re-entry.
        if (active?.id) { displayedActive = active.id; show(active); }
        else if (displayedActive && !active) { displayedActive = ''; const choice = preferred(record, state); show(choice.route, choice.modelOrigin); }
        else if (!active && snapshot.composer_route?.revision > 0 && !record.dirty && !record.draft) { const choice = preferred(record, state); show(choice.route, choice.modelOrigin); }
      }
      if (snapshot) void persist(id, record);
    },
    changed(value, {user = false} = {}) {
      if (disposed || selected === null) return;
      if (!user) { initialPin?.(value); return; }
      const route = normalizeConversationRoute(value), record = entry(selected);
      if (selected && (!record.loaded || !record.writable)) return;
      initialPin = null; userSinceEntry = true; displayedActive = ''; adopted = true;
      applied = {...route, modelOrigin: 'explicit'};
      record.draft = route; record.draftModelOrigin = 'explicit'; record.sequence++; record.dirty = true; record.blocked = false;
      void persist(selected, record);
    },
    forget(id) {
      const record = records.get(id);
      if (record) { record.retired = true; record.dirty = false; record.writable = false; records.delete(id); }
    },
    dispose() { disposed = true; initialPin = null; invalidate(); },
  };
}
