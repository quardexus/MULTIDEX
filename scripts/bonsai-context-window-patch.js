const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const PATCH_VERSION = 'wavecut-fp32-quantized-context-v2';
const CAPABILITY = 'q4_0-flash/1';
const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
const BEFORE_POLICY = 'n.tuningScope===`benchmark`&&n.requestedBackend===`webgpu`&&n.flashMode===`auto`&&n.kvCacheType===`q4_0`';
const BEFORE_CONTEXT = 'let f=o?Math.min(d,u,2048):d,p=ft(t,f,l);';
const AFTER_CONTEXT = 'if(waveCutLegacyFp32&&d>u)throw new e(`FP32_QUANTIZED_KV_REQUIRED`,`This native runtime cannot allocate the requested FP32 context with compact Q4_0 KV. A qualified q4_0-flash/1 runtime is required; the window was not reduced.`);let f=d,p=ft(t,f,l);';

function once(source, before, after) {
  const at = source.indexOf(before);
  if (at < 0 || source.indexOf(before, at + before.length) !== -1) {
    throw new Error(`${PATCH_VERSION}: unique source boundary missing: ${before}`);
  }
  return source.slice(0, at) + after + source.slice(at + before.length);
}

function assertIdentity(source, expected, label) {
  if (!/^[a-f0-9]{64}$/.test(expected || '') || sha256(source) !== expected) {
    throw new Error(`${PATCH_VERSION}: ${label} SHA-256 mismatch`);
  }
}

function assertNativeCapability(contract) {
  if (contract?.fp32QuantizedKv !== CAPABILITY || !/^[a-f0-9]{64}$/.test(contract?.patches?.['fp32-kv.patch'] || '') ||
      !/^[a-f0-9]{64}$/.test(contract?.assets?.['wllama.wasm']?.sha256 || '') ||
      !Number.isSafeInteger(contract?.assets?.['wllama.wasm']?.bytes) || contract.assets['wllama.wasm'].bytes <= 0) {
    throw new Error(`${PATCH_VERSION}: qualified native FP32 Q4_0 KV / Flash capability is required`);
  }
}

function patchHostLoadContract(source) {
  // The JSPI binary uses memory64 and an 8 GiB maximum. The wasm32 compat
  // worker must retain its 4 GiB address-space limit.
  source = once(source, 'let maxBytes = 4096 * 1024 * 1024;',
    'let maxBytes = (isCompat ? 4096 : 8192) * 1024 * 1024;');
  source = once(source,
    'function wn(e,t=null){return e===`webgpu`?t===`webgpu-f32`?{nGpuLayers:24,offloadTokenEmbedding:!1}:{nGpuLayers:99999,offloadTokenEmbedding:!0}:{nGpuLayers:0,offloadTokenEmbedding:!1}}',
    'function wn(e,t=null,n){if(e!==`webgpu`)return{nGpuLayers:0,offloadTokenEmbedding:!1};if(n===`gpu-only`)return{nGpuLayers:99999,offloadTokenEmbedding:!0};if(n===`hybrid`)return{nGpuLayers:24,offloadTokenEmbedding:!1};return t===`webgpu-f32`?{nGpuLayers:24,offloadTokenEmbedding:!1}:{nGpuLayers:99999,offloadTokenEmbedding:!0}}');
  source = once(source, 'wn(g.selectedBackend,g.selectedExecutionMode)',
    'wn(g.selectedBackend,g.selectedExecutionMode,r.webgpuPlacement)');
  source = once(source, 'function _t(e,t,n,r=null){',
    'function _t(e,t,n,r=null,waveCutPlacement){');
  source = once(source,
    'if(n.layersGpu===null||n.layersGpu.offloaded<=0)throw Error(`${e.displayName} FP32 WebGPU tripwire: native log did not confirm hybrid GPU offload.`);return}',
    'if(n.layersGpu===null||n.layersGpu.offloaded<=0)throw Error(`${e.displayName} FP32 WebGPU tripwire: native log did not confirm hybrid GPU offload.`);if(waveCutPlacement===`gpu-only`){if(n.opsOnCpu!==0)throw Error(`${e.displayName} FP32 GPU-only tripwire: native log reports ${n.opsOnCpu} CPU op(s).`);if(n.layersGpu.offloaded!==n.layersGpu.total)throw Error(`${e.displayName} FP32 GPU-only tripwire: native log did not confirm all layers on the GPU.`)}return}');
  // The report variable shadows loadModel's request inside the final try block.
  // Retain the requested placement before entering it.
  source = once(source, 'waveCutLastLoadStage=null,',
    'waveCutRequestedPlacement=r.webgpuPlacement,waveCutLastLoadStage=null,');
  source = once(source, '_t(l,g.selectedBackend,r,g.selectedExecutionMode)',
    '_t(l,g.selectedBackend,r,g.selectedExecutionMode,waveCutRequestedPlacement)');
  source = once(source,
    'if(g.selectedExecutionMode===null)throw new e(`MODEL_GATE_REJECTED`,`The model gate did not select an execution mode.`,g);',
    'if(g.selectedExecutionMode===null)throw new e(`MODEL_GATE_REJECTED`,`The model gate did not select an execution mode.`,g);if(r.executionModeOverride!==void 0){if(r.executionModeOverride!==`webgpu-f16`&&r.executionModeOverride!==`webgpu-f32`)throw new e(`INVALID_EXECUTION_MODE`,`Execution mode override must be webgpu-f16 or webgpu-f32.`);if(r.executionModeOverride===`webgpu-f16`&&!d.features.includes(`shader-f16`))throw new e(`WEBGPU_FEATURE_MISSING`,`The selected FP16 GPU-only rung requires shader-f16.`,{requirement:`shader-f16`});g.selectedExecutionMode=r.executionModeOverride;}');
  source = once(source, ',p=ht(l,r.backend,d,f,0);',
    ';if(r.debugSimulateMissingShaderF16)throw new e(`WEBGPU_FEATURE_MISSING`,`Diagnostic simulation: shader-f16 is unavailable.`,{requirement:`shader-f16`,diagnostic:!0});let p=ht(l,r.backend,d,f,0);');
  return source;
}

function patchContextWorkerSource(source, expectedSha256, nativeContract) {
  assertNativeCapability(nativeContract);
  assertIdentity(source, expectedSha256, 'preceding worker');
  // Long windows remain restricted to compact KV plus Flash. Legacy FP32
  // must fail before allocation, never request the 20 GiB F32 cache instead.
  source = once(source, BEFORE_POLICY, BEFORE_POLICY);
  // Preserve the architecture gate, actual native allocation and the equality
  // check on the loaded context. Precision fallback is not permission to shrink
  // the user's configured window. A failed allocation must remain a failed load.
  source = once(source, BEFORE_CONTEXT, AFTER_CONTEXT);
  source = once(source,
    'function Sn(t,n,r,i,a){let o=a===`webgpu-f32`,s=!o&&i.flashMode===`auto`,c=o?`f32`:i.kvCacheType,',
    `function Sn(t,n,r,i,a,waveCutFp32Kv){let o=a===\`webgpu-f32\`,waveCutLegacyFp32=o&&waveCutFp32Kv!==${JSON.stringify(CAPABILITY)},s=!waveCutLegacyFp32&&i.flashMode===\`auto\`,c=waveCutLegacyFp32?\`f32\`:i.kvCacheType,`);
  source = once(source, 'd=r??Math.min(t.defaultContext,u);',
    'd=r??(waveCutLegacyFp32?t.defaultContext:Math.min(t.defaultContext,u));');
  source = once(source,
    'Sn(l,r.backend,r.contextSize,o,g.selectedExecutionMode)',
    `Sn(l,r.backend,r.contextSize,o,g.selectedExecutionMode,this.wllamaFlavor===\`jspi\`?${JSON.stringify(CAPABILITY)}:null)`);
  source = once(source, 'this.logger().debug(`Loading model...`);let y=yield this.proxy.wllamaAction',
    `const waveCutLegacyFp32Loader=l&&v.fp32_quantized_kv!==${JSON.stringify(CAPABILITY)};if(waveCutLegacyFp32Loader&&(t.cache_type_k===\`q4_0\`||t.cache_type_v===\`q4_0\`||t.flash_attn))throw new Error(\`Native FP32 compact KV capability q4_0-flash/1 is missing; model allocation was not started.\`);this.logger().debug(\`Loading model...\`);let y=yield this.proxy.wllamaAction`);
  source = once(source, 'cache_type_k:l?`f32`:t.cache_type_k,cache_type_v:l?`f32`:t.cache_type_v,n_parallel:1,kv_unified:!1,flash_attn:!l&&t.flash_attn',
    'cache_type_k:waveCutLegacyFp32Loader?`f32`:t.cache_type_k,cache_type_v:waveCutLegacyFp32Loader?`f32`:t.cache_type_v,n_parallel:1,kv_unified:!1,flash_attn:!waveCutLegacyFp32Loader&&t.flash_attn');
  source = once(source, 'prefixCache:n===`jspi`?`system-prefix/1`:null}',
    `prefixCache:n===\`jspi\`?\`system-prefix/1\`:null,fp32QuantizedKv:n===\`jspi\`?${JSON.stringify(CAPABILITY)}:null}`);
  return patchHostLoadContract(source);
}

function applyBonsaiContextWindowPatch(dist, previous, nativeContract) {
  assertNativeCapability(nativeContract);
  const wasm = fs.readFileSync(path.join(dist, 'wasm', 'wllama.wasm'));
  if (wasm.length !== nativeContract.assets['wllama.wasm'].bytes || sha256(wasm) !== nativeContract.assets['wllama.wasm'].sha256 ||
      previous?.wasmSha256 !== nativeContract.assets['wllama.wasm'].sha256) {
    throw new Error(`${PATCH_VERSION}: staged native FP32 Q4_0 runtime identity mismatch`);
  }
  const htmlPath = path.join(dist, 'index.html');
  const html = fs.readFileSync(htmlPath, 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`${PATCH_VERSION}: missing main asset`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  assertIdentity(main, previous?.mainSha256, 'preceding main');
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`${PATCH_VERSION}: missing worker asset`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  const nextWorker = patchContextWorkerSource(worker, previous?.workerSha256, nativeContract);
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0, 12)}.js`;
  let nextMain = once(main, BEFORE_POLICY, BEFORE_POLICY);
  nextMain = once(nextMain,
    'let r=n!==void 0&&!n.features.includes(`shader-f16`);return t===`wasm`||r?Math.min(e.defaultContext,m):e.defaultContext',
    'return t===`wasm`?Math.min(e.defaultContext,m):e.defaultContext');
  nextMain = once(nextMain,
    'return e<=2048?`Context allocation · WebGPU FP32 · 2,048 safe limit`:`Context allocation · WebGPU FP16 long context`',
    'return `Context allocation · ${e.toLocaleString("en-US")} token limit`');
  nextMain = once(nextMain,
    'function Zt(e,t){if(e!==`wasm`)return t!==void 0&&!t.features.includes(`shader-f16`)?',
    `function Zt(e,t,n){if(e!==\`wasm\`)return t!==void 0&&!t.features.includes(\`shader-f16\`)&&n!==${JSON.stringify(CAPABILITY)}?`);
  nextMain = once(nextMain, 'Zt(E.backend,r?.webgpu)', 'Zt(E.backend,r?.webgpu,r?.features?.fp32QuantizedKv)');
  nextMain = once(nextMain, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`);
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0, 12)}.js`;
  const nextHTML = once(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`);
  fs.writeFileSync(path.join(dist, 'assets', nextWorkerRef), nextWorker);
  fs.writeFileSync(path.join(dist, 'assets', nextMainRef), nextMain);
  fs.writeFileSync(htmlPath, nextHTML);
  fs.rmSync(path.join(dist, 'assets', workerRef));
  fs.rmSync(path.join(dist, 'assets', mainRef));
  return {version: PATCH_VERSION, capability: CAPABILITY, mainSha256: sha256(nextMain), workerSha256: sha256(nextWorker),
    sourceMainSha256: previous.mainSha256, sourceWorkerSha256: previous.workerSha256,
    wasmSha256: nativeContract.assets['wllama.wasm'].sha256,
    contextPolicy: 'requested-window-compact-kv-with-native-allocation-checks'};
}

module.exports = {PATCH_VERSION, CAPABILITY, assertNativeCapability, patchContextWorkerSource, applyBonsaiContextWindowPatch};
