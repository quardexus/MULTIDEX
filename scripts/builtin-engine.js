const fs = require('node:fs');
const crypto = require('node:crypto');
const os = require('node:os');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const {
  readBonsaiDistManifest,
  verifyBonsaiDist,
} = require('./bonsai-release');
const {
  resolveReleaseGoWork,
  verifyPreparedBonsaiDist,
} = require('./release-workspace');
const { applyBonsaiLoadErrorPatch } = require('./bonsai-load-error-patch');
const { applyBonsaiCacheOnlyPatch } = require('./bonsai-cache-only-patch');
const { applyBonsaiStructuredOutputPatch } = require('./bonsai-structured-output-patch');
const { applyBonsaiPrefixCachePatch, readNativePayload } = require('./bonsai-prefix-cache-patch');
const { applyBonsai2RuntimePatch } = require('./bonsai2-runtime-patch');
const { applyBonsai25RuntimePatch } = require('./bonsai25-runtime-patch');
const { applyBonsaiContextWindowPatch } = require('./bonsai-context-window-patch');

function resolveBuiltinEngineDist(appRoot) {
  const candidates = [
    process.env.BONSAI_DIST,
    path.resolve(appRoot, '.release-deps', 'bonsai', 'dist'),
    path.resolve(appRoot, '..', '.release-deps', 'bonsai', 'dist'),
  ].filter(Boolean).map(candidate => path.resolve(candidate));
  return candidates.find(candidate => fs.existsSync(path.join(candidate, 'wasm', 'wllama.wasm')))
    || candidates[0];
}

// Stage the browser-side Bonsai runtime into the Go embed package. Ordinary
// app builds and releases share this helper so they cannot drift again.
function prepareBuiltinEngine({
  appRoot,
  disabled = false,
  required = false,
  releaseDependencies,
}) {
  let engineDist = releaseDependencies?.prepared
    ? releaseDependencies.bonsai.dist
    : resolveBuiltinEngineDist(appRoot);
  const engineZip = path.join(appRoot, 'internal', 'inference', 'enginedist', 'dist.zip');
  const cleanup = () => fs.rmSync(engineZip, { force: true });

  cleanup();
  if (disabled) {
    return { embedded: false, tag: '', reason: 'disabled', cleanup };
  }
  if (releaseDependencies?.prepared) {
    // Re-read the canonical manifest and every source byte immediately before
    // staging; the earlier workspace check is not a substitute for this
    // embedding boundary.
    engineDist = verifyPreparedBonsaiDist(releaseDependencies.bonsai);
  }
  if (!engineDist || !fs.existsSync(path.join(engineDist, 'wasm', 'wllama.wasm'))) {
    if (required) {
      throw new Error(
        `Bonsai dist is missing at ${engineDist || '<unset>'}; set BONSAI_DIST or pass --no-builtin-engine`,
      );
    }
    return { embedded: false, tag: '', reason: 'not-found', cleanup };
  }

  const staging = fs.mkdtempSync(path.join(os.tmpdir(), 'multidex-engine-'));
  let enginePatch = null;
  let cacheOnlyPatch = null;
  let structuredOutputPatch = null;
  let prefixCachePatch = null;
  let bonsai2Patch = null;
  let bonsai25Patch = null;
  let contextWindowPatch = null;
  try {
    fs.cpSync(engineDist, staging, {
      recursive: true,
      filter: (source) => path.basename(source) !== 'wllama-compat.wasm',
    });
    if (releaseDependencies?.prepared) {
      const preparedManifest = readBonsaiDistManifest(releaseDependencies.bonsai.manifest, {
        expectedSha256: releaseDependencies.bonsai.manifest_sha256,
        expectedCommit: releaseDependencies.bonsai.commit,
      }).manifest;
      verifyBonsaiDist(staging, {
        ...preparedManifest,
        files: preparedManifest.files.filter(
          entry => path.posix.basename(entry.path) !== 'wllama-compat.wasm',
        ),
      });
    }
    // The canonical bytes are verified first. The deterministic, hash-pinned
    // WaveCut patch then rewrites and renames the worker and its parent asset,
    // so neither a stale browser cache nor an approximate future bundle can be
    // used silently.
    enginePatch = applyBonsaiLoadErrorPatch(staging, {
      required: Boolean(releaseDependencies?.prepared),
    });
    // UI/host automatic activation is cache-only. The embedded runtime must
    // enforce that contract itself, including a cache change after the probe.
    // Reject an incompatible dist here instead of shipping an unusable Load.
    cacheOnlyPatch = applyBonsaiCacheOnlyPatch(staging);
    structuredOutputPatch = applyBonsaiStructuredOutputPatch(staging);
    const nativePayload = readNativePayload();
    prefixCachePatch = applyBonsaiPrefixCachePatch(staging, nativePayload);
    bonsai2Patch = applyBonsai2RuntimePatch(staging, {
      nativeContract: nativePayload.contract, prefixReceipt: prefixCachePatch,
    });
    bonsai25Patch = applyBonsai25RuntimePatch(staging, {
      nativeContract: nativePayload.contract, previous: bonsai2Patch,
    });
    contextWindowPatch = applyBonsaiContextWindowPatch(staging, bonsai25Patch, nativePayload.contract);
    const childEnv = { ...process.env, GOWORK: resolveReleaseGoWork(appRoot) };
    delete childEnv.UPDATE_SIGNING_KEY;
    delete childEnv.AUTHOR_SIGNING_KEY;
    execFileSync('go', ['run', './scripts/zipdir.go', staging, engineZip], {
      cwd: appRoot,
      env: childEnv,
      stdio: 'inherit',
    });
  } catch (error) {
    cleanup();
    throw error;
  } finally {
    fs.rmSync(staging, { recursive: true, force: true });
  }

  const payload = fs.readFileSync(engineZip);
  return {
    embedded: true,
    tag: 'builtinengine',
    bytes: payload.length,
    sha256: crypto.createHash('sha256').update(payload).digest('hex'),
    zipPath: engineZip,
    sourcePath: engineDist,
    enginePatch,
    cacheOnlyPatch,
    structuredOutputPatch,
    prefixCachePatch,
    bonsai2Patch,
    bonsai25Patch,
    contextWindowPatch,
    cleanup,
  };
}

module.exports = { prepareBuiltinEngine, resolveBuiltinEngineDist };
