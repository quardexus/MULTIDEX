const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const {waveCutPrefixCompletion} = require('./bonsai-prefix-cache-runtime');
const {waveCutFindCachedModelShard} = require('./bonsai-model-cache');
const {assertNativeCapability} = require('./bonsai-context-window-patch');

const PATCH_VERSION = 'wavecut-static-prefix-v1';
const SUPPORTED_WORKER_SHA256 = '86ed5049e3e3dbb28f81344e9ee0fbd0f832add8af07ca7cd27f0a320d0b75b1';
const BASE_WASM_SHA256 = '4a7200a41e2804ca452d753a8c05a9b85c868f4576bd651f6753c0385c4e7092';
const BASE_EMSCRIPTEN_SHA256 = '6ed18ddbe9ad3c47b4d2d999a98837696a5ebe6c006f1d0904a5e58b7a6e7a0e';
const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
// The worker's whole SHA-256 is verified before its Emscripten literal is
// evaluated, so this budget only bounds an impossible hang. It is wall-clock
// time: on a loaded Windows runner the former one second expired and the
// release build failed ("Script execution timed out after 1000ms").
const LITERAL_EVALUATION_TIMEOUT_MS = 60_000;
const normalize = value => value.replace(/\r\n/g, '\n');

function once(source, before, after) {
  const offset = source.indexOf(before);
  if (offset < 0 || source.indexOf(before, offset + before.length) !== -1) throw new Error(`${PATCH_VERSION}: unique patch boundary missing: ${before.slice(0, 80)}`);
  return source.slice(0, offset) + after + source.slice(offset + before.length);
}

function emscriptenLiteral(source) {
  const start = source.indexOf("'var Module=typeof Module");
  if (start < 0) throw new Error(`${PATCH_VERSION}: Emscripten literal missing`);
  let end = start + 1;
  while (end < source.length) {
    if (source[end] === '\\') { end += 2; continue; }
    if (source[end] === "'") break;
    end++;
  }
  const literal = source.slice(start, end + 1);
  // Only an already SHA-qualified string literal is evaluated, never code.
  const value = vm.runInNewContext(literal, Object.create(null), {timeout: LITERAL_EVALUATION_TIMEOUT_MS});
  if (typeof value !== 'string' || sha256(value) !== BASE_EMSCRIPTEN_SHA256) throw new Error(`${PATCH_VERSION}: embedded Emscripten hash mismatch`);
  return literal;
}

function patchWorkerSource(source, emscripten, nativeIdentity, wasmSha256, wasmBytes) {
  source = normalize(source);
  if (sha256(source) !== SUPPORTED_WORKER_SHA256) throw new Error(`${PATCH_VERSION}: unsupported worker SHA-256 ${sha256(source)}`);
  source = once(source, emscriptenLiteral(source), JSON.stringify(emscripten));
  source = once(source, 'features:{cacheOnlyLoad:!0,structuredOutput:`json-schema/1`}',
    'features:{cacheOnlyLoad:!0,structuredOutput:`json-schema/1`,prefixCache:n===`jspi`?`system-prefix/1`:null}');
  const before = 's.createChatCompletion({response_format:waveCutStructuredFormatV1(r,e),messages:';
  // generateOnce's nested D(e,...) uses e for max_tokens, shadowing the
  // runtime error class. Capture the constructor outside that callback.
  source = once(source, 'async generateOnce(t,r,i,a){let o=',
    'async generateOnce(t,r,i,a){const waveCutRuntimeError=e;let o=');
  // This receipt belongs to this generateOnce invocation only. Reuse is
  // granted AFTER the clean replacement prefill and strict queue drain, never
  // by an RPC parameter, a stale engine flag or the max_tokens=0 call alone.
  source = once(source, ',D=(e,t,n,a=r.cachePrompt??!0)=>',
    ',waveCutReplacement={ready:!1,loaded:o,wllama:s,started:performance.now(),elapsedMs:0,preparedTokens:0},D=(e,t,n,a=r.cachePrompt??!0)=>');
  source = once(source, 'Number.isFinite(l)&&l>=0&&(p=l),G(a,t,{phase:`prefill`,promptProcessed:i,promptTotal:o,promptCached:s,',
    'Number.isFinite(l)&&l>=0&&(p=l),waveCutReplacement.preparedTokens=i,G(a,t,{phase:`prefill`,promptProcessed:i,promptTotal:o,promptCached:s,');
  source = once(source, 'await nr(s,{strict:!0}),this.replaceAbortedCompletion=!1',
    'await nr(s,{strict:!0}),waveCutReplacement.elapsedMs=performance.now()-waveCutReplacement.started,waveCutReplacement.ready=!0,this.replaceAbortedCompletion=!1');
  source = once(source, before, `waveCutPrefixCompletion(this,r,s,{response_format:waveCutStructuredFormatV1(r,waveCutRuntimeError),messages:`);
  source = once(source, 'onData:t});try{if(T)', `onData:t},waveCutRuntimeError,${JSON.stringify(nativeIdentity)},waveCutReplacement);try{if(T)`);
  // Native cache counters remain authoritative. Prefix work performed earlier
  // in this same call is a separate display credit, not a cache-counter edit.
  source = once(source, 'i=Math.max(0,n.time_ms),o=Math.max(0,e-r);h=e,g=Math.max(e,n.total),_=r;',
    'i=Math.max(0,n.time_ms),waveCutPrepared=Number.isSafeInteger(n.prepared)?Math.max(0,Math.min(r,n.prepared)):0,o=Math.max(0,e-r+waveCutPrepared);h=e,g=Math.max(e,n.total),_=r;');
  source = once(source, 'phase:`prefill`,promptProcessed:e,promptTotal:g,promptCached:r,completionTokens:0',
    'phase:`prefill`,promptProcessed:e,promptTotal:g,promptCached:r,promptPrepared:waveCutPrepared,completionTokens:0');
  // A native result may remain queued after has_more=false. The final drain
  // bypasses createChatCompletion's callback, so it needs the same call-local
  // credit without borrowing telemetry from another invocation.
  source = once(source, 'for(let e of await nr(s))E(e);',
    'for(let e of await nr(s))E(waveCutReplacement.normalizeProgress?.(e)??e);');
  source = once(source, 'async generate(t,n,r,i){let a=this.loaded;try{return await this.generateOnce(t,n,r,i)}catch(t){throw ',
    'async generate(t,n,r,i){this.prefixCacheUncachedAttempt=!1;let a=this.loaded;try{return await this.generateOnce(t,n,r,i)}catch(t){if(this.prefixCacheUncachedAttempt&&!U(t,r))throw new e(`PREFIX_CACHE_UNCACHED_FAILED`,t instanceof Error?t.message:String(t));throw ');
  source = once(source, 'return{text:c,reasoningText:l,tokenIds:O,tokenTrace:C,finishReason:u,toolCalls:te,usage:d,timings:f}',
    'return{text:c,reasoningText:l,tokenIds:O,tokenTrace:C,finishReason:u,toolCalls:te,usage:d,timings:f,prefixCache:this.prefixCacheTelemetry??null}');
  // Unload (also the first step of loading another model) frees the RAM
  // prefix snapshots once the model is gone: their keys include the weights.
  source = once(source, 'async unload(){return await this.wllama?.exit(),this.loaded=null,',
    'async unload(){return await this.wllama?.exit(),this.loaded=null,waveCutPrefixCompletion.states?.get(this)?.release(),');
  // Model weights survive inspection, unload and runtime upgrades. Legacy or
  // damaged metadata can be repaired only after hashing the existing blob;
  // a metadata-only probe still requires the complete existing attestation.
  source = once(source, 'async inspectCachedShards(t,n,r,i,a,o,s=!0){',
    'async inspectCachedShards(t,n,r,i,a,o,s=!0){const waveCutModelCache=n.cacheManager;let waveCutModelEntries;');
  source = once(source, 'let p=await n.cacheManager.getNameFromURL(o),[m,h]=await Promise.all([n.cacheManager.open(o),n.cacheManager.getMetadata(p)]);',
    'let {name:p,blob:m,metadata:h}=await waveCutFindCachedModelShard(waveCutModelCache,o,f,()=>waveCutModelEntries??=waveCutModelCache.list());');
  source = once(source, 'if(m?.size===f.bytes&&h?.originalSize===f.bytes&&h.sha256===f.sha256)',
    'if(m?.size===f.bytes&&(s||h?.originalSize===f.bytes&&h.sha256===f.sha256))');
  source = once(source, 'd(t,`verify`)})).matches){c.push(m),u+=f.bytes,',
    'd(t,`verify`)})).matches){if(h?.originalSize!==f.bytes||h?.sha256!==f.sha256)try{await waveCutModelCache.writeMetadata(p,{etag:`manifest-v2`,originalURL:h?.originalURL||o,originalSize:f.bytes,sha256:f.sha256})}catch{}c.push(m),u+=f.bytes,');
  source = once(source, 'm&&s&&await n.cacheManager.delete(o,{sha256:f.sha256}),c.push(null);', 'c.push(null);');
  // Runtime load attestation must report the actual patched WASM bytes.
  source = once(source, 'path:`public/wasm/wllama.wasm`,bytes:8040672,', `path:\`public/wasm/wllama.wasm\`,bytes:${wasmBytes},`);
  source = source.replaceAll(BASE_WASM_SHA256, wasmSha256);
  if (source.includes(BASE_WASM_SHA256)) throw new Error(`${PATCH_VERSION}: stale WASM identity`);
  return normalize(waveCutPrefixCompletion.toString()) + '\n' + normalize(waveCutFindCachedModelShard.toString()) + '\n' + source;
}

function defaultNativePayloadRoot() {
  const local = path.resolve(__dirname, '../.release-deps/bonsai-prefix-native');
  const parent = path.resolve(__dirname, '../../.release-deps/bonsai-prefix-native');
  return fs.existsSync(local) || !fs.existsSync(parent) ? local : parent;
}

function readNativePayload(root = defaultNativePayloadRoot()) {
  const contractPath = path.join(__dirname, 'bonsai-prefix-native', 'contract.json');
  const contractBytes = fs.readFileSync(contractPath);
  const contract = JSON.parse(contractBytes);
  assertNativeCapability(contract);
  const assets = {};
  for (const name of ['wllama.js', 'wllama.wasm']) {
    const file = path.join(root, name);
    if (!fs.existsSync(file)) throw new Error(`Missing qualified prefix runtime ${file}; run scripts/build-bonsai-prefix-native.ps1 before embedding.`);
    const bytes = fs.readFileSync(file);
    const expected = contract.assets[name];
    if (bytes.length !== expected.bytes || sha256(bytes) !== expected.sha256) throw new Error(`Prefix native artifact SHA-256 mismatch: ${name}`);
    assets[name] = bytes;
  }
  for (const name of ['base.patch', 'prefix.patch', 'bonsai2.patch', 'fp32-kv.patch', 'ptq1.patch', 'gpu-wait.patch']) {
    if (sha256(fs.readFileSync(path.join(__dirname, 'bonsai-prefix-native', name))) !== contract.patches[name]) throw new Error(`Prefix native source patch SHA-256 mismatch: ${name}`);
  }
  const identity = sha256(Buffer.concat([contractBytes, Buffer.from(normalize(waveCutPrefixCompletion.toString())),
    Buffer.from(normalize(waveCutFindCachedModelShard.toString())),
    Buffer.from(normalize(fs.readFileSync(__filename, 'utf8')))]));
  return {assets, contract, identity};
}

function applyBonsaiPrefixCachePatch(dist, payload = readNativePayload()) {
  const html = fs.readFileSync(path.join(dist, 'index.html'), 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`${PATCH_VERSION}: missing main asset`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`${PATCH_VERSION}: missing worker asset`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  if (sha256(fs.readFileSync(path.join(dist, 'wasm', 'wllama.wasm'))) !== BASE_WASM_SHA256) throw new Error(`${PATCH_VERSION}: unsupported base WASM`);
  const nextWorker = patchWorkerSource(worker, payload.assets['wllama.js'].toString('utf8'), payload.identity, payload.contract.assets['wllama.wasm'].sha256, payload.contract.assets['wllama.wasm'].bytes);
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0, 12)}.js`;
  const nextMain = once(main, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`);
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0, 12)}.js`;
  fs.writeFileSync(path.join(dist, 'assets', nextWorkerRef), nextWorker);
  fs.writeFileSync(path.join(dist, 'assets', nextMainRef), nextMain);
  fs.writeFileSync(path.join(dist, 'wasm', 'wllama.wasm'), payload.assets['wllama.wasm']);
  fs.writeFileSync(path.join(dist, 'index.html'), once(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`));
  fs.rmSync(path.join(dist, 'assets', workerRef));
  fs.rmSync(path.join(dist, 'assets', mainRef));
  return {version: PATCH_VERSION, nativeIdentity: payload.identity, mainSha256: sha256(nextMain), workerSha256: sha256(nextWorker), wasmSha256: payload.contract.assets['wllama.wasm'].sha256};
}

module.exports = {PATCH_VERSION, SUPPORTED_WORKER_SHA256, LITERAL_EVALUATION_TIMEOUT_MS, patchWorkerSource, readNativePayload, applyBonsaiPrefixCachePatch};
