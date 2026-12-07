const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const MODEL = require('./bonsai2-model.json');

const PATCH_VERSION = 'wavecut-bonsai2-pq2-hadamard-v1';
const CAPABILITY = 'pq2-hadamard-bf16-webgpu/1';
const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
const MODEL_IDS_BEFORE = 'new Set([`27b`,`27b_q2`])';
const MODEL_IDS_AFTER = 'new Set([`27b`,`27b_q2`,`27b_v2_pq2`])';

function once(source, before, after) {
  const at = source.indexOf(before);
  if (at < 0 || source.indexOf(before, at + before.length) !== -1) {
    throw new Error(`${PATCH_VERSION}: unique source boundary missing: ${before}`);
  }
  return source.slice(0, at) + after + source.slice(at + before.length);
}

function assertBonsai2Native(contract, prefixReceipt) {
  if (contract?.bonsai2 !== CAPABILITY || !/^[a-f0-9]{64}$/.test(contract?.patches?.['bonsai2.patch'] || '') ||
      !/^[a-f0-9]{64}$/.test(prefixReceipt?.nativeIdentity || '') ||
      prefixReceipt?.wasmSha256 !== contract?.assets?.['wllama.wasm']?.sha256) {
    throw new Error(`${PATCH_VERSION}: qualified PQ2/Hadamard/BF16 native runtime is required`);
  }
}

function patchBonsai2WorkerSource(source, expectedSha256) {
  if (!/^[a-f0-9]{64}$/.test(expectedSha256 || '') || sha256(source) !== expectedSha256) {
    throw new Error(`${PATCH_VERSION}: prefix worker SHA-256 mismatch`);
  }
  // The preceding four patches attest the exact canonical bundle and native
  // loader. Admit one additional manifest ID; model loading, OPFS cache keys,
  // old model URLs, and graph checks keep their existing implementation.
  source = once(source, MODEL_IDS_BEFORE, MODEL_IDS_AFTER);
  source = once(source, 'structuredOutput:`json-schema/1`,prefixCache:',
    `structuredOutput:\`json-schema/1\`,bonsai2:${JSON.stringify(CAPABILITY)},prefixCache:`);
  return source;
}

function applyBonsai2RuntimePatch(dist, {nativeContract, prefixReceipt} = {}) {
  assertBonsai2Native(nativeContract, prefixReceipt);
  const htmlPath = path.join(dist, 'index.html');
  const html = fs.readFileSync(htmlPath, 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`${PATCH_VERSION}: missing main asset`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  if (sha256(main) !== prefixReceipt.mainSha256) throw new Error(`${PATCH_VERSION}: prefix main SHA-256 mismatch`);
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`${PATCH_VERSION}: missing worker asset`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  const nextWorker = patchBonsai2WorkerSource(worker, prefixReceipt.workerSha256);
  const wasm = fs.readFileSync(path.join(dist, 'wasm', 'wllama.wasm'));
  if (wasm.length !== nativeContract.assets['wllama.wasm'].bytes || sha256(wasm) !== prefixReceipt.wasmSha256) {
    throw new Error(`${PATCH_VERSION}: staged native runtime identity mismatch`);
  }
  const manifestPath = path.join(dist, 'manifest', 'models.json');
  const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
  if (manifest.schemaVersion !== 2 || !Array.isArray(manifest.models) ||
      !manifest.models.some(model => model.id === '27b') ||
      manifest.models.some(model => model.id === MODEL.id)) {
    throw new Error(`${PATCH_VERSION}: unexpected model manifest`);
  }
  manifest.models.push(structuredClone(MODEL));
  const nextManifest = JSON.stringify(manifest, null, 2) + '\n';
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0,12)}.js`;
  let nextMain = once(main, MODEL_IDS_BEFORE, MODEL_IDS_AFTER);
  nextMain = once(nextMain,'[`bonsai-27b`,`bonsai-27b-q2`]','[`bonsai-27b`,`bonsai-27b-q2`,`bonsai-27b-v2-pq2`]');
  nextMain = once(nextMain, 'manifestId===`27b_q2`?`Q2_0`:`Q1_0`', 'manifestId===`27b_v2_pq2`?`PQ2_0`:e.find(e=>e.id===t)?.manifestId===`27b_q2`?`Q2_0`:`Q1_0`');
  const oldTier='"27b_q2":{id:`bonsai-27b-q2`,botanicalName:`Sequoia ternaria`,parameters:`27B`,descriptor:`Ternary quality canopy`,capability:`Quality`}';
  nextMain = once(nextMain,oldTier,oldTier+',"27b_v2_pq2":{id:`bonsai-27b-v2-pq2`,botanicalName:`Sequoia nova`,parameters:`27B`,descriptor:`Bonsai 2 ternary model`,capability:`Bonsai 2`}');
  nextMain = once(nextMain, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`);
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0,12)}.js`;
  const nextHTML = once(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`);
  fs.writeFileSync(path.join(dist,'assets',nextWorkerRef),nextWorker);
  fs.writeFileSync(path.join(dist,'assets',nextMainRef),nextMain);
  fs.writeFileSync(manifestPath,nextManifest);
  fs.writeFileSync(htmlPath,nextHTML);
  fs.rmSync(path.join(dist,'assets',workerRef));
  fs.rmSync(path.join(dist,'assets',mainRef));
  return {version:PATCH_VERSION,capability:CAPABILITY,modelId:MODEL.id,
    mainSha256:sha256(nextMain),workerSha256:sha256(nextWorker),manifestSha256:sha256(nextManifest),wasmSha256:prefixReceipt.wasmSha256};
}

module.exports={PATCH_VERSION,CAPABILITY,MODEL,assertBonsai2Native,patchBonsai2WorkerSource,applyBonsai2RuntimePatch};
