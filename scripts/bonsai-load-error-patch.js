const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const PATCH_VERSION = 'wavecut-load-errors-v2';
const PATCH_MARKER = 'waveCutClassifyNativeLoadTrapV1';
const HASH_REPAIR_MARKER = 'waveCutHashRepairV1';

// This is the exact Bonsai dist pinned by the 0.6.75 release contract. The
// patch is intentionally fail-closed: a future bundle must either contain the
// integrated fix or get a source-level port instead of an approximate rewrite.
const BASE_IDENTITY = Object.freeze({
  worker: 'assets/worker-DlkV5Fny.js',
  workerSha256: '035405b9700ca06e5bab037facf1e9a62f3e474e56f6ae668252f7576eafde60',
  main: 'assets/index-0s-ub2uC.js',
  mainSha256: '3506ae00c11592127246ef27d74f647b8c16ff6a1e5e379b9fc57e0340708550',
  html: 'index.html',
  htmlSha256: '04305f23527c03c6561a0db487501066f084fda913ab2e9cdea82c83888ade5c',
});

// This exact dist contains the same behavior in committed TypeScript source.
// Formal builds still fail closed for every other unknown bundle; recognizing
// this content identity avoids rewriting the qualified source port with the
// older minified-bundle patch.
const SOURCE_INTEGRATED_IDENTITY = Object.freeze({
  worker: 'assets/worker-DSmHs2TO.js',
  workerSha256: '8f44ec43bcccad2be8dda76f47fd7ea24d28ca14057577e4b0980d8dab933348',
  main: 'assets/index-CnHC82ld.js',
  mainSha256: 'aec3607d8e4677737f3b76308e39641b900683fcae8a679c6b2207b707a386f7',
  html: 'index.html',
  htmlSha256: '0ee887a1c790943a974a071992ad74ee59a5dfa582a7fed878c347d623a3403c',
});

const LOGGER_FIELDS = 'var _n=class{lines=[];debugLines=[];webgpuTrace=[];deviceLost=null;';
const LOGGER_FIELDS_PATCHED = 'var _n=class{lines=[];debugLines=[];webgpuTrace=[];explicitOom=!1;deviceLost=null;';
const LOGGER_CLEAR = 'clear(){this.lines=[],this.debugLines=[],this.webgpuTrace=[],this.deviceLost=null}';
const LOGGER_CLEAR_PATCHED = 'clear(){this.lines=[],this.debugLines=[],this.webgpuTrace=[],this.explicitOom=!1,this.deviceLost=null}';
const LOGGER_APPEND = 'append(e){let t=e.map(e=>typeof e==`string`?e:JSON.stringify(e)).join(` `);this.debugLines.push(t.slice(0,4096)),this.debugLines.length>256&&this.debugLines.shift();let n=hn(t);';
const LOGGER_APPEND_PATCHED = 'append(e){let t=e.map(e=>typeof e==`string`?e:JSON.stringify(e)).join(` `);this.debugLines.push(t.slice(0,4096)),this.debugLines.length>256&&this.debugLines.shift();let n=hn(t);this.explicitOom||=/\\b(?:out of memory|insufficient memory|failed to (?:allocate|reserve)(?: memory)?|unable to allocate)\\b/i.test(t);';
const LOGGER_REPORT = 'report(){return{...gn(this.lines),debugLines:[...this.debugLines],webgpuTrace:[...this.webgpuTrace]}}';
const LOGGER_REPORT_PATCHED = 'report(){return{...gn(this.lines),debugLines:[...this.debugLines],explicitOom:this.explicitOom,webgpuTrace:[...this.webgpuTrace]}}';

const OLD_NORMALIZER = 'function Bn(t,n,r){if(U(t,r)||!zn(t))return t;let i=n.files.length>16,a=n.files.slice(0,16).map((e,t)=>(e.path.length>160&&(i=!0),{index:t,path:e.path.slice(0,160)})),o={kind:`cache-unreadable`,modelId:n.id,shardCount:n.files.length,shards:a,truncated:i};return new e(`CACHE_UNREADABLE`,`Cached shards for model ${n.id} became unreadable during native model load.`,o)}';
const LOAD_PROGRESS = 'w=H(h.shards??Mn(l,x)),T=Dn(o,s),E=wn(g.selectedBackend,g.selectedExecutionMode),D=this.nativeLog.onModelLoadProgress(e=>{let n=this.nativeLog.report();';
const LOAD_PROGRESS_PATCHED = 'w=H(h.shards??Mn(l,x)),T=Dn(o,s),E=wn(g.selectedBackend,g.selectedExecutionMode),waveCutLastLoadStage=null,D=this.nativeLog.onModelLoadProgress(e=>{(e.current===`metadata`||e.current===`tensors`)&&(waveCutLastLoadStage=e.current);let n=this.nativeLog.report();';
const LOAD_CATCH = 'throw Cn(g.selectedExecutionMode,this.nativeLog.report(),!1),Bn(e,l,i)}';
const LOAD_CATCH_PATCHED = 'throw Cn(g.selectedExecutionMode,this.nativeLog.report(),!1),Bn(e,l,i,this.nativeLog.report(),g.selectedExecutionMode,waveCutLastLoadStage)}';
const CACHE_FETCH = 'let a=yield fetch(e,d(d({},t.headers?{headers:t.headers}:{}),t.signal?{signal:t.signal}:{}));';
const CACHE_FETCH_PATCHED = 'let a=yield fetch(e,d(d(d({},t.headers?{headers:t.headers}:{}),t.signal?{signal:t.signal}:{}),t.cache?{cache:t.cache}:{}));';
const DOWNLOAD_SHARDS_START = 'async downloadShards(t,r,i,a,o,s,c){';
const DOWNLOAD_SHARDS_END = 'async downloadModel(t,r,i,a){';

function sha256(value) {
  return crypto.createHash('sha256').update(value).digest('hex');
}

function replaceExactlyOnce(source, before, after, label) {
  const first = source.indexOf(before);
  const second = first < 0 ? -1 : source.indexOf(before, first + before.length);
  if (first < 0 || second >= 0) {
    const count = first < 0 ? 0 : 2;
    throw new Error(`Bonsai ${PATCH_VERSION} sentinel ${label} matched ${count === 2 ? 'more than one' : 'zero'} times`);
  }
  return `${source.slice(0, first)}${after}${source.slice(first + before.length)}`;
}

function replaceBoundedExactlyOnce(source, start, end, replacement, label) {
  const first = source.indexOf(start);
  const second = first < 0 ? -1 : source.indexOf(start, first + start.length);
  const finish = first < 0 ? -1 : source.indexOf(end, first + start.length);
  const secondEnd = finish < 0 ? -1 : source.indexOf(end, finish + end.length);
  if (first < 0 || second >= 0 || finish < 0 || secondEnd >= 0) {
    throw new Error(`Bonsai ${PATCH_VERSION} bounded sentinel ${label} is not unique`);
  }
  return `${source.slice(0, first)}${replacement}${source.slice(finish)}`;
}

// Kept dependency-free so the identical function body can be inserted into
// the browser worker and exercised directly by the Node tests.
function waveCutClassifyNativeLoadTrapV1(error, report, precision, stage) {
  if (!(error instanceof Error) || error.name === 'AbortError' || typeof error.code === 'string') {
    return null;
  }
  const message = String(error.message || '').trim();
  const lower = message.toLowerCase();
  const exactAbort = /^(?:\(\s*abort\s*\)|\[\s*abort\s*\]|abort|aborted(?:\([^)]{0,192}\))?)$/i.test(message);
  const runtimeAbort = error.name === 'RuntimeError' && /^(?:abort|aborted)\b/i.test(message);
  const outOfBounds = /(?:memory access out of bounds|out of bounds memory access)/i.test(message);
  const unreachable = /(?:^|\b)unreachable(?:$|\b)/i.test(message);
  const runtimeTrap = error.name === 'RuntimeError' && (runtimeAbort || outOfBounds || unreachable);
  const explicitOom = report?.explicitOom === true;
  const directOom = /^(?:out of memory|insufficient memory|failed to (?:allocate|reserve)(?: memory)?|unable to allocate)\b/i.test(message);
  if (!exactAbort && !runtimeTrap && !(explicitOom && directOom)) {
    return null;
  }
  const safeStage = stage === 'metadata' || stage === 'tensors' ? stage : 'unknown';
  const safePrecision = precision === 'webgpu-f16' || precision === 'webgpu-f32'
    ? precision
    : 'unknown';
  const trap = outOfBounds
    ? 'memory-out-of-bounds'
    : unreachable
      ? 'unreachable'
      : 'runtime-trap';
  const details = {
    kind: 'native-load-trap',
    stage: safeStage,
    trap,
    precision: safePrecision,
    cache: 'verified',
    explicitOom,
    evidence: explicitOom ? 'explicit-oom-marker' : exactAbort ? 'native-abort' : 'wasm-trap',
  };
  if (Number.isSafeInteger(report?.allocatedBufferBytes) && report.allocatedBufferBytes >= 0) {
    details.allocatedBufferBytes = report.allocatedBufferBytes;
  }
  return {
    message: explicitOom
      ? 'The native runtime reported a memory allocation failure while loading the model.'
      : `The native WebAssembly runtime stopped while loading the model (${safeStage} stage).`,
    details,
  };
}

function patchedNormalizerSource() {
  return `${waveCutClassifyNativeLoadTrapV1.toString()}function Bn(t,n,r,i,a,o){if(U(t,r))return t;if(zn(t)){let i=n.files.length>16,a=n.files.slice(0,16).map((e,t)=>(e.path.length>160&&(i=!0),{index:t,path:e.path.slice(0,160)})),o={kind:\`cache-unreadable\`,modelId:n.id,shardCount:n.files.length,shards:a,truncated:i};return new e(\`CACHE_UNREADABLE\`,\`Cached shards for model \${n.id} became unreadable during native model load.\`,o)}let s=${PATCH_MARKER}(t,i,a,o);return s===null?t:new e(\`NATIVE_LOAD_TRAP\`,s.message,s.details)}`;
}

// This is the pinned worker's downloadShards method with one deliberately
// narrow behavioural change: a verified size/hash failure deletes only that
// shard and queues it again. Two clean, cache-bypassing retries are attempted
// before the original typed error is surfaced. Repair byte counters cover only
// the damaged shards, so the shell can display an honest 0..100 repair bar
// instead of pretending the already-cached model is being downloaded again.
async function waveCutHashRepairV1(t, r, i, a, o, s, c) {
  /* waveCutHashRepairV1 */
  const linkedAbort = new AbortController();
  const abortLinked = () => linkedAbort.abort(s.reason);
  if (s.aborted) abortLinked();
  else s.addEventListener('abort', abortLinked, { once: true });
  const signal = linkedAbort.signal;
  const loaded = i.files.map((file, index) => (o.blobs[index] ? file.bytes : 0));
  const shards = o.shards ?? Mn(i, o.blobs);
  const repairAttempts = new Map();
  const repairing = new Set();
  const repairReasons = new Map();
  const emit = (index, requestedPhase = 'download') => {
    const file = i.files[index] ?? null;
    let repairLoadedBytes = 0;
    let repairTotalBytes = 0;
    for (const repairIndex of repairing) {
      const repairFile = i.files[repairIndex];
      if (!repairFile) continue;
      repairTotalBytes += repairFile.bytes;
      repairLoadedBytes += Math.min(loaded[repairIndex] ?? 0, repairFile.bytes);
    }
    const isRepairing = repairing.size > 0;
    const activeRepairIndex = isRepairing ? repairing.values().next().value : null;
    const activeRepairFile = activeRepairIndex === null ? null : i.files[activeRepairIndex] ?? null;
    const phase = isRepairing ? 'repair' : requestedPhase;
    W(c, t, {
      phase,
      loadedBytes: loaded.reduce((sum, value) => sum + value, 0),
      totalBytes: i.downloadBytes,
      repairLoadedBytes,
      repairTotalBytes,
      repairing: isRepairing,
      repairReason: activeRepairIndex === null ? null : repairReasons.get(activeRepairIndex) ?? null,
      repairShardIndex: activeRepairIndex,
      repairShardCount: i.files.length,
      repairShardPath: activeRepairFile?.path ?? null,
      shardIndex: index,
      shardCount: i.files.length,
      shardPath: file?.path ?? null,
      stageProgress: requestedPhase === 'verify' ? Fn(shards) / i.downloadBytes : Pn(shards) / i.downloadBytes,
      residentBytes: null,
      shards: H(shards),
    });
  };
  emit(0);
  const queue = i.files.map((file, index) => index).filter(index => o.blobs[index] === null);
  let stopped = false;
  let captured = false;
  let fatal = null;
  const run = async () => {
    while (!stopped && queue.length > 0) {
      n(signal);
      const index = queue.shift();
      if (index === undefined) return;
      const file = i.files[index];
      const url = a[index];
      if (!file || !url) throw new e('INVALID_SHARD_ORDER', 'Manifest shard URL and file counts differ.');
      const shard = shards[index];
      if (!shard) throw new e('INVALID_SHARD_ORDER', 'Manifest shard progress is incomplete.');
      const repairAttempt = repairAttempts.get(index) ?? 0;
      try {
        shard.state = 'downloading';
        shard.loadedBytes = 0;
        shard.verifiedBytes = 0;
        emit(index);
        await r.cacheManager.download(url, {
          signal,
          cache: repairAttempt > 0 ? 'reload' : undefined,
          metadataAdditional: { originalURL: url, originalSize: file.bytes, sha256: file.sha256 },
          progressCallback: ({ loaded: value }) => {
            loaded[index] = Math.min(value, file.bytes);
            shard.loadedBytes = loaded[index] ?? 0;
            emit(index);
          },
        });
        n(signal);
        const blob = await r.cacheManager.open(url);
        if (!blob || blob.size !== file.bytes) {
          throw new e('SHARD_SIZE_MISMATCH', `Downloaded shard ${file.path} has ${blob?.size ?? 0} bytes; expected ${file.bytes}.`);
        }
        shard.state = 'verifying';
        shard.loadedBytes = file.bytes;
        shard.verifiedBytes = 0;
        loaded[index] = file.bytes;
        emit(index, 'verify');
        const hash = await It(blob, file.sha256, signal, value => {
          shard.verifiedBytes = Math.min(value, file.bytes);
          emit(index, 'verify');
        });
        if (!hash.matches) {
          throw new e('SHARD_HASH_MISMATCH', `Downloaded shard ${file.path} has SHA-256 ${hash.actualSha256}; expected ${file.sha256}.`);
        }
        const name = await r.cacheManager.getNameFromURL(url);
        await r.cacheManager.writeMetadata(name, {
          etag: 'manifest-v2', originalURL: url, originalSize: file.bytes, sha256: file.sha256,
        });
        o.blobs[index] = blob;
        loaded[index] = file.bytes;
        shard.loadedBytes = file.bytes;
        shard.verifiedBytes = file.bytes;
        shard.state = 'complete';
        emit(index);
        repairing.delete(index);
        repairReasons.delete(index);
      } catch (error) {
        const failure = Vn(error, signal);
        o.blobs[index] = null;
        loaded[index] = 0;
        shard.loadedBytes = 0;
        shard.verifiedBytes = 0;
        let deleted = false;
        let deleteError;
        try {
          await r.cacheManager.delete(url, { sha256: file.sha256 });
          deleted = true;
        } catch (cleanupError) {
          deleteError = cleanupError;
        }
        if (failure === 'verification' && deleted && repairAttempt < 2 && !signal.aborted) {
          repairAttempts.set(index, repairAttempt + 1);
          repairing.add(index);
          repairReasons.set(index, error instanceof e && error.code === 'SHARD_SIZE_MISMATCH'
            ? 'size_mismatch'
            : 'hash_mismatch');
          shard.state = 'queued';
          queue.unshift(index);
          emit(index, 'repair');
          continue;
        }
        stopped = true;
        shard.state = 'error';
        repairing.delete(index);
        repairReasons.delete(index);
        emit(index, failure === 'verification' ? 'verify' : 'download');
        const wrapped = Hn(error, failure, index, i.files.length, file.path, deleted, deleteError);
        if (!captured) {
          captured = true;
          fatal = wrapped;
        }
        return;
      }
    }
  };
  const workers = Array.from({ length: Math.min(3, Math.max(1, queue.length)) }, () => run());
  let settled;
  try {
    settled = await Promise.allSettled(workers);
  } finally {
    s.removeEventListener('abort', abortLinked);
  }
  if (fatal !== null) throw fatal;
  const rejected = settled.find(result => result.status === 'rejected');
  if (rejected) throw rejected.reason;
  n(s);
  const blobs = o.blobs;
  if (blobs.some(blob => blob === null)) {
    throw new e('SHARD_LOAD_INCOMPLETE', 'One or more model shards are unavailable.');
  }
  return blobs;
}

function patchedDownloadShardsSource() {
  return waveCutHashRepairV1.toString()
    .replace(/\r\n?/g, '\n')
    .replace(/^async function waveCutHashRepairV1/, 'async downloadShards');
}

function patchWorkerSource(source) {
  if (source.includes(PATCH_MARKER)) {
    throw new Error(`Bonsai worker already contains ${PATCH_VERSION}`);
  }
  let result = replaceExactlyOnce(source, LOGGER_FIELDS, LOGGER_FIELDS_PATCHED, 'native-log-fields');
  result = replaceExactlyOnce(result, LOGGER_CLEAR, LOGGER_CLEAR_PATCHED, 'native-log-clear');
  result = replaceExactlyOnce(result, LOGGER_APPEND, LOGGER_APPEND_PATCHED, 'native-log-append');
  result = replaceExactlyOnce(result, LOGGER_REPORT, LOGGER_REPORT_PATCHED, 'native-log-report');
  result = replaceExactlyOnce(result, OLD_NORMALIZER, patchedNormalizerSource(), 'load-error-normalizer');
  result = replaceExactlyOnce(result, LOAD_PROGRESS, LOAD_PROGRESS_PATCHED, 'load-progress-stage');
  result = replaceExactlyOnce(result, LOAD_CATCH, LOAD_CATCH_PATCHED, 'load-catch');
  result = replaceExactlyOnce(result, CACHE_FETCH, CACHE_FETCH_PATCHED, 'cache-fetch-policy');
  result = replaceBoundedExactlyOnce(
    result,
    DOWNLOAD_SHARDS_START,
    DOWNLOAD_SHARDS_END,
    patchedDownloadShardsSource(),
    'download-shards',
  );
  return result;
}

function assertFileHash(file, expected, label) {
  const bytes = fs.readFileSync(file);
  const actual = sha256(bytes);
  if (actual !== expected) {
    throw new Error(`Bonsai ${PATCH_VERSION} ${label} SHA-256 mismatch: expected ${expected}, got ${actual}`);
  }
  return bytes;
}

function inspectPatchedDist(dist) {
  const htmlPath = path.join(dist, 'index.html');
  if (!fs.existsSync(htmlPath)) return null;
  const html = fs.readFileSync(htmlPath, 'utf8');
  const mainMatch = html.match(/\/assets\/(index-wavecut-[0-9a-f]{12}\.js)/);
  if (!mainMatch) return null;
  const mainPath = path.join(dist, 'assets', mainMatch[1]);
  if (!fs.existsSync(mainPath)) throw new Error(`Bonsai ${PATCH_VERSION} patched main asset is missing`);
  const main = fs.readFileSync(mainPath, 'utf8');
  if (!mainMatch[1].includes(sha256(main).slice(0, 12))) {
    throw new Error(`Bonsai ${PATCH_VERSION} patched main filename does not match its content`);
  }
  const workerMatch = main.match(/\/assets\/(worker-wavecut-[0-9a-f]{12}\.js)/);
  if (!workerMatch) throw new Error(`Bonsai ${PATCH_VERSION} patched main does not reference a patched worker`);
  const workerPath = path.join(dist, 'assets', workerMatch[1]);
  if (!fs.existsSync(workerPath)) throw new Error(`Bonsai ${PATCH_VERSION} patched worker asset is missing`);
  const worker = fs.readFileSync(workerPath, 'utf8');
  if (!worker.includes(PATCH_MARKER) || !worker.includes(HASH_REPAIR_MARKER)
      || !workerMatch[1].includes(sha256(worker).slice(0, 12))) {
    throw new Error(`Bonsai ${PATCH_VERSION} patched worker identity is invalid`);
  }
  return {
    applied: false,
    alreadyPatched: true,
    version: PATCH_VERSION,
    worker: `assets/${workerMatch[1]}`,
    workerSha256: sha256(worker),
    main: `assets/${mainMatch[1]}`,
    mainSha256: sha256(main),
  };
}

function inspectSourceIntegratedDist(dist, identity = SOURCE_INTEGRATED_IDENTITY) {
  const workerPath = path.join(dist, ...identity.worker.split('/'));
  if (!fs.existsSync(workerPath)) return null;
  const mainPath = path.join(dist, ...identity.main.split('/'));
  const htmlPath = path.join(dist, ...identity.html.split('/'));
  const worker = assertFileHash(workerPath, identity.workerSha256, 'source-integrated worker');
  const main = assertFileHash(mainPath, identity.mainSha256, 'source-integrated main asset');
  const html = assertFileHash(htmlPath, identity.htmlSha256, 'source-integrated index.html');
  if (!main.includes(Buffer.from(`/${identity.worker}`))) {
    throw new Error(`Bonsai ${PATCH_VERSION} source-integrated main does not reference its worker`);
  }
  if (!html.includes(Buffer.from(`/${identity.main}`))) {
    throw new Error(`Bonsai ${PATCH_VERSION} source-integrated index does not reference its main asset`);
  }
  return {
    applied: false,
    alreadyPatched: true,
    sourceIntegrated: true,
    version: PATCH_VERSION,
    worker: identity.worker,
    workerSha256: sha256(worker),
    main: identity.main,
    mainSha256: sha256(main),
  };
}

function applyVerifiedPatch(dist, identity) {
  const workerPath = path.join(dist, ...identity.worker.split('/'));
  const mainPath = path.join(dist, ...identity.main.split('/'));
  const htmlPath = path.join(dist, ...identity.html.split('/'));
  const workerBytes = assertFileHash(workerPath, identity.workerSha256, 'worker');
  const mainBytes = assertFileHash(mainPath, identity.mainSha256, 'main asset');
  const htmlBytes = assertFileHash(htmlPath, identity.htmlSha256, 'index.html');

  const worker = patchWorkerSource(workerBytes.toString('utf8'));
  const workerHash = sha256(worker);
  const workerName = `worker-wavecut-${workerHash.slice(0, 12)}.js`;
  const workerRelative = `assets/${workerName}`;
  const main = replaceExactlyOnce(
    mainBytes.toString('utf8'),
    `/assets/${path.posix.basename(identity.worker)}`,
    `/assets/${workerName}`,
    'main-worker-reference',
  );
  const mainHash = sha256(main);
  const mainName = `index-wavecut-${mainHash.slice(0, 12)}.js`;
  const mainRelative = `assets/${mainName}`;
  const html = replaceExactlyOnce(
    htmlBytes.toString('utf8'),
    `/assets/${path.posix.basename(identity.main)}`,
    `/assets/${mainName}`,
    'html-main-reference',
  );

  const nextWorkerPath = path.join(dist, 'assets', workerName);
  const nextMainPath = path.join(dist, 'assets', mainName);
  if (fs.existsSync(nextWorkerPath) || fs.existsSync(nextMainPath)) {
    throw new Error(`Bonsai ${PATCH_VERSION} destination asset already exists`);
  }
  fs.writeFileSync(nextWorkerPath, worker);
  fs.writeFileSync(nextMainPath, main);
  fs.writeFileSync(htmlPath, html);
  fs.rmSync(workerPath);
  fs.rmSync(mainPath);

  return {
    applied: true,
    alreadyPatched: false,
    version: PATCH_VERSION,
    worker: workerRelative,
    workerSha256: workerHash,
    main: mainRelative,
    mainSha256: mainHash,
  };
}

function applyBonsaiLoadErrorPatch(dist, { required = true } = {}) {
  const resolved = path.resolve(dist);
  const alreadyPatched = inspectPatchedDist(resolved);
  if (alreadyPatched) return alreadyPatched;
  const sourceIntegrated = inspectSourceIntegratedDist(resolved);
  if (sourceIntegrated) return sourceIntegrated;
  const baseWorker = path.join(resolved, ...BASE_IDENTITY.worker.split('/'));
  if (!fs.existsSync(baseWorker)) {
    if (!required) {
      return { applied: false, alreadyPatched: false, version: PATCH_VERSION, skipped: 'unsupported-dist' };
    }
    throw new Error(`Bonsai ${PATCH_VERSION} requires the pinned worker ${BASE_IDENTITY.worker}`);
  }
  return applyVerifiedPatch(resolved, BASE_IDENTITY);
}

module.exports = {
  BASE_IDENTITY,
  SOURCE_INTEGRATED_IDENTITY,
  PATCH_MARKER,
  HASH_REPAIR_MARKER,
  PATCH_VERSION,
  applyBonsaiLoadErrorPatch,
  patchWorkerSource,
  waveCutClassifyNativeLoadTrapV1,
  waveCutHashRepairV1,
  _applyVerifiedPatch: applyVerifiedPatch,
  _inspectSourceIntegratedDist: inspectSourceIntegratedDist,
  _sentinels: {
    LOGGER_FIELDS,
    LOGGER_CLEAR,
    LOGGER_APPEND,
    LOGGER_REPORT,
    OLD_NORMALIZER,
    LOAD_PROGRESS,
    LOAD_CATCH,
    CACHE_FETCH,
    DOWNLOAD_SHARDS_START,
    DOWNLOAD_SHARDS_END,
  },
};
