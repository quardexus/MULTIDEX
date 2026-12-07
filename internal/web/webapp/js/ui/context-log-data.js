// Exact, read-only context-log data. Every archive window is pinned to the
// server-derived sequence/byte prefix; selection changes return null.
const contextLogObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const contextLogInteger = value => Number.isSafeInteger(value) && value >= 0;
const contextLogOwn = (value, key) => Object.prototype.hasOwnProperty.call(value, key);
const contextLogChanged = () => new Error('Context log data changed while reading.');

export function createContextLogReader(api) {
  let inputCache = null, terminalCache = null;
  const route = (sessionID, callID = '') => `/api/v1/agent/sessions/${encodeURIComponent(sessionID)}${callID ? `/calls/${encodeURIComponent(callID)}` : ''}`;
  const current = isCurrent => typeof isCurrent === 'function' && isCurrent();

  function validatePrefix(value, sessionID, callID) {
    if (!contextLogObject(value) || value.session_id !== sessionID || value.call_id !== callID ||
        !Number.isSafeInteger(value.seq) || value.seq <= 0 || !Number.isSafeInteger(value.bytes) || value.bytes <= 0 ||
        !contextLogObject(value.fields) || typeof value.sealed !== 'boolean' || typeof value.source !== 'string' ||
        (contextLogOwn(value, 'unknown_tail') && typeof value.unknown_tail !== 'boolean')) throw contextLogChanged();
    for (const [field, total] of Object.entries(value.fields)) {
      if (!/^[a-z][a-z0-9_/-]{0,95}$/.test(field) || !contextLogInteger(total)) throw contextLogChanged();
    }
    return { ...value, fields: { ...value.fields } };
  }

  function validatePart(part, prefix, field, offset, total) {
    const count = typeof part?.text === 'string' ? [...part.text].length : -1;
    if (!contextLogObject(part) || part.field !== field || part.seq !== prefix.seq || part.bytes !== prefix.bytes ||
        part.offset !== offset || part.total !== total || !contextLogInteger(part.next_offset) ||
        part.next_offset !== offset + count || part.next_offset > total || count > 4096 || (count === 0 && offset < total) ||
        part.sealed !== prefix.sealed || part.source !== prefix.source || !!part.unknown_tail !== !!prefix.unknown_tail) throw contextLogChanged();
    return count;
  }

  async function readPrefix(sessionID, callID, isCurrent = () => true) {
    if (!current(isCurrent)) return null;
    const value = await api('GET', route(sessionID, callID));
    return current(isCurrent) ? validatePrefix(value, sessionID, callID) : null;
  }

  // A single bounded page, also used by the conversation's lazy thinking
  // disclosures. Never mix windows from different archive observations.
  async function readWindow(sessionID, callID, prefixValue, field, offset, isCurrent = () => true) {
    if (!current(isCurrent)) return null;
    const prefix = validatePrefix(prefixValue, sessionID, callID);
    const total = prefix.fields[field];
    if (!contextLogInteger(offset) || !contextLogInteger(total) || offset > total) throw contextLogChanged();
    const query = `field=${encodeURIComponent(field)}&seq=${prefix.seq}&bytes=${prefix.bytes}&offset=${offset}&limit=4096`;
    const part = await api('GET', `${route(sessionID, callID)}/text?${query}`);
    if (!current(isCurrent)) return null;
    validatePart(part, prefix, field, offset, total);
    return part;
  }

  async function readField(sessionID, callID, prefixValue, field, isCurrent = () => true) {
    if (!current(isCurrent)) return null;
    if (typeof sessionID !== 'string' || !sessionID || typeof callID !== 'string' || !callID ||
        typeof field !== 'string' || !/^[a-z][a-z0-9_/-]{0,95}$/.test(field)) throw contextLogChanged();
    const prefix = validatePrefix(prefixValue, sessionID, callID);
    const base = { field, observed: contextLogOwn(prefix.fields, field), text: null, total: null,
      seq: prefix.seq, bytes: prefix.bytes, sealed: prefix.sealed, source: prefix.source, unknownTail: !!prefix.unknown_tail };
    if (!base.observed) return base;
    base.total = prefix.fields[field];
    // Input is immutable once Begin succeeds, even while the same call grows.
    // Terminal data is meaningful only at its exact observed prefix.
    const key = field === 'input' ? `${sessionID}\n${callID}\ninput\n${base.total}` :
      `${sessionID}\n${callID}\n${prefix.seq}\n${prefix.bytes}\n${field}\n${base.total}\n${prefix.sealed}\n${prefix.source}\n${!!prefix.unknown_tail}`;
    const cached = field === 'input' ? inputCache : field === 'terminal' ? terminalCache : null;
    if (cached?.key === key) return current(isCurrent) ? { ...cached.value } : null;
    if (base.total === 0) {
      const value = { ...base, text: '' };
      if (field === 'input') inputCache = { key, value };
      if (field === 'terminal') terminalCache = { key, value };
      return current(isCurrent) ? { ...value } : null;
    }
    let offset = 0;
    const chunks = [];
    while (offset < base.total) {
      if (!current(isCurrent)) return null;
      const part = await readWindow(sessionID, callID, prefix, field, offset, isCurrent);
      if (!part || !current(isCurrent)) return null;
      chunks.push(part.text);
      offset = part.next_offset;
    }
    const value = { ...base, text: chunks.join('') };
    if ([...value.text].length !== base.total) throw contextLogChanged();
    if (!current(isCurrent)) return null;
    if (field === 'input') inputCache = { key, value };
    if (field === 'terminal') terminalCache = { key, value };
    return { ...value };
  }

  function parseObject(text, label) {
    let value;
    try { value = JSON.parse(text); } catch (_) { throw new Error(`Invalid archived ${label}.`); }
    if (!contextLogObject(value)) throw new Error(`Invalid archived ${label}.`);
    return value;
  }

  function validateInput(value, sessionID, turn) {
    if (value.session_id !== sessionID || value.turn_id !== turn.id || value.turn_number !== turn.number ||
        typeof value.request_id !== 'string' || !value.request_id ||
        (typeof turn.request_id === 'string' && turn.request_id && value.request_id !== turn.request_id) ||
        typeof value.provider !== 'string' || typeof value.model !== 'string' ||
        typeof value.profile !== 'string' || typeof value.managed_tools !== 'boolean' || typeof value.system !== 'string' ||
        !Array.isArray(value.messages) || value.messages.some(message => !contextLogObject(message) || typeof message.role !== 'string' || typeof message.content !== 'string') ||
        (contextLogOwn(value, 'context') && !contextLogObject(value.context))) throw new Error('Invalid archived input.');
    if (contextLogOwn(value, 'messages_capture') || contextLogOwn(value, 'logical_messages')) {
      const logical = value.logical_messages;
      if (value.messages_capture !== 'native_delta' || !value.provider.startsWith('cli:') || value.context?.native?.action !== 'resume' ||
          !contextLogObject(logical) || !contextLogInteger(logical.count) || !contextLogInteger(logical.utf8_bytes) ||
          typeof logical.sha256 !== 'string' || !/^[a-f0-9]{64}$/.test(logical.sha256)) throw new Error('Invalid archived message capture.');
    }
    if (contextLogOwn(value, 'context_capture') &&
        (value.context_capture !== 'metadata' || !contextLogObject(value.context))) throw new Error('Invalid archived context capture.');
    const checkpoint = value.context?.checkpoint;
    if (checkpoint !== undefined && checkpoint !== null && (!contextLogObject(checkpoint) ||
        typeof checkpoint.id !== 'string' || !checkpoint.id || !/^[a-f0-9]{64}$/.test(checkpoint.sha256) ||
        typeof checkpoint.summary !== 'string' || !/^[a-f0-9]{64}$/.test(checkpoint.summary_sha256) ||
        !Number.isSafeInteger(checkpoint.through_turn) || checkpoint.through_turn <= 0 ||
        !Number.isSafeInteger(value.context.scope?.through_turn) || checkpoint.through_turn > value.context.scope.through_turn ||
        !contextLogObject(checkpoint.worker) || typeof checkpoint.worker.session_id !== 'string' || !checkpoint.worker.session_id ||
        typeof checkpoint.worker.turn_id !== 'string' || !checkpoint.worker.turn_id || typeof checkpoint.worker.call_id !== 'string' || !checkpoint.worker.call_id)) throw new Error('Invalid archived checkpoint.');
    return value;
  }

  function validateTerminal(value) {
    if (typeof value.output_field !== 'string' || typeof value.finish_reason !== 'string' ||
        (contextLogOwn(value, 'reported_model') && typeof value.reported_model !== 'string') ||
        (contextLogOwn(value, 'usage') && value.usage !== null && !contextLogObject(value.usage)) ||
        (contextLogOwn(value, 'capacity') && value.capacity !== null && !contextLogObject(value.capacity))) throw new Error('Invalid archived terminal.');
    return value;
  }

  async function load(sessionID, isCurrent = () => true) {
    if (!current(isCurrent)) return null;
    if (typeof sessionID !== 'string' || !sessionID) throw contextLogChanged();
    const snapshot = await api('GET', `${route(sessionID)}?limit=1`);
    if (!current(isCurrent)) return null;
    if (!contextLogObject(snapshot) || snapshot.id !== sessionID || !Array.isArray(snapshot.turns) ||
        (snapshot.active !== null && snapshot.active !== undefined && !contextLogObject(snapshot.active))) throw contextLogChanged();
    const active = contextLogObject(snapshot.active);
    const turn = active ? snapshot.active : snapshot.turns[snapshot.turns.length - 1] || null;
    const base = { id: sessionID, mode: typeof snapshot.mode === 'string' ? snapshot.mode : '', turn,
      active, callID: null, prefix: null, input: null, inputText: null, terminal: null, terminalText: null, unavailable: null };
    if (!turn) return { ...base, unavailable: { code: 'no_turn' } };
    if (!contextLogObject(turn) || typeof turn.id !== 'string' || !Number.isSafeInteger(turn.number) || turn.number <= 0) throw contextLogChanged();
    if (typeof turn.completion_id !== 'string' || !turn.completion_id) return { ...base, unavailable: { code: 'no_completion_archive' } };
    base.callID = turn.completion_id;
    const prefixValue = await api('GET', route(sessionID, base.callID));
    if (!current(isCurrent)) return null;
    base.prefix = validatePrefix(prefixValue, sessionID, base.callID);
    if (!contextLogOwn(base.prefix.fields, 'input')) throw contextLogChanged();
    const inputField = await readField(sessionID, base.callID, base.prefix, 'input', isCurrent);
    if (inputField === null || !current(isCurrent)) return null;
    base.inputText = inputField.text;
    base.input = validateInput(parseObject(base.inputText, 'input'), sessionID, turn);
    if (contextLogOwn(base.prefix.fields, 'terminal')) {
      const terminalField = await readField(sessionID, base.callID, base.prefix, 'terminal', isCurrent);
      if (terminalField === null || !current(isCurrent)) return null;
      base.terminalText = terminalField.text;
      base.terminal = validateTerminal(parseObject(base.terminalText, 'terminal'));
    }
    return current(isCurrent) ? base : null;
  }

  return { load, readField, readPrefix, readWindow };
}
