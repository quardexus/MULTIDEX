// This function is embedded verbatim in the qualified Bonsai worker. Only
// host-approved static system text is named, persisted (on disk) or restored
// across owners. A normally completed request leaves its own dialog in the
// single native slot. The next request reuses that live tail only for the same
// owner, kind, configuration, epoch and loaded engine when it extends the
// previous messages; llama.cpp then keeps the longest common token prefix (its
// context checkpoints cover the hybrid recurrent layers). When another task
// needs the slot, a finished agent dialog is first parked in RAM under the
// same identity and restored when its owner extends it. Every other request,
// and every request after an abort or error, clears the slot before it runs.
// A parked dialog never leaves this worker's memory.
async function waveCutPrefixCompletion(engine, params, wllama, options, EngineRuntimeError, patchIdentity, replacement = null) {
  const requestStarted = performance.now();
  if (waveCutPrefixCompletion.inspecting?.has(engine)) throw new EngineRuntimeError('ENGINE_BUSY', 'Context inspection is already active.');
  // The qualified caller issues this single-use receipt only after replacing
  // an aborted reader, cleanly prefilling this exact request, and draining the
  // queue. Clearing or restoring a static snapshot now would throw that work
  // away and evaluate the entire prompt twice. No receipt survives a call.
  const synchronized = replacement?.ready === true && replacement.loaded === engine.loaded && replacement.wllama === wllama
    && options.max_tokens !== 0 && options.cache_prompt === true;
  const replacementMS = synchronized ? replacement.elapsedMs : 0;
  const replacementTokens = synchronized && Number.isSafeInteger(replacement.preparedTokens) ? Math.max(0, replacement.preparedTokens) : 0;
  if (replacement) { replacement.ready = false; replacement.normalizeProgress = null; }
  const MiB = 1024 * 1024;
  // A Bonsai 2 hybrid snapshot is ~150 MiB of recurrent state plus ~18 KiB per
  // token (163/170 MB at 339/704 tokens, ~181 MB for the agent prefix, ~230 MB
  // for a 4,000-token custom flow system).
  //
  // Static system snapshots are long-lived and belong on disk: the current run
  // does not need one in RAM once its dialog continues. RAM keeps them only
  // when the disk cannot (the fallback below, LRU; the agent snapshot is kept
  // longest).
  const MEMORY_RECORDS = 3, MEMORY_BYTES = 640 * MiB, SNAPSHOT_BYTES = 512 * MiB;
  // RAM instead parks this run's private dialogs. When another task needs the
  // single native slot, a finished agent dialog's full state (attention KV,
  // recurrent state and the checkpoint near its prompt end) waits here until
  // its owner continues, so only the new part is prefilled. About 300 MiB
  // plus 18 KiB per token for Bonsai 2, at most 768 MiB each (the native cap
  // keeps the wasm heap round trip bounded); least recently parked goes first.
  const PARK_BYTES = 1536 * MiB;
  // One hybrid snapshot per task kind and flow; the least recently used goes
  // first, and a snapshot unused for 30 days is pruned when writing.
  const DISK_RECORDS = 16, DISK_BYTES = 2048 * MiB, DISK_AGE_MS = 30 * 86400000;
  const DATA = 'derived-prefixes', META = 'derived-prefix-meta';
  // Metadata operations are small. Blob reads/writes add one second per 16 MiB
  // (a slow-disk floor), so a 181 MB agent snapshot has ~12 s.
  const storageMs = (bytes = 0) => 1500 + Math.ceil(bytes / (16 * MiB) * 1000);
  const policy = params.prefixCache;
  const states = waveCutPrefixCompletion.states ??= new WeakMap();
  let state = states.get(engine);
  // Snapshot keys include the weights, so a replaced or unloaded model's RAM
  // records are unreachable. The patched worker unload() (also the first step
  // of loading another model) releases them; a call that sees another loaded
  // engine releases whatever a failed or skipped unload left behind.
  if (state && state.loaded !== engine.loaded) {
    state.release();
    state.loaded = engine.loaded;
  }
  const nativeRequest = (op, extra = {}, files = []) => wllama.proxy.wllamaAction('prefix_state', {
    _name: 'cmpl_req', is_chat: false, data_json: JSON.stringify({op, ...extra}), files,
  });
  const nativeResult = response => {
    const result = JSON.parse(response.data_json);
    if (!result.ok && result.error?.startsWith('prefix state requires one idle')) throw new EngineRuntimeError('ENGINE_BUSY', 'Another native task owns the model slot.');
    if (!result.ok) throw new Error(result.error || 'Invalid native prefix response');
    return {...result, files: response.files};
  };
  // The native plan renders and tokenizes without touching KV. Check the full
  // input before any clear/park/restore/prefill, also for live continuations and
  // the post-Stop max_tokens=0 barrier. A failed static-prefix boundary remains
  // unknown and keeps the existing uncached fallback; it is not an overflow.
  const planOptions = {messages: options.messages, tools: options.tools, tool_choice: options.tool_choice,
    chat_template_kwargs: options.chat_template_kwargs, response_format: options.response_format};
  let inspectedPlan = null, inspectedError = null;
  const inspectionLoaded = engine.loaded;
  const inspectable = policy && engine.wllamaFlavor === 'jspi' && typeof policy.system === 'string'
    && options.messages?.[0]?.role === 'system' && typeof options.messages[0].content === 'string'
    && options.messages[0].content.startsWith(policy.system) && policy.modelId === inspectionLoaded?.model?.id
    && policy.version === 'system-prefix/1' && /^[a-f0-9]{64}$/.test(policy.owner)
    && ['agent', 'memory_select', 'memory_first_note_select', 'memory_recall', 'memory_record', 'memory_first_note_record'].includes(policy.kind)
    && /^[a-f0-9]{64}$/.test(policy.configuration) && Number.isSafeInteger(policy.epoch) && policy.epoch >= 0 && params.cachePrompt === false
    && policy.owner !== 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';
  if (inspectable) {
    const inspecting = waveCutPrefixCompletion.inspecting ??= new WeakSet();
    inspecting.add(engine);
    try {
    if (state?.busy) throw new EngineRuntimeError('ENGINE_BUSY', 'Prefix generation is already active.');
    if (state?.epoch !== undefined && policy.epoch < state.epoch) throw new EngineRuntimeError('ENGINE_REPLACED', 'Prefix request belongs to an older engine epoch.');
    if (options.abortSignal?.aborted) throw options.abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
    engine.prefixCacheTelemetry = null;
    const optionsJSON = JSON.stringify(planOptions);
    const prior = synchronized ? replacement?.inspection : null;
    if (prior?.loaded === inspectionLoaded && prior.wllama === wllama && prior.system === policy.system && prior.optionsJSON === optionsJSON) {
      inspectedPlan = prior.plan;
      inspectedError = prior.error;
    } else {
      try { inspectedPlan = nativeResult(await nativeRequest('plan', {system: policy.system, options: planOptions})); }
      catch (error) {
        if (error?.code === 'ENGINE_BUSY' || error?.code === 'ENGINE_REPLACED' || error?.name === 'AbortError') throw error;
        inspectedError = error;
      }
    }
    if (engine.loaded !== inspectionLoaded || engine.wllama !== wllama) throw new EngineRuntimeError('ENGINE_REPLACED', 'Engine changed during context inspection.');
    if (options.abortSignal?.aborted) throw options.abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
    const input = inspectedPlan?.promptTokens, window = inspectedPlan?.nativeIdentity?.context;
    // max_tokens is an upper output cap, not an obligatory allocation. Require
    // room for the first output token; proactive compaction handles its reserve.
    if (Number.isSafeInteger(input) && input > 0 && Number.isSafeInteger(window) && window > 0 && input >= window) {
      throw new EngineRuntimeError('CONTEXT_WINDOW_EXCEEDED', `context_window_exceeded: input=${input} window=${window}; the assembled request does not fit the loaded model context. Increase the loaded context or optimize this conversation before retrying`);
    }
    if (replacement && options.max_tokens === 0) {
      replacement.inspection = {loaded: inspectionLoaded, wllama, system: policy.system, optionsJSON, plan: inspectedPlan, error: inspectedError};
    }
    } finally { inspecting.delete(engine); }
  }
  // A parked state is hundreds of MiB: keep a whole transferred buffer as is
  // and copy only a view into a larger one.
  const ownBuffer = bytes => bytes.byteOffset === 0 && bytes.byteLength === bytes.buffer.byteLength && bytes.buffer instanceof ArrayBuffer
    ? bytes.buffer : bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
  // Parks the finished agent dialog in the slot before another task clears
  // it. Parking is optional: any failure leaves the ordinary clear-and-prefill
  // path, and a dialog of another engine is never kept. `keep` names the
  // parked dialog the current request is about to restore: it leaves the park
  // right after, so it neither counts against the budget nor is evicted.
  const parkLive = async (dialog, keep = null) => {
    if (!state?.tail || !dialog || dialog.released === true || dialog.kind !== 'agent' || dialog.epoch !== state.epoch
      || dialog.loaded !== engine.loaded || dialog.wllama !== wllama) return null;
    const begin = performance.now();
    let result;
    try { result = nativeResult(await nativeRequest('park')); }
    catch (error) { if (error?.code === 'ENGINE_BUSY') throw error; return null; }
    if (engine.loaded !== dialog.loaded || engine.wllama !== wllama) return null;
    const [bytes, pointBytes] = result.files ?? [];
    const point = result.checkpoint;
    const tokens = result.tokens;
    if (!Array.isArray(tokens) || !tokens.length || !tokens.every(token => Number.isSafeInteger(token) && token >= 0)
      || !(bytes instanceof Uint8Array) || !bytes.byteLength || bytes.byteLength !== result.bytes
      || (point == null) !== (pointBytes === undefined) || (point != null && !(pointBytes instanceof Uint8Array && pointBytes.byteLength === point.bytes
        && [point.pos_min, point.pos_max, point.n_tokens].every(Number.isSafeInteger) && point.pos_min >= 0 && point.pos_min <= point.pos_max
        && point.pos_max < tokens.length && point.n_tokens > 0 && point.n_tokens <= tokens.length))) return null;
    const size = bytes.byteLength + (pointBytes?.byteLength ?? 0);
    const previous = state.parked.get(dialog.owner);
    if (previous) { state.parked.delete(dialog.owner); state.parkedBytes -= previous.size; }
    const held = keep !== null ? state.parked.get(keep)?.size ?? 0 : 0;
    if (size > PARK_BYTES) return null;
    for (const [owner, entry] of state.parked) {
      if (state.parkedBytes - held + size <= PARK_BYTES) break;
      if (owner === keep) continue;
      state.parked.delete(owner); state.parkedBytes -= entry.size;
    }
    if (state.parkedBytes - held + size > PARK_BYTES) return null;
    state.parked.set(dialog.owner, {dialog, tokens, bytes: ownBuffer(bytes), size,
      checkpoint: point == null ? null : {meta: {pos_min: point.pos_min, pos_max: point.pos_max, n_tokens: point.n_tokens}, bytes: ownBuffer(pointBytes)}});
    state.parkedBytes += size;
    return {tokens: tokens.length, ms: performance.now() - begin};
  };
  if (!policy || options.max_tokens === 0) {
    engine.prefixCacheTelemetry = null;
    if (!state?.tail) return wllama.createChatCompletion(options);
    // The slot may still hold one owner's private dialog. A call outside that
    // owner's policy never runs on top of it: a clean prefill (including the
    // post-Stop barrier) discards it natively, a cached one clears it first.
    // A finished agent dialog is parked first so its owner can continue it.
    const dialog = state.live;
    state.live = null;
    if (dialog && options.max_tokens !== 0) {
      if (state.busy) throw new EngineRuntimeError('ENGINE_BUSY', 'Prefix generation is already active.');
      state.busy = true;
      try { await parkLive(dialog); } finally { state.busy = false; }
    }
    let cleared = false;
    if (options.max_tokens !== 0 && options.cache_prompt !== false) {
      if (state.busy) throw new EngineRuntimeError('ENGINE_BUSY', 'Prefix generation is already active.');
      try {
        nativeResult(await nativeRequest('clear'));
        cleared = true;
      } catch (error) {
        if (error?.code === 'ENGINE_BUSY') throw error;
      }
    }
    if (cleared) {
      state.tail = false;
      return wllama.createChatCompletion(options);
    }
    const result = await wllama.createChatCompletion({...options, cache_prompt: false});
    state.tail = false;
    return result;
  }
  if (engine.wllamaFlavor !== 'jspi') {
    if (state) state.live = null;
    return wllama.createChatCompletion({...options, cache_prompt: false});
  }
  if (!state) {
    state = {busy: false, memory: new Map(), banned: new Set(), bytes: 0, live: null, tail: false, pinned: null, loaded: engine.loaded,
      parked: new Map(), parkedBytes: 0,
      release() {
        this.memory.clear();
        this.bytes = 0;
        this.pinned = null;
        this.parked.clear();
        this.parkedBytes = 0;
        this.loaded = null;
        // The next request still reports why the dialog was not continued,
        // without pinning the old engine objects.
        if (this.live) this.live = {released: true};
      }};
    states.set(engine, state);
  }
  if (state.busy) throw new EngineRuntimeError('ENGINE_BUSY', 'Prefix generation is already active.');
  if (state.epoch !== undefined && policy.epoch < state.epoch) throw new EngineRuntimeError('ENGINE_REPLACED', 'Prefix request belongs to an older engine epoch.');
  if (state.epoch !== undefined && policy.epoch !== state.epoch) {
    // No private dialog crosses an engine epoch, even when a reconnect keeps
    // the same loaded object. Do not let unreachable owners retain the RAM
    // budget until each of them happens to run again. Static records still
    // qualify by their exact weights/runtime identity below.
    state.parked.clear();
    state.parkedBytes = 0;
  }
  state.epoch = policy.epoch;
  state.owner = policy.owner;
  state.busy = true;
  // A remembered dialog is consumed here and re-armed only by a normally
  // completed request, so an abort or error never leaves it reusable.
  const live = state.live;
  state.live = null;
  const loaded = engine.loaded;
  const started = requestStarted;
  const telemetry = {version: 'system-prefix/1', kind: policy.kind, status: 'miss', prefixTokens: 0, promptTokens: 0,
    restoredTokens: 0, reusedTokens: 0, evaluatedPrefixTokens: 0, evaluatedPromptTokens: 0, restoreMs: 0, buildMs: 0,
    snapshotBytes: 0, fallback: false};
  // The host skips the static path after a Stop or for a crash retry: no
  // lookup happens, so this is not a snapshot miss.
  if (policy.bypass === true) { telemetry.bypass = true; telemetry.status = 'bypass'; }
  if (policy.uncachedRetry === true) { telemetry.status = 'fallback'; telemetry.fallback = true; telemetry.fallbackReason = 'uncached_retry'; }
  let key = null;
  let prepared = synchronized;
  let bypass = policy.bypass === true || synchronized;
  if (synchronized) {
    telemetry.bypass = true;
    if (!telemetry.fallback) telemetry.status = 'bypass';
    telemetry.replacementPrefill = true;
    telemetry.replacementPrefillMs = replacementMS;
  }
  let db = null;
  let completed = false;
  let engineKey = null;
  let context = null;
  let history = null;
  let slotClean = false;
  let stage = 'plan';
  const check = () => {
    if (options.abortSignal?.aborted) throw options.abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
    if (engine.loaded !== loaded || engine.wllama !== wllama || state.epoch !== policy.epoch || state.owner !== policy.owner) throw new EngineRuntimeError('ENGINE_REPLACED', 'Engine changed during prefix preparation.');
  };
  const digest = async value => {
    const bytes = typeof value === 'string' ? new TextEncoder().encode(value) : value;
    return Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', bytes)), byte => byte.toString(16).padStart(2, '0')).join('');
  };
  const canonical = value => {
    if (Array.isArray(value)) return '[' + value.map(canonical).join(',') + ']';
    if (value && typeof value === 'object') return '{' + Object.keys(value).sort().filter(k => value[k] !== undefined)
      .map(k => JSON.stringify(k) + ':' + canonical(value[k])).join(',') + '}';
    return JSON.stringify(value);
  };
  const native = async (op, extra = {}, files = []) => {
    check();
    const response = await nativeRequest(op, extra, files);
    check();
    return nativeResult(response);
  };
  const clearSlot = async () => {
    try { await native('clear'); }
    catch (error) {
      if (error?.code === 'ENGINE_BUSY') throw error;
      check();
      // A broken WASM instance needs the host's existing epoch replacement;
      // the next request carries bypass=true, so recovery cannot recurse.
      throw new EngineRuntimeError('PREFIX_CACHE_RESTART_REQUIRED', 'Native prefix recovery requires a fresh worker.');
    }
    slotClean = true;
    state.tail = false;
  };
  const progress = (processed = 0, total = telemetry.promptTokens, cached = 0) => options.onData?.({
    choices: [], prompt_progress: {processed, total, cache: cached, time_ms: performance.now() - started},
  });
  const openDB = async () => {
    if (typeof indexedDB === 'undefined') return null;
    return new Promise(resolve => {
      let request;
      try { request = indexedDB.open('multidex-kv-prefix-v1', 2); } catch { resolve(null); return; }
      let finished = false;
      const finish = value => { if (finished) { value?.close(); return; } finished = true; clearTimeout(timer); resolve(value); };
      const timer = setTimeout(() => finish(null), storageMs());
      // Version 1 stored blobs without size metadata, and every runtime
      // revision derives new keys, so its records are unreachable: drop them.
      request.onupgradeneeded = () => {
        const upgrade = request.result;
        for (const name of [DATA, META]) if (upgrade.objectStoreNames.contains(name)) upgrade.deleteObjectStore(name);
        upgrade.createObjectStore(DATA, {keyPath: 'key'});
        upgrade.createObjectStore(META, {keyPath: 'key'});
      };
      request.onsuccess = () => {
        const value = request.result;
        value.onversionchange = () => value.close();
        finish(value);
      };
      request.onerror = request.onblocked = () => finish(null);
    });
  };
  const transaction = (stores, mode, action, timeout = storageMs()) => new Promise((resolve, reject) => {
    if (!db) { resolve(undefined); return; }
    const tx = db.transaction(stores, mode);
    let result;
    const timer = setTimeout(() => {
      try { tx.abort(); } catch {}
      reject(new Error('Prefix storage transaction timed out'));
    }, timeout);
    tx.oncomplete = () => { clearTimeout(timer); resolve(result); };
    tx.onerror = tx.onabort = () => { clearTimeout(timer); reject(tx.error || new Error('Prefix storage transaction failed')); };
    try { action(tx, value => { result = value; }); }
    catch (error) {
      clearTimeout(timer);
      try { tx.abort(); } catch {}
      reject(error);
    }
  });
  const forgetMemory = cacheKey => {
    const old = state.memory.get(cacheKey);
    if (old) state.bytes -= old.bytes.byteLength;
    state.memory.delete(cacheKey);
  };
  const remember = record => {
    forgetMemory(record.key);
    if (record.bytes.byteLength > MEMORY_BYTES) return;
    if (policy.kind === 'agent') state.pinned = record.key;
    // Least recently used first; the pinned agent snapshot goes only when
    // nothing else is left to evict.
    while (state.memory.size && (state.memory.size >= MEMORY_RECORDS || state.bytes + record.bytes.byteLength > MEMORY_BYTES)) {
      const keys = [...state.memory.keys()];
      forgetMemory(keys.find(cacheKey => cacheKey !== state.pinned) ?? keys[0]);
    }
    if (!state.memory.size) state.bytes = 0;
    state.memory.set(record.key, record);
    state.bytes += record.bytes.byteLength;
  };
  const quarantine = async () => {
    if (!key) return;
    state.banned.add(key);
    forgetMemory(key);
    // Replacing the record and its metadata with a tombstone is one atomic
    // durable operation. A failed cleanup cannot make this live worker retry
    // poisoned bytes.
    const created = Date.now();
    await transaction([DATA, META], 'readwrite', tx => {
      tx.objectStore(DATA).put({key, invalid: true, created});
      tx.objectStore(META).put({key, size: 0, invalid: true, created});
    }).catch(() => {});
  };
  try {
    check();
    if (policy.version !== 'system-prefix/1' || !['agent', 'memory_select', 'memory_first_note_select', 'memory_recall', 'memory_record', 'memory_first_note_record'].includes(policy.kind)
      || !/^[a-f0-9]{64}$/.test(policy.configuration) || !/^[a-f0-9]{64}$/.test(policy.owner)
      || policy.owner === 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'
      || !Number.isSafeInteger(policy.epoch) || policy.epoch < 0 || typeof policy.system !== 'string'
      || options.messages?.[0]?.role !== 'system' || !options.messages[0].content.startsWith(policy.system)
      || policy.modelId !== loaded?.model?.id || params.cachePrompt !== false) {
      throw new EngineRuntimeError('INVALID_PREFIX_POLICY', 'Invalid host static-prefix policy.');
    }
    // Live reuse identities are digests held in worker memory only. A hybrid
    // model rewinds only to llama.cpp context checkpoints (the end of the
    // previous prompt), so the dialog must extend the previous request: same
    // tools and every earlier message unchanged. A changed system status or a
    // rewritten history would re-evaluate everything; the static snapshot
    // path is better there.
    engineKey = await digest(canonical({model: loaded.model.id, weights: loaded.model.files.map(file => ({path: file.path, bytes: file.bytes, sha256: file.sha256})),
      template: wllama.getChatTemplate(), flavor: engine.wllamaFlavor, backend: loaded.backend, executionMode: loaded.executionMode,
      context: loaded.contextSize, batch: loaded.batchSize, microBatch: loaded.microBatchSize}));
    context = await digest(canonical({tools: options.tools, toolChoice: options.tool_choice}));
    history = await Promise.all(options.messages.map(message => digest(canonical(message))));
    check();
    // Why a remembered dialog (live in the slot or parked) cannot be continued
    // by this request, or null when this request extends it.
    const resetReason = dialog => bypass || policy.uncachedRetry === true ? 'bypass'
      : dialog.released === true ? 'model'
        : dialog.owner !== policy.owner ? 'owner'
          : dialog.kind !== policy.kind ? 'kind'
            : dialog.configuration !== policy.configuration ? 'configuration'
              : dialog.epoch !== policy.epoch ? 'epoch'
                : dialog.loaded !== loaded || dialog.wllama !== wllama || dialog.engine !== engineKey ? 'model'
                  : dialog.context !== context || dialog.history[0] !== history[0] ? 'context'
                    : dialog.history.length > history.length || dialog.history.some((value, index) => value !== history[index]) ? 'history' : null;
    if (live) {
      const reset = resetReason(live);
      if (reset) telemetry.liveReset = reset;
      else {
        telemetry.status = 'live';
        telemetry.prefixTokens = live.prefixTokens;
        prepared = true;
      }
    }
    if (synchronized && policy.kind === 'agent') {
      // The replacement reader has already evaluated this owner's current
      // prompt. Its older parked copy is superseded, not a second live cache.
      const waiting = state.parked.get(policy.owner);
      if (waiting) { state.parked.delete(policy.owner); state.parkedBytes -= waiting.size; }
    }
    if (telemetry.status !== 'live' && !synchronized) {
      // Another dialog or a side task needs the slot: the finished agent
      // dialog in it is parked for its owner. A changed dialog of the same
      // owner (history, configuration, tools) is not continuable and is not
      // parked; neither is a stale parked copy of it.
      if (state.tail && live && (live.owner !== policy.owner || policy.kind !== 'agent')) {
        const parked = await parkLive(live, policy.kind === 'agent' ? policy.owner : null);
        check();
        if (parked) { telemetry.parkedTokens = parked.tokens; telemetry.parkMs = parked.ms; }
      }
      const waiting = policy.kind === 'agent' ? state.parked.get(policy.owner) : null;
      if (waiting) { state.parked.delete(policy.owner); state.parkedBytes -= waiting.size; }
      if (waiting && !resetReason(waiting.dialog)) {
        // This owner's own dialog was parked while another task used the
        // slot: restore it and prefill only what follows it.
        const unparkStart = performance.now();
        try {
          const files = [new Uint8Array(waiting.bytes)];
          if (waiting.checkpoint) files.push(new Uint8Array(waiting.checkpoint.bytes));
          slotClean = false;
          state.tail = true;
          await native('restore', {tokens: waiting.tokens, ...(waiting.checkpoint ? {checkpoint: waiting.checkpoint.meta} : {})}, files);
          telemetry.status = 'parked';
          telemetry.prefixTokens = waiting.dialog.prefixTokens;
          telemetry.unparkedTokens = waiting.tokens.length;
          telemetry.unparkMs = performance.now() - unparkStart;
          prepared = true;
        } catch (error) {
          if (error?.code === 'ENGINE_BUSY' || error?.code === 'ENGINE_REPLACED' || error?.name === 'AbortError') throw error;
          // A rejected parked state is simply dropped: the static path below
          // rebuilds the dialog from its system prefix.
          check();
        }
      }
    }
    if (telemetry.status !== 'live' && telemetry.status !== 'parked' && !synchronized) {
      // Another dialog (or an interrupted one) must never be continued.
      if (state.tail) await clearSlot();
      if (!bypass) {
        try {
          if (inspectedError) throw inspectedError;
          const plan = inspectedPlan ?? await native('plan', {system: policy.system, options: planOptions});
          telemetry.prefixTokens = plan.tokens.length;
          telemetry.promptTokens = plan.promptTokens;
          // The tokenizer is contained in the hash-verified GGUF files. The real
          // rendered prefix and tokens also fence effective template/tokenizer.
          const identity = {version: policy.version, patchIdentity, native: plan.nativeIdentity,
            variant: policy.variant, modelId: policy.modelId, weights: loaded.model.files.map(file => ({path: file.path, bytes: file.bytes, sha256: file.sha256})),
            template: wllama.getChatTemplate(), flavor: engine.wllamaFlavor, backend: loaded.backend, executionMode: loaded.executionMode,
            context: loaded.contextSize, batch: loaded.batchSize, microBatch: loaded.microBatchSize,
            profile: policy.profile, configuration: policy.configuration, kind: policy.kind,
            schema: options.response_format, tools: options.tools, toolChoice: options.tool_choice,
            templateKwargs: options.chat_template_kwargs, renderedPrefix: plan.renderedPrefix, tokens: plan.tokens};
          key = await digest(canonical(identity));
          check();
          db = await openDB();
          check();
          // RAM holds a static snapshot only when the disk could not.
          let record = state.memory.get(key), meta;
          const source = record ? 'memory' : 'disk';
          if (!record && !state.banned.has(key) && db) {
            // Metadata names the blob size first: lookups and eviction never
            // read snapshot bytes, and a large read gets a size-scaled timeout.
            meta = await transaction(META, 'readonly', (tx, done) => {
              const request = tx.objectStore(META).get(key); request.onsuccess = () => done(request.result);
            }).catch(() => undefined);
            check();
            if (meta && meta.invalid !== true && Number.isSafeInteger(meta.size) && meta.size > 0 && meta.size <= SNAPSHOT_BYTES) {
              record = await transaction(DATA, 'readonly', (tx, done) => {
                const request = tx.objectStore(DATA).get(key); request.onsuccess = () => done(request.result);
              }, storageMs(meta.size)).catch(() => undefined);
            }
          }
          check();
          // A tombstone is a cache miss on a later request. Rebuild lazily from
          // fresh native state; never deserialize the invalid bytes again.
          if (state.banned.has(key) || record?.invalid) record = undefined;
          if (record) {
            stage = 'restore';
            if (record.key !== key || record.version !== policy.version || !(record.bytes instanceof ArrayBuffer)
              || record.bytes.byteLength < 1 || record.bytes.byteLength > SNAPSHOT_BYTES
              || record.tokenCount !== plan.tokens.length || record.checksum !== await digest(record.bytes)) {
              throw new Error('Invalid derived prefix snapshot envelope');
            }
            const restoreStart = performance.now();
            slotClean = false;
            await native('restore', {tokens: plan.tokens}, [new Uint8Array(record.bytes)]);
            telemetry.restoreMs = performance.now() - restoreStart;
            telemetry.restoredTokens = plan.tokens.length;
            telemetry.snapshotBytes = record.bytes.byteLength;
            telemetry.status = source;
            if (source === 'memory') remember(record);
            // Disk eviction and pruning follow the last use, not the creation.
            else await transaction(META, 'readwrite', tx => { tx.objectStore(META).put({...meta, used: Date.now()}); }).catch(() => {});
            prepared = true;
          } else {
            stage = 'build';
            if (!slotClean) await native('clear');
            slotClean = false;
            const buildStart = performance.now();
            let count = 0;
            while (count < plan.tokens.length) {
              const next = await native('decode', {tokens: plan.tokens});
              if (!Number.isSafeInteger(next.processed) || next.processed <= count || next.processed > plan.tokens.length) throw new Error('Invalid prefix decode progress');
              count = next.processed;
              progress(count, plan.promptTokens, 0);
            }
            telemetry.buildMs = performance.now() - buildStart;
            telemetry.evaluatedPrefixTokens = count;
            prepared = true;
            // Snapshot persistence is optional: quota/unavailable storage must
            // never discard a successfully evaluated live static prefix.
            try {
              const saved = await native('save', {tokens: plan.tokens});
              const bytes = saved.files?.[0];
              if (!(bytes instanceof Uint8Array) || bytes.byteLength > SNAPSHOT_BYTES || bytes.byteLength < 1) throw new Error('Invalid captured prefix bytes');
              const buffer = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
              record = {key, version: policy.version, bytes: buffer, checksum: await digest(buffer), tokenCount: plan.tokens.length, created: Date.now()};
              check();
              telemetry.snapshotBytes = buffer.byteLength;
              state.banned.delete(key);
              if (!db) telemetry.persistenceUnavailable = true;
              else await transaction([DATA, META], 'readwrite', tx => {
                const data = tx.objectStore(DATA);
                const metadata = tx.objectStore(META);
                const request = metadata.getAll();
                request.onsuccess = () => {
                  const now = Date.now();
                  const size = item => Number.isSafeInteger(item.size) && item.size > 0 ? item.size : 0;
                  const used = item => Number.isSafeInteger(item.used) ? item.used : item.created;
                  const entries = request.result.filter(item => item.key !== key).sort((a, b) => used(a) - used(b));
                  let total = buffer.byteLength + entries.reduce((sum, item) => sum + size(item), 0);
                  while (entries.length >= DISK_RECORDS || total > DISK_BYTES || (entries.length && used(entries[0]) < now - DISK_AGE_MS)) {
                    const old = entries.shift(); if (!old) break;
                    total -= size(old); data.delete(old.key); metadata.delete(old.key);
                  }
                  data.put(record);
                  metadata.put({key, size: buffer.byteLength, created: record.created, used: record.created});
                };
              }, storageMs(buffer.byteLength)).catch(() => { telemetry.persistenceUnavailable = true; });
              if (telemetry.persistenceUnavailable) remember(record);
            } catch (error) {
              check();
              telemetry.persistenceUnavailable = true;
            }
          }
        } catch (error) {
          if (error?.code === 'ENGINE_BUSY') throw error;
          check();
          telemetry.fallback = true;
          telemetry.status = 'fallback';
          telemetry.fallbackReason ??= `${stage}_failed`;
          bypass = true;
          prepared = false;
          progress(0, telemetry.promptTokens, 0);
          await quarantine();
        }
      }
      if (bypass && !slotClean) await clearSlot();
    }
    check();
    if (telemetry.status !== 'live' && telemetry.status !== 'parked' && !synchronized) progress(prepared ? telemetry.prefixTokens : 0, telemetry.promptTokens, prepared ? telemetry.restoredTokens : 0);
    engine.prefixCacheUncachedAttempt = telemetry.fallback;
    const observe = chunk => {
      const timings = chunk?.timings;
      if (Number.isSafeInteger(timings?.cache_n) && timings.cache_n >= 0) telemetry.reusedTokens = timings.cache_n;
      if (Number.isSafeInteger(timings?.prompt_n) && timings.prompt_n >= 0) telemetry.evaluatedPromptTokens = timings.prompt_n;
    };
    const request = {...options, cache_prompt: prepared};
    const normalizeProgress = chunk => {
      // Native cache includes the prefix we just evaluated in THIS call. It
      // still occupies KV, but must not be subtracted from this call's work
      // when the UI switches from static preparation to the full prompt.
      // Keep native cache/usage/timings intact; restored and live prefixes
      // have no newly prepared work. A real fallback remains a fresh scale.
      const progress = chunk?.prompt_progress;
      const newlyPrepared = synchronized ? replacementTokens : telemetry.fallback ? 0 : telemetry.evaluatedPrefixTokens;
      if (prepared && newlyPrepared > 0 && progress) {
        const cached = Number.isSafeInteger(progress.cache) ? Math.max(0, progress.cache) : 0;
        chunk = {...chunk, prompt_progress: {...progress,
          prepared: Math.min(cached, newlyPrepared),
          time_ms: performance.now() - started + replacementMS}};
      }
      return chunk;
    };
    // A native progress result can arrive in generateOnce's final queue drain,
    // after this callback has returned. The receipt belongs to that invocation
    // only; apply the same accounting there without leaking it to another call.
    if (replacement) replacement.normalizeProgress = normalizeProgress;
    if (typeof options.onData === 'function') request.onData = chunk => { observe(chunk); return options.onData(normalizeProgress(chunk)); };
    // From here the slot holds this owner's private dialog.
    state.tail = true;
    try {
      const result = await wllama.createChatCompletion(request);
      observe(result);
      completed = true;
      return result;
    } catch (error) {
      check();
      if (telemetry.fallback) throw new EngineRuntimeError('PREFIX_CACHE_UNCACHED_FAILED', error?.message || String(error));
      throw error;
    }
  } finally {
    telemetry.totalMs = performance.now() - started + replacementMS;
    // A live continuation, a bypass, an uncached retry or a failed plan has no
    // planned prompt size: the native reused + evaluated counts are the prompt.
    if (telemetry.status === 'live' || telemetry.status === 'parked' || !telemetry.promptTokens) telemetry.promptTokens = telemetry.reusedTokens + telemetry.evaluatedPromptTokens;
    engine.prefixCacheTelemetry = telemetry;
    const aborted = options.abortSignal?.aborted === true;
    const current = engine.wllama === wllama && engine.loaded === loaded && state.epoch === policy.epoch;
    if (completed && !aborted && current) {
      state.live = {owner: policy.owner, epoch: policy.epoch, kind: policy.kind, configuration: policy.configuration,
        loaded, wllama, engine: engineKey, context, history, prefixTokens: telemetry.prefixTokens};
      state.tail = true;
    } else if (!aborted && current) {
      // A failed request leaves nothing reusable. A cancelled reader is drained
      // by the existing replacement barrier before another prefix operation.
      try { await native('clear'); state.tail = false; } catch { state.tail = true; }
    } else {
      state.tail = true;
    }
    db?.close();
    state.busy = false;
    state.owner = null;
  }
}

module.exports = {waveCutPrefixCompletion};
