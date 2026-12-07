const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const PATCH_VERSION = 'wavecut-cache-only-load-v1';
const PATCH_MARKER = 'waveCutRequireCachedBlobsV1';
const SUPPORTED_WORKER_HASHES = Object.freeze([
  // Qualified BASE worker after the existing load-errors-v2/repair patch,
  // with CRLF normalized: Function#toString preserves checkout line endings.
  '8ba9c1a7d474dad85efbd6757aeb02c53ca34a9226ced872f8d74665dc95d968',
  // Qualified source-integrated load-errors/repair distribution.
  '8f44ec43bcccad2be8dda76f47fd7ea24d28ca14057577e4b0980d8dab933348',
]);

const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
const normalizedSource = value => value.replace(/\r\n/g, '\n');

// Kept dependency-free so the browser worker and behavioral tests execute the
// exact same guard. inspectCachedShards has just verified each shard's SHA-256;
// Blob handles and verification progress come from that same observation.
// Missing or corrupt cache is never repaired/downloaded by a cache-only load.
function waveCutRequireCachedBlobsV1(cached, model, signal, EngineRuntimeError) {
  if (signal?.aborted) {
    const error = new Error('The model load was cancelled.');
    error.name = 'AbortError';
    throw error;
  }
  const files = model?.files;
  const blobs = cached?.blobs;
  const shards = cached?.shards;
  const complete = Array.isArray(files) && files.length > 0
    && Array.isArray(blobs) && blobs.length === files.length
    && Array.isArray(shards) && shards.length === files.length
    && files.every((file, index) => blobs[index]?.size === file.bytes
      && shards[index]?.verifiedBytes === file.bytes);
  if (!complete) {
    throw new EngineRuntimeError(
      'MODEL_NOT_CACHED',
      'The requested built-in model is not fully cached. Download it explicitly before loading.',
      { kind: 'cache-miss', modelId: model?.id ?? null },
    );
  }
  return blobs.slice();
}

function replaceOnce(source, before, after, label) {
  const at = source.indexOf(before);
  if (at < 0 || source.indexOf(before, at + before.length) >= 0) {
    throw new Error(`Bonsai ${PATCH_VERSION} ${label} must occur exactly once`);
  }
  return source.slice(0, at) + after + source.slice(at + before.length);
}

function patchWorkerSource(source) {
  source = normalizedSource(source);
  if (source.includes(PATCH_MARKER)) throw new Error(`Bonsai worker already contains ${PATCH_VERSION}`);
  // Hash identity is checked before this function is used for a real dist.
  // Capture local names instead of relying on one minifier's variable choices.
  const starts = [...source.matchAll(/async loadModel\(([\w$]+),([\w$]+),([\w$]+),([\w$]+)\)\{if\(\2\.tensorPlacement\)throw new ([\w$]+)\(/g)];
  if (starts.length !== 1) throw new Error(`Bonsai ${PATCH_VERSION} loadModel entry is not unique`);
  const [, request, params, signal, sink, errorType] = starts[0];
  const start = starts[0].index;
  const end = source.indexOf('async generate(', start);
  if (end < 0) throw new Error(`Bonsai ${PATCH_VERSION} loadModel boundary is missing`);
  const load = source.slice(start, end);
  const calls = [...load.matchAll(/let ([\w$]+)=await this\.downloadShards\(([\w$]+),([\w$]+),([\w$]+),([\w$]+),([\w$]+),([\w$]+),([\w$]+)\);/g)];
  if (calls.length !== 1) throw new Error(`Bonsai ${PATCH_VERSION} load shard call is not unique`);
  const [call, result, requestArg, , model, , cached, signalArg, sinkArg] = calls[0];
  if (requestArg !== request || signalArg !== signal || sinkArg !== sink) {
    throw new Error(`Bonsai ${PATCH_VERSION} load shard arguments do not match the verified protocol`);
  }
  const guarded = `let ${result}=${params}.cacheOnly===!0?${PATCH_MARKER}(${cached},${model},${signal},${errorType}):${call.slice(call.indexOf('await'), -1)};`;
  let patched = replaceOnce(source, call, guarded, 'load shard dispatch');
  patched = replaceOnce(patched, 'runtime:{implementation:`bonsai-wllama`',
    'features:{cacheOnlyLoad:!0},runtime:{implementation:`bonsai-wllama`', 'capability declaration');
  // This helper is safe outside the runtime IIFE: all its dependencies are
  // passed explicitly and its unique name cannot alias minified symbols.
  return `${normalizedSource(waveCutRequireCachedBlobsV1.toString())}\n${patched}`;
}

function linkedIdentity(dist) {
  const html = fs.readFileSync(path.join(dist, 'index.html'), 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`Bonsai ${PATCH_VERSION} main asset reference is missing`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`Bonsai ${PATCH_VERSION} worker asset reference is missing`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  return {html, main, worker, mainRef, workerRef};
}

function assertWorkerContract(source) {
  if (!source.startsWith(`${normalizedSource(waveCutRequireCachedBlobsV1.toString())}\n`)
    || !source.includes('features:{cacheOnlyLoad:!0},runtime:{implementation:`bonsai-wllama`')
    || !new RegExp(`\\.cacheOnly===!0\\?${PATCH_MARKER}\\(`).test(source)) {
    throw new Error(`Bonsai ${PATCH_VERSION} worker does not enforce the required cache-only load contract`);
  }
}

function applyVerifiedPatch(dist, supportedHashes) {
  const {html, main, worker, mainRef, workerRef} = linkedIdentity(dist);
  if (worker.includes(PATCH_MARKER)) {
    assertWorkerContract(worker);
    if (workerRef !== `worker-wavecut-${sha256(worker).slice(0, 12)}.js`
      || mainRef !== `index-wavecut-${sha256(main).slice(0, 12)}.js`) {
      throw new Error(`Bonsai ${PATCH_VERSION} patched asset names do not match their content`);
    }
    return {applied: false, alreadyPatched: true, version: PATCH_VERSION,
      worker: `assets/${workerRef}`, workerSha256: sha256(worker),
      main: `assets/${mainRef}`, mainSha256: sha256(main)};
  }
  if (!supportedHashes.includes(sha256(normalizedSource(worker)))) {
    throw new Error(`Bonsai ${PATCH_VERSION} unsupported worker SHA-256 ${sha256(worker)}`);
  }
  const nextWorker = patchWorkerSource(worker);
  assertWorkerContract(nextWorker);
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0, 12)}.js`;
  const nextMain = replaceOnce(main, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`, 'main worker reference');
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0, 12)}.js`;
  const nextHTML = replaceOnce(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`, 'HTML main reference');
  if (fs.existsSync(path.join(dist, 'assets', nextWorkerRef)) || fs.existsSync(path.join(dist, 'assets', nextMainRef))) {
    throw new Error(`Bonsai ${PATCH_VERSION} destination asset already exists`);
  }
  fs.writeFileSync(path.join(dist, 'assets', nextWorkerRef), nextWorker);
  fs.writeFileSync(path.join(dist, 'assets', nextMainRef), nextMain);
  fs.writeFileSync(path.join(dist, 'index.html'), nextHTML);
  fs.rmSync(path.join(dist, 'assets', workerRef));
  fs.rmSync(path.join(dist, 'assets', mainRef));
  return {applied: true, alreadyPatched: false, version: PATCH_VERSION,
    worker: `assets/${nextWorkerRef}`, workerSha256: sha256(nextWorker),
    main: `assets/${nextMainRef}`, mainSha256: sha256(nextMain)};
}

function applyBonsaiCacheOnlyPatch(dist) {
  // This contract is required for development and production alike. A runtime
  // incapable of safe activation must fail at packaging, not in a user's chat.
  return applyVerifiedPatch(path.resolve(dist), SUPPORTED_WORKER_HASHES);
}

module.exports = {
  PATCH_VERSION, PATCH_MARKER, SUPPORTED_WORKER_HASHES,
  applyBonsaiCacheOnlyPatch, patchWorkerSource, waveCutRequireCachedBlobsV1,
  _applyVerifiedPatch: applyVerifiedPatch, _assertWorkerContract: assertWorkerContract,
};
