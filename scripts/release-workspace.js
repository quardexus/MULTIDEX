const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const {
  assertCommit,
  assertGitBonsaiDistProvenance,
  hashFile,
  parseGitLFSPointer,
  rawGitBlobOid,
  readBonsaiDistManifest,
  resolveGitBonsaiCommit,
  sanitizedGitEnv,
  verifyBonsaiDist,
} = require('./bonsai-release');

const DEPENDENCY_CONTRACT_VERSION = 'quardexus.release-dependencies.v2';
const DEFAULT_DEXUS_RELEASE_COMMIT = '8a8376d2e3611185c961ab18ce2b660a514b1a48';
const DEFAULT_AGENTKIT_RELEASE_COMMIT = 'c15df26128e9795847293fb5470093be1e5b6f74';
const FORMAL_RELEASE_DEPENDENCY_FLAG = '--require-prepared-dependencies';

function releaseDependencyPolicy(args = []) {
  const values = Array.from(args, value => String(value));
  const noPublish = values.includes('--no-publish');
  const formalNative = values.includes('--unsigned-native')
    || values.includes(FORMAL_RELEASE_DEPENDENCY_FLAG);
  const requirePrepared = !noPublish || formalNative;
  return {
    allowSiblingFallback: !requirePrepared,
    requirePrepared,
  };
}

function pinnedModuleVersion(appRoot, modulePath) {
  const source = fs.readFileSync(path.join(appRoot, 'go.mod'), 'utf8');
  const escaped = modulePath.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const match = new RegExp(`^\\s*${escaped}\\s+v(\\d+\\.\\d+\\.\\d+)\\s*$`, 'm').exec(source);
  if (!match) throw new Error(`app/go.mod does not pin an exact ${modulePath} release`);
  return match[1];
}

function releaseDependencyRoot(appRoot) {
  return path.resolve(appRoot, '..', '.release-deps');
}

// The release checks and the native host lifecycle tests must resolve exactly
// the same app and attested dependencies. Never inherit unrelated siblings.
function preparedReleaseGoWorkModules(appRoot) {
  const dependencyRoot = releaseDependencyRoot(appRoot);
  return [
    path.resolve(appRoot),
    path.join(dependencyRoot, 'dexus'),
    path.join(dependencyRoot, 'agentkit'),
    path.resolve(appRoot, '..', 'tests'),
  ];
}

function resolveReleaseGoWork(
  appRoot,
  env = process.env,
  { requirePrepared = false } = {},
) {
  const prepared = path.join(releaseDependencyRoot(appRoot), 'go.work');
  if (requirePrepared && env.RELEASE_GOWORK
      && path.resolve(env.RELEASE_GOWORK) !== path.resolve(prepared)) {
    throw new Error('publishing requires the prepared .release-deps/go.work workspace');
  }
  if (!requirePrepared && env.GOWORK === 'off') {
    return 'off';
  }
  const candidates = (requirePrepared ? [prepared] : [
    env.RELEASE_GOWORK,
    env.GOWORK,
    prepared,
    path.resolve(appRoot, '..', 'go.work'),
  ]).filter(value => value && value !== 'off').map(value => path.resolve(value));
  const workspace = candidates.find(candidate => fs.existsSync(candidate) && fs.statSync(candidate).isFile());
  if (!workspace) {
    if (!requirePrepared) {
      return 'off';
    }
    throw new Error('prepared release Go workspace is missing; provide RELEASE_GOWORK or .release-deps/go.work');
  }
  if (requirePrepared) assertPreparedReleaseGoWork(appRoot, workspace);
  return workspace;
}

function assertPreparedReleaseGoWork(appRoot, workspace) {
  let parsed;
  try {
    const env = { ...process.env, GOWORK: path.resolve(workspace) };
    delete env.UPDATE_SIGNING_KEY;
    delete env.AUTHOR_SIGNING_KEY;
    parsed = JSON.parse(execFileSync('go', ['work', 'edit', '-json'], {
      cwd: path.dirname(workspace),
      encoding: 'utf8',
      env,
      stdio: ['ignore', 'pipe', 'pipe'],
    }));
  } catch (error) {
    throw new Error(`cannot verify prepared release Go workspace: ${error.stderr?.trim() || error.message}`);
  }
  const dependencyRoot = releaseDependencyRoot(appRoot);
  const expected = preparedReleaseGoWorkModules(appRoot).sort();
  const actual = (Array.isArray(parsed.Use) ? parsed.Use : [])
    .map(entry => path.resolve(path.dirname(workspace), entry.DiskPath || ''))
    .sort();
  const appGo = /^\s*go\s+(\S+)\s*$/m.exec(fs.readFileSync(path.join(appRoot, 'go.mod'), 'utf8'))?.[1];
  const unexpectedDirectives = Object.keys(parsed)
    .filter(key => !['Go', 'Use', 'Replace'].includes(key));
  const expectedReplacements = new Map([
    [
      `github.com/quardexus/dexus@v${pinnedModuleVersion(appRoot, 'github.com/quardexus/dexus')}`,
      path.join(dependencyRoot, 'dexus'),
    ],
    [
      `github.com/quardexus/agentkit@v${pinnedModuleVersion(appRoot, 'github.com/quardexus/agentkit')}`,
      path.join(dependencyRoot, 'agentkit'),
    ],
  ]);
  const replacements = Array.isArray(parsed.Replace) ? parsed.Replace : [];
  const exactReplacements = replacements.length === expectedReplacements.size
    && replacements.every(entry => {
      const oldPath = entry?.Old?.Path;
      const oldVersion = entry?.Old?.Version;
      const newPath = entry?.New?.Path;
      const newVersion = entry?.New?.Version;
      if (!oldPath || !oldVersion || !newPath || newVersion) return false;
      const expectedPath = expectedReplacements.get(`${oldPath}@${oldVersion}`);
      return expectedPath
        && path.resolve(path.dirname(workspace), newPath) === path.resolve(expectedPath);
    });
  if (!appGo || parsed.Go !== appGo || unexpectedDirectives.length > 0
      || actual.length !== expected.length
      || actual.some((entry, index) => entry !== expected[index])
      || !exactReplacements) {
    throw new Error('prepared release Go workspace does not use exactly app, tests, Dexus, and AgentKit');
  }
  return path.resolve(workspace);
}

function assertCleanCheckout({ checkout, label, ignoreSubmodules = 'none' }) {
  const status = gitOutput(checkout, [
    'status',
    '--porcelain=v1',
    '--untracked-files=all',
    '--ignored=matching',
    `--ignore-submodules=${ignoreSubmodules}`,
  ]);
  if (status) {
    throw new Error(`${label} release checkout is dirty: ${status.split(/\r?\n/, 1)[0]}`);
  }
  return path.resolve(checkout);
}

function gitOutput(checkout, args, { encoding = 'utf8' } = {}) {
  try {
    const trustedCheckout = path.resolve(checkout);
    const output = execFileSync('git', [
      '-c', `safe.directory=${trustedCheckout}`,
      '-c', 'core.autocrlf=input',
      '-c', 'core.fsmonitor=false',
      '-c', 'core.safecrlf=false',
      '-c', 'core.untrackedCache=false',
      '-C', checkout,
      ...args,
    ], {
      encoding,
      env: sanitizedGitEnv(),
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    return Buffer.isBuffer(output) ? output : output.trim();
  } catch (error) {
    const stderr = Buffer.isBuffer(error.stderr)
      ? error.stderr.toString('utf8')
      : error.stderr;
    throw new Error(`cannot verify release checkout ${checkout}: ${stderr?.trim() || error.message}`);
  }
}

function normalizeCRLF(bytes) {
  const normalized = Buffer.allocUnsafe(bytes.length);
  let length = 0;
  for (let index = 0; index < bytes.length; index++) {
    if (bytes[index] === 0x0d && bytes[index + 1] === 0x0a) continue;
    normalized[length++] = bytes[index];
  }
  return normalized.subarray(0, length);
}

function differsOnlyByCRLF(actual, committed) {
  return !actual.equals(committed)
    && normalizeCRLF(actual).equals(normalizeCRLF(committed));
}

function assertGitlinkCheckout({ checkout, relativePath }) {
  const normalized = String(relativePath || '').replaceAll('\\', '/');
  if (!normalized || path.isAbsolute(normalized)
      || normalized.split('/').some(part => !part || part === '.' || part === '..')
      || !/^[A-Za-z0-9._/-]+$/.test(normalized)) {
    throw new Error(`unsafe release submodule path: ${relativePath || '<unset>'}`);
  }
  const treeEntry = gitOutput(checkout, ['ls-tree', 'HEAD', '--', normalized]);
  const match = /^160000 commit ([0-9a-f]{40})\t(.+)$/.exec(treeEntry);
  if (!match || match[2] !== normalized) {
    throw new Error(`release dependency is not an exact gitlink at ${normalized}`);
  }
  const submodule = path.join(checkout, ...normalized.split('/'));
  const actual = gitOutput(submodule, ['rev-parse', 'HEAD']).toLowerCase();
  const expected = match[1].toLowerCase();
  if (actual !== expected) {
    throw new Error(`release submodule ${normalized} resolved ${actual}, expected ${expected}`);
  }
  return { path: normalized, commit: expected, checkout: path.resolve(submodule) };
}

function assertTrackedFileBlob({ checkout, relativePath, label }) {
  const normalized = String(relativePath || '').replaceAll('\\', '/');
  if (!normalized || path.isAbsolute(normalized)
      || normalized.split('/').some(part => !part || part === '.' || part === '..')
      || !/^[A-Za-z0-9._/-]+$/.test(normalized)) {
    throw new Error(`unsafe tracked release file path: ${relativePath || '<unset>'}`);
  }
  const treeEntry = gitOutput(checkout, ['ls-tree', 'HEAD', '--', normalized]);
  const match = /^(100644|100755) blob ([0-9a-f]{40})\t(.+)$/.exec(treeEntry);
  if (!match || match[3] !== normalized) {
    throw new Error(`${label} is not a tracked regular file at ${normalized}`);
  }
  const expected = match[2].toLowerCase();
  const worktreePath = path.join(checkout, ...normalized.split('/'));
  const worktreeSize = fs.statSync(worktreePath).size;
  const committed = gitOutput(checkout, ['cat-file', 'blob', expected], {
    encoding: null,
  });
  const pointer = parseGitLFSPointer(committed);
  if (pointer) {
    if (pointer.size !== worktreeSize || pointer.sha256 !== hashFile(worktreePath)) {
      throw new Error(`${label} Git LFS object does not match HEAD`);
    }
    return worktreePath;
  }
  const actual = rawGitBlobOid(worktreePath, worktreeSize);
  if (actual !== expected) {
    const worktree = fs.readFileSync(worktreePath);
    if (!differsOnlyByCRLF(worktree, committed)) {
      throw new Error(`${label} raw worktree bytes do not match HEAD`);
    }
  }
  return worktreePath;
}

function assertModuleCheckout({ checkout, module: declaredModule, modulePath = declaredModule, version, ref, commit }) {
  const goMod = fs.readFileSync(path.join(checkout, 'go.mod'), 'utf8');
  const moduleMatch = /^\s*module\s+(\S+)\s*$/m.exec(goMod);
  if (!moduleMatch || moduleMatch[1] !== modulePath) {
    throw new Error(`release checkout module mismatch: expected ${modulePath}`);
  }
  if (!/^[0-9a-f]{40}$/.test(commit || '')
      || (ref !== `v${version}` && !/^[0-9a-f]{40}$/.test(ref || ''))) {
    throw new Error(`invalid ${modulePath} release ref/commit attestation`);
  }
  const actualCommit = gitOutput(checkout, ['rev-parse', 'HEAD']).toLowerCase();
  if (actualCommit !== commit.toLowerCase()) {
    throw new Error(`${modulePath} checkout is not exact ref ${ref} at ${commit}`);
  }
  if (/^[0-9a-f]{40}$/.test(ref || '')) {
    if (ref.toLowerCase() !== actualCommit) throw new Error(`${modulePath} checkout does not match pinned commit ${ref}`);
  } else {
    const taggedCommit = gitOutput(checkout, ['rev-parse', `${ref}^{commit}`]).toLowerCase();
    if (taggedCommit !== actualCommit) throw new Error(`${modulePath} checkout does not match tag ${ref}`);
  }
  return { module: modulePath, version, ref, commit: actualCommit, checkout: path.resolve(checkout) };
}

function selectReleaseDependencySource(appRoot, { allowSiblingFallback = false } = {}) {
  const contractPath = path.join(releaseDependencyRoot(appRoot), 'release-contract.json');
  if (fs.existsSync(contractPath)) return { kind: 'prepared', contractPath };
  if (!allowSiblingFallback) {
    throw new Error(
      'publishing requires prepared .release-deps/release-contract.json; run scripts/ci-prepare-release-dependencies.js',
    );
  }
  return { kind: 'sibling', contractPath };
}

function assertPreparedCheckoutPath({ dependencyRoot, checkout, name }) {
  const expected = path.join(dependencyRoot, name);
  if (path.resolve(checkout || '') !== path.resolve(expected)) {
    throw new Error(`${name} prepared checkout must be ${path.resolve(expected)}`);
  }
}

function assertPreparedBonsaiPath(actual, expected, label) {
  if (path.resolve(actual || '') !== path.resolve(expected)) {
    throw new Error(`${label} must be ${path.resolve(expected)}`);
  }
  return path.resolve(expected);
}

function assertBonsaiGitCheckout(bonsai) {
  const actualCommit = resolveGitBonsaiCommit(bonsai.checkout);
  if (actualCommit !== bonsai.commit) {
    throw new Error(`Bonsai checkout resolved ${actualCommit}, expected ${bonsai.commit}`);
  }
  assertCleanCheckout({ checkout: bonsai.checkout, label: 'Bonsai' });
}

function verifyPreparedBonsaiDist(bonsai) {
  if (!bonsai || typeof bonsai !== 'object') {
    throw new Error('prepared release contract is missing Bonsai provenance');
  }
  const commit = assertCommit(bonsai.commit);
  if (assertCommit(bonsai.ref, 'Bonsai release ref') !== commit) {
    throw new Error('Bonsai release ref must equal its exact source commit');
  }
  const manifestSha256 = String(bonsai.manifest_sha256 || '').toLowerCase();
  if (!/^[0-9a-f]{64}$/.test(manifestSha256)) {
    throw new Error('prepared Bonsai manifest_sha256 must be an exact SHA-256');
  }
  const manifest = readBonsaiDistManifest(bonsai.manifest, {
    expectedSha256: manifestSha256,
    expectedCommit: commit,
  });
  const dist = verifyBonsaiDist(bonsai.dist, manifest.manifest);
  if (bonsai.mode === 'git') {
    assertBonsaiGitCheckout({ ...bonsai, commit });
    const gitDist = assertGitBonsaiDistProvenance({
      checkout: bonsai.checkout,
      distSubdir: bonsai.dist_subdir,
      manifest: manifest.manifest,
    });
    if (path.resolve(gitDist) !== path.resolve(dist)) {
      throw new Error('Bonsai Git dist path does not match its verified checkout');
    }
  } else if (bonsai.mode !== 'artifact') {
    throw new Error(`unsupported prepared Bonsai provenance mode: ${bonsai.mode || '<unset>'}`);
  }
  return dist;
}

function assertPreparedBonsai({ dependencyRoot, identity }) {
  if (!identity || typeof identity !== 'object' || Array.isArray(identity)) {
    throw new Error('prepared release contract is missing Bonsai provenance');
  }
  const expectedKeys = [
    'checkout', 'commit', 'dist', 'dist_subdir', 'manifest',
    'manifest_sha256', 'mode', 'ref',
  ];
  if (Object.keys(identity).sort().join(',') !== expectedKeys.sort().join(',')) {
    throw new Error('prepared Bonsai release contract has unexpected fields');
  }
  const manifest = assertPreparedBonsaiPath(
    identity.manifest,
    path.join(dependencyRoot, 'bonsai-dist-manifest.json'),
    'prepared Bonsai manifest',
  );
  const common = { ...identity, manifest };
  if (identity.mode === 'git') {
    const checkout = assertPreparedBonsaiPath(
      identity.checkout,
      path.join(dependencyRoot, 'bonsai'),
      'prepared Bonsai checkout',
    );
    const subdir = String(identity.dist_subdir || '').replaceAll('\\', '/');
    if (!subdir || path.isAbsolute(subdir)
        || subdir.split('/').some(part => !part || part === '.' || part === '..')
        || !/^[A-Za-z0-9._/-]+$/.test(subdir)) {
      throw new Error('prepared Bonsai Git dist subdirectory is unsafe');
    }
    const dist = assertPreparedBonsaiPath(
      identity.dist,
      path.join(checkout, ...subdir.split('/')),
      'prepared Bonsai dist',
    );
    const normalized = { ...common, checkout, dist, dist_subdir: subdir };
    verifyPreparedBonsaiDist(normalized);
    return normalized;
  }
  if (identity.mode === 'artifact') {
    if (identity.checkout !== '' || identity.dist_subdir !== '') {
      throw new Error('prepared Bonsai artifact must not claim a mutable checkout');
    }
    const artifactRoot = path.join(dependencyRoot, 'bonsai-artifact');
    const dist = assertPreparedBonsaiPath(
      identity.dist,
      path.join(artifactRoot, 'dist'),
      'prepared Bonsai artifact dist',
    );
    const entries = fs.existsSync(artifactRoot)
      ? fs.readdirSync(artifactRoot).sort()
      : [];
    if (entries.length !== 1 || entries[0] !== 'dist') {
      throw new Error('prepared Bonsai artifact contains unexpected entries');
    }
    const normalized = { ...common, checkout: '', dist, dist_subdir: '' };
    verifyPreparedBonsaiDist(normalized);
    return normalized;
  }
  throw new Error(`unsupported prepared Bonsai provenance mode: ${identity.mode || '<unset>'}`);
}

function loadReleaseDependencyIdentity(
  appRoot,
  { allowSiblingFallback = false } = {},
) {
  const source = selectReleaseDependencySource(appRoot, { allowSiblingFallback });
  const dexusVersion = pinnedModuleVersion(appRoot, 'github.com/quardexus/dexus');
  const agentkitVersion = pinnedModuleVersion(appRoot, 'github.com/quardexus/agentkit');
  const dependencyRoot = releaseDependencyRoot(appRoot);
  const { contractPath } = source;
  let contract;
  let bonsai;
  if (source.kind === 'prepared') {
    contract = JSON.parse(fs.readFileSync(contractPath, 'utf8'));
    if (contract.contract_version !== DEPENDENCY_CONTRACT_VERSION) {
      throw new Error('invalid release dependency contract version');
    }
    assertPreparedCheckoutPath({ dependencyRoot, checkout: contract.dexus?.checkout, name: 'dexus' });
    assertPreparedCheckoutPath({ dependencyRoot, checkout: contract.agentkit?.checkout, name: 'agentkit' });
    bonsai = assertPreparedBonsai({ dependencyRoot, identity: contract.bonsai });
  } else {
    contract = {
      contract_version: DEPENDENCY_CONTRACT_VERSION,
      dexus: {
        module: 'github.com/quardexus/dexus',
        version: dexusVersion,
        ref: DEFAULT_DEXUS_RELEASE_COMMIT,
        commit: gitOutput(path.resolve(appRoot, '..', 'dexus'), ['rev-parse', 'HEAD']),
        checkout: path.resolve(appRoot, '..', 'dexus'),
      },
      agentkit: {
        module: 'github.com/quardexus/agentkit',
        version: agentkitVersion,
        ref: DEFAULT_AGENTKIT_RELEASE_COMMIT,
        commit: gitOutput(path.resolve(appRoot, '..', '..', 'agentkit'), ['rev-parse', 'HEAD']),
        checkout: path.resolve(appRoot, '..', '..', 'agentkit'),
      },
    };
  }
  const dexus = assertModuleCheckout({
    ...contract.dexus,
    modulePath: 'github.com/quardexus/dexus',
    version: dexusVersion,
  });
  const agentkit = assertModuleCheckout({
    ...contract.agentkit,
    modulePath: 'github.com/quardexus/agentkit',
    version: agentkitVersion,
  });
  if (source.kind === 'prepared') {
    assertCleanCheckout({ checkout: dexus.checkout, label: 'Dexus' });
    assertCleanCheckout({ checkout: agentkit.checkout, label: 'AgentKit' });
  }
  return {
    dexus,
    agentkit,
    bonsai,
    prepared: source.kind === 'prepared',
  };
}

module.exports = {
  DEFAULT_DEXUS_RELEASE_COMMIT,
  DEFAULT_AGENTKIT_RELEASE_COMMIT,
  DEPENDENCY_CONTRACT_VERSION,
  FORMAL_RELEASE_DEPENDENCY_FLAG,
  assertCleanCheckout,
  assertGitlinkCheckout,
  assertModuleCheckout,
  assertPreparedReleaseGoWork,
  assertTrackedFileBlob,
  loadReleaseDependencyIdentity,
  pinnedModuleVersion,
  preparedReleaseGoWorkModules,
  releaseDependencyRoot,
  releaseDependencyPolicy,
  resolveReleaseGoWork,
  selectReleaseDependencySource,
  verifyPreparedBonsaiDist,
};
