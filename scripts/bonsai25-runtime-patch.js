const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const MODELS = require('./bonsai25-models.json');
const {CAPABILITY: BONSAI2_CAPABILITY} = require('./bonsai2-runtime-patch');

const PATCH_VERSION = 'wavecut-bonsai25-pq2-ptq1-v1';
const CAPABILITY = 'ptq1-webgpu/1';
const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
const MODEL_IDS_BEFORE = 'new Set([`27b`,`27b_q2`,`27b_v2_pq2`])';
const MODEL_IDS_AFTER = 'new Set([`27b`,`27b_q2`,`27b_v2_pq2`,`27b_v25_pq2`,`27b_v25_ptq1`])';
const PERSISTED_BEFORE = '[`bonsai-27b`,`bonsai-27b-q2`,`bonsai-27b-v2-pq2`]';
const PERSISTED_AFTER = '[`bonsai-27b`,`bonsai-27b-q2`,`bonsai-27b-v2-pq2`,`bonsai-27b-v25-pq2`,`bonsai-27b-v25-ptq1`]';
const QUANT_BEFORE = 'e.find(e=>e.id===t)?.manifestId===`27b_v2_pq2`?`PQ2_0`:';
const QUANT_AFTER = 'e.find(e=>e.id===t)?.manifestId===`27b_v2_pq2`||e.find(e=>e.id===t)?.manifestId===`27b_v25_pq2`?`PQ2_0`:' +
  'e.find(e=>e.id===t)?.manifestId===`27b_v25_ptq1`?`PTQ1_0`:';
const TIER_BEFORE = '"27b_v2_pq2":{id:`bonsai-27b-v2-pq2`,botanicalName:`Sequoia nova`,parameters:`27B`,descriptor:`Bonsai 2 ternary model`,capability:`Bonsai 2`}';
const TIER_AFTER = TIER_BEFORE +
  ',"27b_v25_pq2":{id:`bonsai-27b-v25-pq2`,botanicalName:`Sequoia nova`,parameters:`27B`,descriptor:`Bonsai 2.5 ternary model, PQ2_0`,capability:`Bonsai 2.5`}' +
  ',"27b_v25_ptq1":{id:`bonsai-27b-v25-ptq1`,botanicalName:`Sequoia nova`,parameters:`27B`,descriptor:`Bonsai 2.5 ternary model, PTQ1_0`,capability:`Bonsai 2.5`}';

function once(source, before, after) {
  const at = source.indexOf(before);
  if (at < 0 || source.indexOf(before, at + before.length) !== -1) {
    throw new Error(`${PATCH_VERSION}: unique source boundary missing: ${before}`);
  }
  return source.slice(0, at) + after + source.slice(at + before.length);
}

// PQ2_0 is bonsai2.patch's; PTQ1_0 needs its own qualified native patch.
function assertBonsai25Native(contract, previous) {
  if (contract?.ptq1 !== CAPABILITY || !/^[a-f0-9]{64}$/.test(contract?.patches?.['ptq1.patch'] || '') ||
      previous?.capability !== BONSAI2_CAPABILITY ||
      previous?.wasmSha256 !== contract?.assets?.['wllama.wasm']?.sha256) {
    throw new Error(`${PATCH_VERSION}: qualified PQ2_0 and PTQ1_0 native runtime is required`);
  }
}

function patchBonsai25WorkerSource(source, expectedSha256) {
  if (!/^[a-f0-9]{64}$/.test(expectedSha256 || '') || sha256(source) !== expectedSha256) {
    throw new Error(`${PATCH_VERSION}: Bonsai 2 worker SHA-256 mismatch`);
  }
  source = once(source, MODEL_IDS_BEFORE, MODEL_IDS_AFTER);
  source = once(source, `bonsai2:${JSON.stringify(BONSAI2_CAPABILITY)},`,
    `bonsai2:${JSON.stringify(BONSAI2_CAPABILITY)},ptq1:${JSON.stringify(CAPABILITY)},`);
  return source;
}

function applyBonsai25RuntimePatch(dist, {nativeContract, previous} = {}) {
  assertBonsai25Native(nativeContract, previous);
  const htmlPath = path.join(dist, 'index.html');
  const html = fs.readFileSync(htmlPath, 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`${PATCH_VERSION}: missing main asset`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  if (sha256(main) !== previous.mainSha256) throw new Error(`${PATCH_VERSION}: Bonsai 2 main SHA-256 mismatch`);
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`${PATCH_VERSION}: missing worker asset`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  const nextWorker = patchBonsai25WorkerSource(worker, previous.workerSha256);
  const wasm = fs.readFileSync(path.join(dist, 'wasm', 'wllama.wasm'));
  if (wasm.length !== nativeContract.assets['wllama.wasm'].bytes || sha256(wasm) !== previous.wasmSha256) {
    throw new Error(`${PATCH_VERSION}: staged native runtime identity mismatch`);
  }
  const manifestPath = path.join(dist, 'manifest', 'models.json');
  const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
  // Bonsai 2 stays listed so its retired weights can still be evicted from the cache.
  if (manifest.schemaVersion !== 2 || !Array.isArray(manifest.models) ||
      !manifest.models.some(model => model.id === '27b') ||
      !manifest.models.some(model => model.id === '27b_v2_pq2') ||
      manifest.models.some(model => MODELS.some(added => added.id === model.id))) {
    throw new Error(`${PATCH_VERSION}: unexpected model manifest`);
  }
  manifest.models.push(...structuredClone(MODELS));
  const nextManifest = JSON.stringify(manifest, null, 2) + '\n';
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0,12)}.js`;
  let nextMain = once(main, MODEL_IDS_BEFORE, MODEL_IDS_AFTER);
  nextMain = once(nextMain, PERSISTED_BEFORE, PERSISTED_AFTER);
  nextMain = once(nextMain, QUANT_BEFORE, QUANT_AFTER);
  nextMain = once(nextMain, TIER_BEFORE, TIER_AFTER);
  nextMain = once(nextMain, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`);
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0,12)}.js`;
  const nextHTML = once(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`);
  fs.writeFileSync(path.join(dist, 'assets', nextWorkerRef), nextWorker);
  fs.writeFileSync(path.join(dist, 'assets', nextMainRef), nextMain);
  fs.writeFileSync(manifestPath, nextManifest);
  fs.writeFileSync(htmlPath, nextHTML);
  fs.rmSync(path.join(dist, 'assets', workerRef));
  fs.rmSync(path.join(dist, 'assets', mainRef));
  return {version: PATCH_VERSION, capability: CAPABILITY, modelIds: MODELS.map(model => model.id),
    mainSha256: sha256(nextMain), workerSha256: sha256(nextWorker), manifestSha256: sha256(nextManifest), wasmSha256: previous.wasmSha256};
}

module.exports = {PATCH_VERSION, CAPABILITY, MODELS, assertBonsai25Native, patchBonsai25WorkerSource, applyBonsai25RuntimePatch};
