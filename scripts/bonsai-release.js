const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const BONSAI_DIST_MANIFEST_VERSION = 'quardexus.bonsai-dist.v1';
const MIN_BONSAI_WASM_BYTES = 1 << 20;
const SHA256_RE = /^[0-9a-f]{64}$/;
const COMMIT_RE = /^[0-9a-f]{40}$/;
const WASM_V1_HEADER = Buffer.from([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);

function compareNames(left, right) {
  return left < right ? -1 : left > right ? 1 : 0;
}

function assertCommit(value, label = 'Bonsai source commit') {
  const commit = String(value || '').toLowerCase();
  if (!COMMIT_RE.test(commit)) throw new Error(`${label} must be an exact 40-character commit`);
  return commit;
}

function assertRelativePath(value) {
  const relative = String(value || '').replaceAll('\\', '/');
  if (!relative || path.posix.isAbsolute(relative)
      || relative.split('/').some(part => !part || part === '.' || part === '..')
      || !/^[A-Za-z0-9._/-]+$/.test(relative)) {
    throw new Error(`invalid Bonsai dist path: ${value || '<unset>'}`);
  }
  return relative;
}

function hashFile(filePath) {
  const hash = crypto.createHash('sha256');
  const buffer = Buffer.allocUnsafe(1 << 20);
  const fd = fs.openSync(filePath, 'r');
  try {
    for (;;) {
      const count = fs.readSync(fd, buffer, 0, buffer.length, null);
      if (count === 0) break;
      hash.update(buffer.subarray(0, count));
    }
  } finally {
    fs.closeSync(fd);
  }
  return hash.digest('hex');
}

function rawGitBlobOid(filePath, size) {
  const hash = crypto.createHash('sha1');
  hash.update(`blob ${size}\0`, 'utf8');
  const buffer = Buffer.allocUnsafe(1 << 20);
  const fd = fs.openSync(filePath, 'r');
  try {
    for (;;) {
      const count = fs.readSync(fd, buffer, 0, buffer.length, null);
      if (count === 0) break;
      hash.update(buffer.subarray(0, count));
    }
  } finally {
    fs.closeSync(fd);
  }
  return hash.digest('hex');
}

function looksLikeLFSPointer(filePath) {
  const prefix = Buffer.alloc(128);
  const fd = fs.openSync(filePath, 'r');
  let count;
  try {
    count = fs.readSync(fd, prefix, 0, prefix.length, 0);
  } finally {
    fs.closeSync(fd);
  }
  const content = prefix.subarray(0, count).toString('utf8').replaceAll('\r\n', '\n');
  return content.startsWith('version https://git-lfs.github.com/spec/v1\n');
}

function validateWasm(distPath, entries) {
  const wasm = entries.find(entry => entry.path === 'wasm/wllama.wasm');
  if (!wasm) throw new Error('Bonsai dist is missing wasm/wllama.wasm');
  if (wasm.size < MIN_BONSAI_WASM_BYTES) {
    throw new Error(`Bonsai wllama.wasm is too small (${wasm.size} bytes); Git LFS content was not materialized`);
  }
  const fd = fs.openSync(path.join(distPath, 'wasm', 'wllama.wasm'), 'r');
  const header = Buffer.alloc(WASM_V1_HEADER.length);
  try {
    if (fs.readSync(fd, header, 0, header.length, 0) !== header.length
        || !header.equals(WASM_V1_HEADER)) {
      throw new Error('Bonsai wllama.wasm does not contain a WebAssembly v1 binary');
    }
  } finally {
    fs.closeSync(fd);
  }
}

function scanBonsaiDist(distPath) {
  const root = path.resolve(distPath || '');
  if (!fs.existsSync(root) || fs.lstatSync(root).isSymbolicLink()
      || !fs.lstatSync(root).isDirectory()) {
    throw new Error(`Bonsai dist is missing or is not a directory: ${root}`);
  }
  const files = [];
  const walk = (directory, prefix) => {
    const entries = fs.readdirSync(directory, { withFileTypes: true })
      .sort((left, right) => compareNames(left.name, right.name));
    for (const entry of entries) {
      const relative = assertRelativePath(prefix ? `${prefix}/${entry.name}` : entry.name);
      const absolute = path.join(directory, entry.name);
      if (entry.isSymbolicLink()) throw new Error(`Bonsai dist contains a symbolic link: ${relative}`);
      if (entry.isDirectory()) {
        walk(absolute, relative);
        continue;
      }
      if (!entry.isFile()) throw new Error(`Bonsai dist contains a non-file entry: ${relative}`);
      const size = fs.statSync(absolute).size;
      if (looksLikeLFSPointer(absolute)) {
        throw new Error(`Bonsai dist contains an unresolved Git LFS pointer: ${relative}`);
      }
      files.push({ path: relative, size, sha256: hashFile(absolute) });
    }
  };
  walk(root, '');
  if (files.length === 0) throw new Error('Bonsai dist is empty');
  files.sort((left, right) => compareNames(left.path, right.path));
  validateWasm(root, files);
  return { root, files };
}

function serializeBonsaiDistManifest(manifest) {
  return Buffer.from(`${JSON.stringify(manifest, null, 2)}\n`, 'utf8');
}

function createBonsaiDistManifest(distPath, commitValue) {
  const commit = assertCommit(commitValue);
  const { root, files } = scanBonsaiDist(distPath);
  const manifest = {
    manifest_version: BONSAI_DIST_MANIFEST_VERSION,
    source_commit: commit,
    files,
  };
  const bytes = serializeBonsaiDistManifest(manifest);
  return {
    distPath: root,
    manifest,
    bytes,
    sha256: crypto.createHash('sha256').update(bytes).digest('hex'),
  };
}

function validateManifestShape(manifest) {
  if (!manifest || typeof manifest !== 'object' || Array.isArray(manifest)) {
    throw new Error('Bonsai dist manifest must be an object');
  }
  const keys = Object.keys(manifest).sort(compareNames);
  if (keys.join(',') !== 'files,manifest_version,source_commit') {
    throw new Error('Bonsai dist manifest has unexpected fields');
  }
  if (manifest.manifest_version !== BONSAI_DIST_MANIFEST_VERSION) {
    throw new Error('invalid Bonsai dist manifest version');
  }
  const commit = assertCommit(manifest.source_commit, 'Bonsai dist manifest source_commit');
  if (!Array.isArray(manifest.files) || manifest.files.length === 0) {
    throw new Error('Bonsai dist manifest files must be a non-empty array');
  }
  let previous = '';
  const portablePaths = new Set();
  const files = manifest.files.map(entry => {
    if (!entry || typeof entry !== 'object' || Array.isArray(entry)
        || Object.keys(entry).sort(compareNames).join(',') !== 'path,sha256,size') {
      throw new Error('Bonsai dist manifest file has unexpected fields');
    }
    const relative = assertRelativePath(entry.path);
    if (previous && compareNames(previous, relative) >= 0) {
      throw new Error('Bonsai dist manifest files are not strictly sorted');
    }
    const portablePath = relative.toLowerCase();
    if (portablePaths.has(portablePath)) {
      throw new Error(`Bonsai dist manifest has a case-insensitive path collision: ${relative}`);
    }
    portablePaths.add(portablePath);
    previous = relative;
    const size = Number(entry.size);
    const sha256 = String(entry.sha256 || '').toLowerCase();
    if (!Number.isSafeInteger(size) || size < 0 || !SHA256_RE.test(sha256)) {
      throw new Error(`invalid Bonsai dist manifest identity for ${relative}`);
    }
    return { path: relative, size, sha256 };
  });
  return {
    manifest_version: BONSAI_DIST_MANIFEST_VERSION,
    source_commit: commit,
    files,
  };
}

function readBonsaiDistManifest(manifestPath, { expectedSha256, expectedCommit } = {}) {
  const resolved = path.resolve(manifestPath || '');
  if (!fs.existsSync(resolved) || fs.lstatSync(resolved).isSymbolicLink()
      || !fs.lstatSync(resolved).isFile()) {
    throw new Error(`Bonsai dist manifest is missing: ${resolved}`);
  }
  const bytes = fs.readFileSync(resolved);
  const sha256 = crypto.createHash('sha256').update(bytes).digest('hex');
  if (expectedSha256 && (!SHA256_RE.test(String(expectedSha256).toLowerCase())
      || sha256 !== String(expectedSha256).toLowerCase())) {
    throw new Error(`Bonsai dist manifest SHA-256 mismatch: ${sha256}`);
  }
  let parsed;
  try {
    parsed = JSON.parse(bytes.toString('utf8'));
  } catch (error) {
    throw new Error(`invalid Bonsai dist manifest JSON: ${error.message}`);
  }
  const manifest = validateManifestShape(parsed);
  const canonical = serializeBonsaiDistManifest(manifest);
  if (!bytes.equals(canonical)) throw new Error('Bonsai dist manifest is not in canonical deterministic form');
  if (expectedCommit && manifest.source_commit !== assertCommit(expectedCommit)) {
    throw new Error('Bonsai dist manifest source commit mismatch');
  }
  return { path: resolved, manifest, bytes, sha256 };
}

function verifyBonsaiDist(distPath, manifest) {
  const expected = validateManifestShape(manifest);
  const { root, files } = scanBonsaiDist(distPath);
  if (files.length !== expected.files.length) {
    throw new Error(`Bonsai dist file set mismatch: expected ${expected.files.length}, got ${files.length}`);
  }
  for (let index = 0; index < expected.files.length; index++) {
    const wanted = expected.files[index];
    const actual = files[index];
    if (actual.path !== wanted.path || actual.size !== wanted.size || actual.sha256 !== wanted.sha256) {
      throw new Error(`Bonsai dist file identity mismatch: ${wanted.path}`);
    }
  }
  return root;
}

function copyBonsaiDist(sourcePath, destinationPath, manifest) {
  const normalized = validateManifestShape(manifest);
  const source = verifyBonsaiDist(sourcePath, normalized);
  const destination = path.resolve(destinationPath);
  fs.rmSync(destination, { recursive: true, force: true });
  for (const entry of normalized.files) {
    const target = path.join(destination, ...entry.path.split('/'));
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.copyFileSync(path.join(source, ...entry.path.split('/')), target);
  }
  verifyBonsaiDist(destination, normalized);
  return destination;
}

function parseGitLFSPointer(content) {
  const text = (Buffer.isBuffer(content) ? content.toString('utf8') : String(content || ''))
    .replaceAll('\r\n', '\n');
  if (!text.startsWith('version https://git-lfs.github.com/spec/v1\n')) return null;
  const match = /^version https:\/\/git-lfs\.github\.com\/spec\/v1\noid sha256:([0-9a-f]{64})\nsize (\d+)\n?$/.exec(text);
  const size = Number(match?.[2]);
  if (!match || !Number.isSafeInteger(size) || size < 0) {
    throw new Error('invalid Git LFS pointer in Bonsai source');
  }
  return { sha256: match[1], size };
}

function sanitizedGitEnv() {
  const env = { ...process.env };
  for (const key of Object.keys(env)) {
    if (key.toUpperCase().startsWith('GIT_')) delete env[key];
  }
  delete env.UPDATE_SIGNING_KEY;
  delete env.AUTHOR_SIGNING_KEY;
  env.GIT_CONFIG_NOSYSTEM = '1';
  env.GIT_CONFIG_GLOBAL = process.platform === 'win32' ? 'NUL' : '/dev/null';
  env.GIT_NO_REPLACE_OBJECTS = '1';
  env.GIT_OPTIONAL_LOCKS = '0';
  env.GIT_TERMINAL_PROMPT = '0';
  env.LC_ALL = 'C';
  return env;
}

function runGit(checkout, args, { encoding = 'utf8' } = {}) {
  const result = spawnSync('git', [
    '-c', 'core.fsmonitor=false',
    '-c', 'core.untrackedCache=false',
    '-C', checkout,
    ...args,
  ], {
    encoding,
    env: sanitizedGitEnv(),
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  if (result.error) throw result.error;
  if (result.status !== 0) {
    const stderr = Buffer.isBuffer(result.stderr)
      ? result.stderr.toString('utf8')
      : result.stderr;
    throw new Error(`cannot verify Bonsai Git provenance: ${stderr?.trim() || `git exited ${result.status || 1}`}`);
  }
  return result.stdout;
}

function assertGitBonsaiDistProvenance({ checkout, distSubdir, manifest }) {
  const normalized = validateManifestShape(manifest);
  const head = resolveGitBonsaiCommit(checkout);
  if (normalized.source_commit !== head) {
    throw new Error(`Bonsai dist manifest commit ${normalized.source_commit} does not match HEAD ${head}`);
  }
  const subdir = assertRelativePath(distSubdir);
  const tree = runGit(checkout, ['ls-tree', '-r', '-z', 'HEAD', '--', subdir], {
    encoding: null,
  });
  const prefix = `${subdir}/`;
  const entries = tree.toString('utf8').split('\0').filter(Boolean).map(record => {
    const match = /^(100644|100755) blob ([0-9a-f]{40})\t(.+)$/.exec(record);
    if (!match || !match[3].startsWith(prefix)) {
      throw new Error(`Bonsai dist contains a non-regular or unexpected Git entry: ${record}`);
    }
    return {
      path: assertRelativePath(match[3].slice(prefix.length)),
      gitPath: match[3],
      blob: match[2],
    };
  }).sort((left, right) => compareNames(left.path, right.path));
  if (entries.length !== normalized.files.length) {
    throw new Error(`Bonsai Git dist file set mismatch: expected ${normalized.files.length}, got ${entries.length}`);
  }
  for (let index = 0; index < normalized.files.length; index++) {
    const expected = normalized.files[index];
    const entry = entries[index];
    if (entry.path !== expected.path) {
      throw new Error(`Bonsai Git dist file set mismatch: expected ${expected.path}, got ${entry.path}`);
    }
    const blobSize = Number(runGit(checkout, ['cat-file', '-s', entry.blob]).trim());
    if (!Number.isSafeInteger(blobSize) || blobSize < 0) {
      throw new Error(`invalid Bonsai Git blob size for ${entry.gitPath}`);
    }
    let pointer = null;
    if (blobSize <= 1024) {
      pointer = parseGitLFSPointer(runGit(checkout, ['cat-file', 'blob', entry.blob], {
        encoding: null,
      }));
    }
    const worktreePath = path.join(
      checkout,
      ...subdir.split('/'),
      ...expected.path.split('/'),
    );
    const worktreeSize = fs.statSync(worktreePath).size;
    if (pointer) {
      const worktreeSha256 = hashFile(worktreePath);
      if (pointer.size !== worktreeSize || pointer.sha256 !== worktreeSha256) {
        throw new Error(`Bonsai Git LFS object does not match worktree bytes: ${expected.path}`);
      }
      if (worktreeSize !== expected.size || worktreeSha256 !== expected.sha256) {
        throw new Error(`Bonsai Git LFS object identity mismatch: ${expected.path}`);
      }
      continue;
    }
    if (worktreeSize !== expected.size) {
      throw new Error(`Bonsai raw worktree size does not match its manifest: ${expected.path}`);
    }
    const actualBlob = rawGitBlobOid(worktreePath, worktreeSize);
    if (actualBlob !== entry.blob) {
      throw new Error(`Bonsai raw worktree bytes do not match HEAD: ${expected.path}`);
    }
  }
  return path.resolve(checkout, ...subdir.split('/'));
}

function resolveGitBonsaiCommit(checkout) {
  const commit = runGit(checkout, ['rev-parse', '--verify', 'HEAD^{commit}'])
    .trim()
    .toLowerCase();
  return assertCommit(commit, 'Bonsai checkout HEAD');
}

module.exports = {
  BONSAI_DIST_MANIFEST_VERSION,
  MIN_BONSAI_WASM_BYTES,
  assertGitBonsaiDistProvenance,
  assertCommit,
  copyBonsaiDist,
  createBonsaiDistManifest,
  hashFile,
  parseGitLFSPointer,
  rawGitBlobOid,
  readBonsaiDistManifest,
  resolveGitBonsaiCommit,
  sanitizedGitEnv,
  serializeBonsaiDistManifest,
  verifyBonsaiDist,
};
