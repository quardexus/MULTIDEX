const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const PATCH_VERSION = 'wavecut-structured-output-v1';
const PATCH_MARKER = 'waveCutStructuredFormatV1';
const SUPPORTED_WORKER_HASHES = Object.freeze([
  // Qualified release worker after load-errors-v2 and cache-only-load-v1.
  '18e97013fe87fc5a5bb83cca202799e0d037a19344f2bbef01d0d0a06edbc1dd',
]);
const sha256 = value => crypto.createHash('sha256').update(value).digest('hex');
const normalize = value => value.replace(/\r\n/g, '\n');

// Wllama's native OpenAI chat endpoint converts response_format.json_schema
// into constrained decoding. Keep this text-only path separate from native
// tool generation and reject incomplete/mixed envelopes instead of ignoring
// an unknown field. Ordinary chat retains its existing native policy.
function waveCutStructuredFormatV1(params, EngineRuntimeError) {
  const format = params.responseFormat;
  if (format === undefined) return undefined;
  if (!format || format.type !== 'json_schema' || !format.json_schema
    || format.json_schema.strict !== true || typeof format.json_schema.name !== 'string'
    || !/^mdx_memory_[a-z_]+_[1-3]$/.test(format.json_schema.name)
    || format.json_schema.schema?.type !== 'object'
    || format.json_schema.schema.additionalProperties !== false
    || params.toolChoice !== 'none' || (params.tools !== undefined && (!Array.isArray(params.tools) || params.tools.length !== 0))
    || params.cachePrompt !== false
    || !Array.isArray(params.messages)
    || params.messages.some(message => !['system', 'user', 'assistant'].includes(message.role) || message.tool_calls !== undefined)) {
    throw new EngineRuntimeError('INVALID_STRUCTURED_OUTPUT', 'Structured generation requires an exact text-only JSON schema request.');
  }
  return format;
}

function replaceOnce(source, before, after, label) {
  const at = source.indexOf(before);
  if (at < 0 || source.indexOf(before, at + before.length) >= 0) {
    throw new Error(`Bonsai ${PATCH_VERSION} ${label} must occur exactly once`);
  }
  return source.slice(0, at) + after + source.slice(at + before.length);
}

function patchWorkerSource(source) {
  source = normalize(source);
  if (source.includes(PATCH_MARKER)) throw new Error(`Bonsai worker already contains ${PATCH_VERSION}`);
  const entries = [...source.matchAll(/async generateOnce\(([\w$]+),([\w$]+),([\w$]+),([\w$]+)\)\{let /g)];
  if (entries.length !== 1) throw new Error(`Bonsai ${PATCH_VERSION} generate entry is not unique`);
  const [, , params] = entries[0];
  const native = [...source.matchAll(/createChatCompletion\(\{messages:([\w$]+)\.messages,stream:!0,max_tokens:/g)];
  if (native.length !== 1 || native[0][1] !== params) throw new Error(`Bonsai ${PATCH_VERSION} native chat dispatch is not unique`);
  const errorMatch = source.slice(entries[0].index).match(/throw new ([\w$]+)\(`MODEL_NOT_LOADED`/);
  if (!errorMatch) throw new Error(`Bonsai ${PATCH_VERSION} runtime error type is missing`);
  const before = native[0][0];
  const after = before.replace('messages:', `response_format:${PATCH_MARKER}(${params},${errorMatch[1]}),messages:`);
  let patched = replaceOnce(source, before, after, 'native chat dispatch');
  patched = replaceOnce(patched, 'features:{cacheOnlyLoad:!0}',
    'features:{cacheOnlyLoad:!0,structuredOutput:`json-schema/1`}', 'capability declaration');
  return `${normalize(waveCutStructuredFormatV1.toString())}\n${patched}`;
}

function assertWorkerContract(source) {
  if (!source.startsWith(`${normalize(waveCutStructuredFormatV1.toString())}\n`)
    || !source.includes('features:{cacheOnlyLoad:!0,structuredOutput:`json-schema/1`}')
    || !new RegExp(`createChatCompletion\\(\\{response_format:${PATCH_MARKER}\\([\\w$]+,[\\w$]+\\),messages:`).test(source)) {
    throw new Error(`Bonsai ${PATCH_VERSION} worker does not enforce the required structured-output contract`);
  }
}

function applyVerifiedPatch(dist, hashes) {
  const html = fs.readFileSync(path.join(dist, 'index.html'), 'utf8');
  const mainRef = html.match(/\/assets\/(index-[\w-]+\.js)/)?.[1];
  if (!mainRef) throw new Error(`Bonsai ${PATCH_VERSION} main reference is missing`);
  const main = fs.readFileSync(path.join(dist, 'assets', mainRef), 'utf8');
  const workerRef = main.match(/\/assets\/(worker-[\w-]+\.js)/)?.[1];
  if (!workerRef) throw new Error(`Bonsai ${PATCH_VERSION} worker reference is missing`);
  const worker = fs.readFileSync(path.join(dist, 'assets', workerRef), 'utf8');
  if (worker.includes(PATCH_MARKER)) {
    assertWorkerContract(worker);
    if (workerRef !== `worker-wavecut-${sha256(worker).slice(0, 12)}.js` || mainRef !== `index-wavecut-${sha256(main).slice(0, 12)}.js`) {
      throw new Error(`Bonsai ${PATCH_VERSION} patched asset names do not match content`);
    }
    return {applied: false, alreadyPatched: true, version: PATCH_VERSION, workerSha256: sha256(worker)};
  }
  if (!hashes.includes(sha256(normalize(worker)))) throw new Error(`Bonsai ${PATCH_VERSION} unsupported worker SHA-256 ${sha256(worker)}`);
  const nextWorker = patchWorkerSource(worker);
  assertWorkerContract(nextWorker);
  const nextWorkerRef = `worker-wavecut-${sha256(nextWorker).slice(0, 12)}.js`;
  const nextMain = replaceOnce(main, `/assets/${workerRef}`, `/assets/${nextWorkerRef}`, 'main worker reference');
  const nextMainRef = `index-wavecut-${sha256(nextMain).slice(0, 12)}.js`;
  const nextHTML = replaceOnce(html, `/assets/${mainRef}`, `/assets/${nextMainRef}`, 'HTML main reference');
  if (fs.existsSync(path.join(dist, 'assets', nextWorkerRef)) || fs.existsSync(path.join(dist, 'assets', nextMainRef))) throw new Error(`Bonsai ${PATCH_VERSION} destination asset already exists`);
  fs.writeFileSync(path.join(dist, 'assets', nextWorkerRef), nextWorker);
  fs.writeFileSync(path.join(dist, 'assets', nextMainRef), nextMain);
  fs.writeFileSync(path.join(dist, 'index.html'), nextHTML);
  fs.rmSync(path.join(dist, 'assets', workerRef));
  fs.rmSync(path.join(dist, 'assets', mainRef));
  return {applied: true, alreadyPatched: false, version: PATCH_VERSION,
    worker: `assets/${nextWorkerRef}`, workerSha256: sha256(nextWorker), main: `assets/${nextMainRef}`, mainSha256: sha256(nextMain)};
}

module.exports = {
  PATCH_VERSION, PATCH_MARKER, SUPPORTED_WORKER_HASHES, waveCutStructuredFormatV1, patchWorkerSource,
  applyBonsaiStructuredOutputPatch: dist => applyVerifiedPatch(path.resolve(dist), SUPPORTED_WORKER_HASHES),
  _applyVerifiedPatch: applyVerifiedPatch, _assertWorkerContract: assertWorkerContract,
};
