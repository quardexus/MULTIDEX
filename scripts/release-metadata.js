const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');

const RELEASE_VERSION_RE = /^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$/;
const RELEASE_PRODUCT_RE = /^[A-Za-z0-9._-]+$/;
const RELEASE_STAGING_NONCE_RE = /^[A-Za-z0-9._-]+$/;

function requireUpdateContract(updateContract) {
  if (!updateContract || typeof updateContract !== 'object'
      || typeof updateContract.SIGNATURE_VERSION !== 'string'
      || typeof updateContract.compareVersions !== 'function'
      || typeof updateContract.verifyManifest !== 'function') {
    throw new Error('verified Dexus update contract is required');
  }
  return updateContract;
}

// The Dexus checkout beside app/ in the multidex workspace (go.work).
const DEFAULT_DEXUS_VERSION_FILE = path.resolve(
  __dirname,
  '..',
  '..',
  'dexus',
  'version.json',
);

function readDexusReleaseVersion(versionFile = DEFAULT_DEXUS_VERSION_FILE) {
  let metadata;
  try {
    metadata = JSON.parse(fs.readFileSync(versionFile, 'utf8'));
  } catch (error) {
    throw new Error(`cannot read Dexus release metadata at ${versionFile}: ${error.message}`);
  }

  const version = String(metadata.version || '').trim();
  if (!/^\d+\.\d+\.\d+$/.test(version)) {
    throw new Error(`invalid Dexus release version in ${versionFile}`);
  }
  return version;
}

function assertDexusModuleVersionParity(goModFile, versionFile) {
  let source;
  try {
    source = fs.readFileSync(goModFile, 'utf8');
  } catch (error) {
    throw new Error(`cannot read Multidex module metadata at ${goModFile}: ${error.message}`);
  }
  const match = source.match(/github\.com\/quardexus\/dexus\s+v(\d+\.\d+\.\d+)/);
  if (!match) {
    throw new Error(`cannot find the Dexus dependency version in ${goModFile}`);
  }
  const moduleVersion = match[1];
  if (versionFile === null) {
    return moduleVersion;
  }
  const targetVersionFile = versionFile || DEFAULT_DEXUS_VERSION_FILE;
  if (!versionFile && !fs.existsSync(targetVersionFile)) {
    return moduleVersion;
  }
  const releaseVersion = readDexusReleaseVersion(targetVersionFile);
  if (moduleVersion !== releaseVersion) {
    throw new Error(
      `Dexus version mismatch: go.mod ${moduleVersion}, release ${releaseVersion} in ${targetVersionFile}`,
    );
  }
  return releaseVersion;
}

function dexusVersionLdflag(version) {
  if (!/^\d+\.\d+\.\d+$/.test(version)) {
    throw new Error('invalid Dexus version for ldflags');
  }
  return `-X github.com/quardexus/dexus/internal/version.buildVersion=${version}`;
}

// The Multidex shell version enters the binary at link time, so a release
// never rewrites the tracked internal/config/version.go.
// -X sets only a string variable and silently ignores a constant: anything
// but `var AppVersion = "x.y.z"` fails closed.
const APP_VERSION_SYMBOL = 'github.com/quardexus/multidex/internal/config.AppVersion';
function appVersionLdflag(versionFile, version) {
  if (!/^\d+\.\d+\.\d+$/.test(String(version))) {
    throw new Error('invalid Multidex version for ldflags');
  }
  let source;
  try {
    source = fs.readFileSync(versionFile, 'utf8');
  } catch (error) {
    throw new Error(`cannot read the Multidex version declaration at ${versionFile}: ${error.message}`);
  }
  if (!/^var AppVersion = "\d+\.\d+\.\d+"\s*$/m.test(source)) {
    throw new Error(`${versionFile} must declare var AppVersion = "x.y.z"; -ldflags -X cannot set a constant`);
  }
  return `-X ${APP_VERSION_SYMBOL}=${version}`;
}

function readGoModuleVersion(versionFile) {
  let source;
  try {
    source = fs.readFileSync(versionFile, 'utf8');
  } catch (error) {
    throw new Error(`cannot read module version at ${versionFile}: ${error.message}`);
  }
  const match = source.match(/(?:const|var)\s+Version\s*=\s*"([^"]+)"/);
  const version = match ? match[1].trim() : '';
  if (!/^\d+\.\d+\.\d+$/.test(version)) {
    throw new Error(`invalid module version in ${versionFile}`);
  }
  return version;
}

function readManifestVersion(manifestFile) {
  let manifest;
  try {
    manifest = JSON.parse(fs.readFileSync(manifestFile, 'utf8'));
  } catch (error) {
    throw new Error(`cannot read module manifest at ${manifestFile}: ${error.message}`);
  }
  const version = String(manifest.version || '').trim();
  if (!/^\d+\.\d+\.\d+$/.test(version)) {
    throw new Error(`invalid module version in ${manifestFile}`);
  }
  return version;
}

function assertModuleVersionParity(versionFile, manifestFile) {
  const runtimeVersion = readGoModuleVersion(versionFile);
  const manifestVersion = readManifestVersion(manifestFile);
  if (runtimeVersion !== manifestVersion) {
    throw new Error(
      `module version mismatch: runtime ${runtimeVersion} in ${versionFile}, manifest ${manifestVersion} in ${manifestFile}`,
    );
  }
  return runtimeVersion;
}

function assertReleaseCoordinates(product, version) {
  if (!RELEASE_PRODUCT_RE.test(String(product || ''))) {
    throw new Error(`invalid release product: ${product}`);
  }
  if (!RELEASE_VERSION_RE.test(String(version || ''))) {
    throw new Error(`invalid release version: ${version}`);
  }
}

function fileSha256(file) {
  const hash = crypto.createHash('sha256');
  const chunk = Buffer.alloc(1024 * 1024);
  const fd = fs.openSync(file, 'r');
  try {
    let count;
    while ((count = fs.readSync(fd, chunk, 0, chunk.length, null))) hash.update(chunk.subarray(0, count));
  } finally { fs.closeSync(fd); }
  return hash.digest('hex');
}

// File name -> SHA-256 of a flat release directory, in name order.
function releaseDirectoryDigests(directory) {
  const digests = {};
  for (const name of fs.readdirSync(directory).sort()) {
    const file = path.join(directory, name);
    if (!fs.lstatSync(file).isFile()) throw new Error(`release directory holds a non-file entry: ${file}`);
    digests[name] = fileSha256(file);
  }
  return digests;
}

// Commits a staged release with one rename and never touches an existing
// target. A network share can apply the rename and still report an error:
// the release is then ours only when the staging
// directory is gone and the target holds exactly the staged bytes.
function commitReleaseDirectory({ stagingDir, targetDir, label, rename = fs.renameSync, log = () => {} }) {
  if (fs.existsSync(targetDir)) throw new Error(`release ${label} already exists and is immutable`);
  const staged = JSON.stringify(releaseDirectoryDigests(stagingDir));
  try {
    rename(stagingDir, targetDir);
    return { recovered: false };
  } catch (error) {
    if (!fs.existsSync(targetDir)) throw error;
    let landed = false;
    if (!fs.existsSync(stagingDir)) {
      try { landed = JSON.stringify(releaseDirectoryDigests(targetDir)) === staged; } catch { landed = false; }
    }
    if (!landed) throw new Error(`release ${label} already exists and is immutable`);
    log(`rename reported ${error.code || error.message}, but ${label} holds exactly the staged files`);
    return { recovered: true };
  }
}

// Pure path planning keeps the staging directory on the same filesystem and
// beside the final directory, which is required for an atomic directory rename.
function createReleasePublicationPaths(releasesRoot, product, version, nonce) {
  assertReleaseCoordinates(product, version);
  const safeNonce = String(nonce || '');
  if (!RELEASE_STAGING_NONCE_RE.test(safeNonce)) {
    throw new Error(`invalid release staging nonce: ${nonce}`);
  }

  const productRoot = path.join(releasesRoot, product);
  const targetDir = path.join(productRoot, version);
  const stagingDir = path.join(productRoot, `.${version}.staging-${safeNonce}`);
  return { productRoot, targetDir, stagingDir };
}

// Validate the exact bytes and detached sidecars before a staged release is
// made visible. This helper is deliberately side-effect-free so release wiring
// can be regression-tested without creating or publishing artifacts.
function assertReleaseArtifactMetadata({
  manifest,
  product,
  version,
  platform,
  filename,
  url,
  data,
  hashSidecar,
  detachedSignature,
  publicKey,
}, updateContract) {
  const { SIGNATURE_VERSION, verifyManifest } = requireUpdateContract(updateContract);
  assertReleaseCoordinates(product, version);
  if (!RELEASE_PRODUCT_RE.test(String(platform || ''))) {
    throw new Error(`invalid release platform: ${platform}`);
  }
  if (!RELEASE_PRODUCT_RE.test(String(filename || '')) || path.basename(filename) !== filename) {
    throw new Error(`invalid release filename: ${filename}`);
  }
  if (!Buffer.isBuffer(data) || data.length <= 0) {
    throw new Error(`release artifact ${filename} is empty`);
  }
  if (!manifest || typeof manifest !== 'object' || Array.isArray(manifest)) {
    throw new Error(`release manifest for ${filename} is invalid`);
  }

  const sha256 = crypto.createHash('sha256').update(data).digest('hex');
  const expected = {
    signature_version: SIGNATURE_VERSION,
    product,
    version,
    platform,
    filename,
    url,
    size: data.length,
    sha256,
  };
  for (const [field, value] of Object.entries(expected)) {
    if (manifest[field] !== value) {
      throw new Error(`release manifest ${field} mismatch for ${filename}`);
    }
  }

  const expectedHashSidecar = `${sha256}  ${filename}`;
  if (String(hashSidecar || '').trim() !== expectedHashSidecar) {
    throw new Error(`release hash sidecar mismatch for ${filename}`);
  }
  const signature = String(detachedSignature || '').trim();
  if (!signature || manifest.signature !== signature) {
    throw new Error(`release signature sidecar mismatch for ${filename}`);
  }
  let signatureValid = false;
  try {
    signatureValid = verifyManifest(manifest, publicKey);
  } catch (_) {
    signatureValid = false;
  }
  if (!signatureValid) {
    throw new Error(`release signature verification failed for ${filename}`);
  }
  return sha256;
}

// Published update URLs are immutable. Refuse both an overwrite and a channel
// rollback before a release build mutates version metadata or spends time
// compiling binaries.
function assertNewReleaseVersion(releasesRoot, product, version, updateContract) {
  const { compareVersions } = requireUpdateContract(updateContract);
  assertReleaseCoordinates(product, version);

  const productRoot = path.join(releasesRoot, product);
  const target = path.join(productRoot, version);
  if (fs.existsSync(target)) {
    throw new Error(`release ${product}/${version} already exists and is immutable`);
  }

  let versions = [];
  try {
    versions = fs.readdirSync(productRoot, { withFileTypes: true })
      .filter(entry => entry.isDirectory() && RELEASE_VERSION_RE.test(entry.name))
      .map(entry => entry.name);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
  const latest = versions.sort(compareVersions).at(-1) || '';
  if (latest && compareVersions(version, latest) <= 0) {
    throw new Error(`release ${product}/${version} must be newer than ${latest}`);
  }
  return latest;
}

// A release embeds the public half of the package signing key. Keep the
// assertion in a side-effect-free module so release wiring and override paths
// can be regression-tested without starting a build.
function assertEd25519AuthorKeyPair(privateKey, pinnedPublicKey) {
  if (!privateKey || privateKey.asymmetricKeyType !== 'ed25519') {
    throw new Error('package author signing key must be Ed25519');
  }
  const pinned = String(pinnedPublicKey || '').trim();
  if (!/^[A-Za-z0-9_-]{43}$/.test(pinned)) {
    throw new Error('package author public key must be a base64url Ed25519 key');
  }
  const derived = crypto.createPublicKey(privateKey).export({ format: 'jwk' }).x;
  if (derived !== pinned) {
    throw new Error('package author key mismatch: the embedded public key does not match the package signing private key');
  }
  return derived;
}

module.exports = {
  APP_VERSION_SYMBOL,
  DEFAULT_DEXUS_VERSION_FILE,
  appVersionLdflag,
  assertEd25519AuthorKeyPair,
  assertReleaseArtifactMetadata,
  assertDexusModuleVersionParity,
  assertModuleVersionParity,
  assertNewReleaseVersion,
  commitReleaseDirectory,
  createReleasePublicationPaths,
  dexusVersionLdflag,
  releaseDirectoryDigests,
  readDexusReleaseVersion,
  readGoModuleVersion,
  readManifestVersion,
};
