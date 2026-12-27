const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const { BONSAI_DIST_MANIFEST_VERSION } = require('./bonsai-release');

const LEGACY_BUILD_RECEIPT_VERSION = 'quardexus.release-build.v2';
const BUILD_RECEIPT_VERSION = 'quardexus.release-build.v3';
const SUPPORTED_BUILD_RECEIPT_VERSIONS = new Set([
  LEGACY_BUILD_RECEIPT_VERSION,
  BUILD_RECEIPT_VERSION,
]);
const RELEASE_ARTIFACT_SUFFIXES = Object.freeze([
  '',
  '.sha256',
  '.sig',
  '.update.json',
  '.build.json',
]);
const PRODUCTION_RELEASE_PLATFORMS = Object.freeze([
  'windows-amd64',
  'windows-arm64',
  'linux-amd64',
  'linux-arm64',
  'darwin-amd64',
  'darwin-arm64',
]);
const GOOS_BY_NODE_PLATFORM = Object.freeze({
  win32: 'windows',
  linux: 'linux',
  darwin: 'darwin',
});
const GOARCH_BY_NODE_ARCH = Object.freeze({
  x64: 'amd64',
  arm64: 'arm64',
});

function parseReleasePlatform(value) {
  const match = /^(windows|linux|darwin)-(amd64|arm64)$/.exec(String(value || ''));
  if (!match) {
    throw new Error(`unsupported release platform: ${value}`);
  }
  const [, goos, goarch] = match;
  return {
    goos,
    goarch,
    platform: `${goos}-${goarch}`,
    executableSuffix: goos === 'windows' ? '.exe' : '',
    // Windows intentionally remains IMAGE_SUBSYSTEM_WINDOWS_CUI. That is what
    // makes cmd.exe/PowerShell wait for the same image in --console mode. The
    // embedded consoleAllocationPolicy manifest suppresses Explorer's private
    // console on Windows 11 24H2+, with a guarded runtime fallback for older
    // systems in cmd/app.
    appLdflags: '',
  };
}

function resolveHostReleaseTarget(nodePlatform = process.platform, nodeArch = process.arch) {
  const goos = GOOS_BY_NODE_PLATFORM[nodePlatform];
  const goarch = GOARCH_BY_NODE_ARCH[nodeArch];
  if (!goos || !goarch) {
    throw new Error(`unsupported native release host: ${nodePlatform}-${nodeArch}`);
  }
  return parseReleasePlatform(`${goos}-${goarch}`);
}

function multidexArtifactName(version, target) {
  if (!/^\d+\.\d+\.\d+$/.test(String(version || ''))) {
    throw new Error(`invalid release version: ${version}`);
  }
  const parsed = typeof target === 'string' ? parseReleasePlatform(target) : target;
  if (!parsed || !parsed.platform || !parsed.goos || !parsed.goarch) {
    throw new Error('invalid release target');
  }
  return `multidex-app_${version}_${parsed.goos}_${parsed.goarch}${parsed.executableSuffix}`;
}

function assertNativeExecutable(artifactPath, target) {
  const parsed = typeof target === 'string' ? parseReleasePlatform(target) : target;
  if (!parsed || !parsed.goos || !parsed.goarch) throw new Error('invalid release target');
  const image = fs.readFileSync(artifactPath);

  if (parsed.goos === 'windows') {
    const headers = windowsPEHeaders(image, artifactPath);
    const expectedMachine = parsed.goarch === 'amd64' ? 0x8664 : 0xaa64;
    const machine = image.readUInt16LE(headers.peOffset + 4);
    if (machine !== expectedMachine) {
      throw new Error(`Windows executable architecture mismatch for ${parsed.platform}: PE machine 0x${machine.toString(16)}`);
    }
    return parsed.platform;
  }

  if (parsed.goos === 'linux') {
    if (image.length < 20 || !image.subarray(0, 4).equals(Buffer.from([0x7f, 0x45, 0x4c, 0x46]))) {
      throw new Error(`invalid Linux executable (missing ELF header): ${artifactPath}`);
    }
    if (image[4] !== 2 || image[5] !== 1) {
      throw new Error(`Linux release must be a little-endian ELF64 executable: ${artifactPath}`);
    }
    const expectedMachine = parsed.goarch === 'amd64' ? 62 : 183;
    const machine = image.readUInt16LE(18);
    if (machine !== expectedMachine) {
      throw new Error(`Linux executable architecture mismatch for ${parsed.platform}: ELF machine ${machine}`);
    }
    return parsed.platform;
  }

  if (image.length < 12 || image.readUInt32LE(0) !== 0xfeedfacf) {
    throw new Error(`invalid Darwin executable (expected little-endian Mach-O 64): ${artifactPath}`);
  }
  const expectedCPU = parsed.goarch === 'amd64' ? 0x01000007 : 0x0100000c;
  const cpuType = image.readUInt32LE(4);
  if (cpuType !== expectedCPU) {
    throw new Error(`Darwin executable architecture mismatch for ${parsed.platform}: Mach-O CPU 0x${cpuType.toString(16)}`);
  }
  return parsed.platform;
}

function assertEmbeddedEngineArtifact(artifactPath, engine) {
  if (!engine || engine.embedded !== true) {
    throw new Error(`production Multidex artifact requires an embedded engine identity: ${artifactPath}`);
  }
  const size = Number(engine.bytes);
  const sha256 = String(engine.sha256 || '').toLowerCase();
  if (!Number.isSafeInteger(size) || size <= 0 || !/^[0-9a-f]{64}$/.test(sha256)) {
    throw new Error('invalid built-in engine identity');
  }
  if (!engine.zipPath || !fs.existsSync(engine.zipPath)) {
    throw new Error(`built-in engine payload is unavailable for binary verification: ${engine.zipPath || '<unset>'}`);
  }
  const payload = fs.readFileSync(engine.zipPath);
  const payloadHash = crypto.createHash('sha256').update(payload).digest('hex');
  if (payload.length !== size || payloadHash !== sha256) {
    throw new Error('built-in engine payload changed after its release identity was computed');
  }
  const image = fs.readFileSync(artifactPath);
  if (image.indexOf(payload) < 0) {
    throw new Error(`built-in engine payload is not embedded in ${path.basename(artifactPath)}`);
  }
  return { embedded: true, size, sha256 };
}

function windowsPEHeaders(image, artifactPath) {
  if (image.length < 0x40 || image.readUInt16LE(0) !== 0x5a4d) {
    throw new Error(`invalid Windows executable (missing MZ header): ${artifactPath}`);
  }
  const peOffset = image.readUInt32LE(0x3c);
  const optionalOffset = peOffset + 24;
  if (optionalOffset + 70 > image.length || image.readUInt32LE(peOffset) !== 0x00004550) {
    throw new Error(`invalid Windows executable (missing PE header): ${artifactPath}`);
  }
  const magic = image.readUInt16LE(optionalOffset);
  if (magic !== 0x10b && magic !== 0x20b) {
    throw new Error(`invalid Windows optional header: ${artifactPath}`);
  }
  return {
    image,
    peOffset,
    optionalOffset,
    magic,
    numberOfSections: image.readUInt16LE(peOffset + 6),
    sizeOfOptionalHeader: image.readUInt16LE(peOffset + 20),
  };
}

function windowsPESubsystem(artifactPath) {
  const headers = windowsPEHeaders(fs.readFileSync(artifactPath), artifactPath);
  return headers.image.readUInt16LE(headers.optionalOffset + 68);
}

function assertWindowsCUIExecutable(artifactPath, target) {
  const parsed = typeof target === 'string' ? parseReleasePlatform(target) : target;
  if (!parsed || !parsed.goos) throw new Error('invalid release target');
  if (parsed.goos !== 'windows') return;
  const subsystem = windowsPESubsystem(artifactPath);
  if (subsystem !== 3) {
    throw new Error(`Windows Multidex must use CUI subsystem 3, got ${subsystem}: ${artifactPath}`);
  }
}

function windowsPEResourceTypes(artifactPath) {
  const headers = windowsPEHeaders(fs.readFileSync(artifactPath), artifactPath);
  const { image, optionalOffset, magic, numberOfSections, sizeOfOptionalHeader } = headers;
  const dataDirectoryOffset = optionalOffset + (magic === 0x20b ? 112 : 96);
  const resourceEntryOffset = dataDirectoryOffset + (2 * 8);
  if (resourceEntryOffset + 8 > image.length) {
    throw new Error(`invalid Windows resource directory: ${artifactPath}`);
  }
  const resourceRVA = image.readUInt32LE(resourceEntryOffset);
  const resourceSize = image.readUInt32LE(resourceEntryOffset + 4);
  if (resourceRVA === 0 || resourceSize === 0) return new Set();

  const sectionTableOffset = optionalOffset + sizeOfOptionalHeader;
  let resourceOffset = -1;
  for (let index = 0; index < numberOfSections; index++) {
    const section = sectionTableOffset + (index * 40);
    if (section + 40 > image.length) {
      throw new Error(`invalid Windows section table: ${artifactPath}`);
    }
    const virtualSize = image.readUInt32LE(section + 8);
    const virtualAddress = image.readUInt32LE(section + 12);
    const rawSize = image.readUInt32LE(section + 16);
    const rawOffset = image.readUInt32LE(section + 20);
    const mappedSize = Math.max(virtualSize, rawSize);
    if (resourceRVA >= virtualAddress && resourceRVA < virtualAddress + mappedSize) {
      resourceOffset = rawOffset + (resourceRVA - virtualAddress);
      break;
    }
  }
  if (resourceOffset < 0 || resourceOffset + 16 > image.length) {
    throw new Error(`Windows resource RVA is not mapped by a PE section: ${artifactPath}`);
  }

  const namedEntries = image.readUInt16LE(resourceOffset + 12);
  const idEntries = image.readUInt16LE(resourceOffset + 14);
  const count = namedEntries + idEntries;
  if (count > 4096 || resourceOffset + 16 + (count * 8) > image.length) {
    throw new Error(`invalid Windows resource root: ${artifactPath}`);
  }
  const types = new Set();
  for (let index = 0; index < count; index++) {
    const name = image.readUInt32LE(resourceOffset + 16 + (index * 8));
    if ((name & 0x80000000) === 0) types.add(name & 0xffff);
  }
  return types;
}

function encodedTextPresent(image, value) {
  return image.includes(Buffer.from(value, 'utf8'))
    || image.includes(Buffer.from(value, 'utf16le'));
}

function assertWindowsAppResources(artifactPath, target, { version = '' } = {}) {
  const parsed = typeof target === 'string' ? parseReleasePlatform(target) : target;
  if (!parsed || !parsed.goos) throw new Error('invalid release target');
  if (parsed.goos !== 'windows') return;

  const types = windowsPEResourceTypes(artifactPath);
  const required = new Map([
    [3, 'icon'],
    [14, 'icon group'],
    [16, 'version information'],
    [24, 'application manifest'],
  ]);
  for (const [type, label] of required) {
    if (!types.has(type)) {
      throw new Error(`Windows Multidex is missing ${label} resource (type ${type}): ${artifactPath}`);
    }
  }

  const image = fs.readFileSync(artifactPath);
  for (const value of [
    'OriginalFilename',
    'multidex-app.exe',
    'consoleAllocationPolicy',
    'http://schemas.microsoft.com/SMI/2024/WindowsSettings',
    'detached',
  ]) {
    if (!encodedTextPresent(image, value)) {
      throw new Error(`Windows Multidex resource metadata is missing ${value}: ${artifactPath}`);
    }
  }
  if (version && !image.includes(Buffer.from(version, 'utf16le'))) {
    throw new Error(`Windows Multidex version resource is missing ${version}: ${artifactPath}`);
  }
}

function assertWindowsAppExecutable(artifactPath, target, options) {
  assertNativeExecutable(artifactPath, target);
  assertWindowsCUIExecutable(artifactPath, target);
  assertWindowsAppResources(artifactPath, target, options);
}

// goversioninfo emits architecture-specific COFF resources. Go only links a
// resource whose filename build suffix matches the target architecture, and
// ARM64 additionally needs both the -arm and -64 switches.
function windowsResourceSpec(target) {
  const parsed = typeof target === 'string' ? parseReleasePlatform(target) : target;
  if (!parsed || !parsed.goos || !parsed.goarch) {
    throw new Error('invalid release target');
  }
  if (parsed.goos !== 'windows') return null;
  const archFlags = parsed.goarch === 'arm64' ? ['-arm', '-64'] : ['-64'];
  return {
    filename: `resource_windows_${parsed.goarch}.syso`,
    archFlags,
  };
}

function parseAdditionalArtifact(value) {
  const raw = String(value || '');
  const separator = raw.indexOf('=');
  if (separator <= 0 || separator === raw.length - 1) {
    throw new Error(`invalid --artifact value: ${raw}; expected <platform>=<path>`);
  }
  const target = parseReleasePlatform(raw.slice(0, separator));
  return { target, source: raw.slice(separator + 1) };
}

function assertCompleteArtifactFileSet(artifactPath) {
  const resolved = path.resolve(artifactPath);
  const files = RELEASE_ARTIFACT_SUFFIXES.map(suffix => `${resolved}${suffix}`);
  for (const file of files) {
    if (!fs.existsSync(file) || !fs.statSync(file).isFile() || fs.statSync(file).size <= 0) {
      throw new Error(`artifact input is incomplete: ${file} not found or empty`);
    }
  }
  return files;
}

function assertReleasePlatformSet(platforms, expectedPlatforms, requirement) {
  const provided = [...platforms];
  const actual = [...new Set(provided)].sort();
  const expected = [...new Set(expectedPlatforms)].sort();
  if (provided.length !== actual.length
      || actual.length !== expected.length
      || actual.some((value, index) => value !== expected[index])) {
    const missing = expected.filter(value => !actual.includes(value));
    const unexpected = actual.filter(value => !expected.includes(value));
    const duplicates = actual.filter(value => provided.indexOf(value) !== provided.lastIndexOf(value));
    const details = [
      missing.length ? `missing ${missing.join(', ')}` : '',
      unexpected.length ? `unexpected ${unexpected.join(', ')}` : '',
      duplicates.length ? `duplicate ${duplicates.join(', ')}` : '',
    ].filter(Boolean).join('; ');
    throw new Error(`${requirement}${details ? `: ${details}` : ''}`);
  }
  return actual;
}

function assertCompleteProductionPlatformSet(platforms) {
  return assertReleasePlatformSet(
    platforms,
    PRODUCTION_RELEASE_PLATFORMS,
    'production Multidex release requires exactly six native platforms',
  );
}

// parseDeclaredReleasePlatforms validates a --platforms value: a partial
// release is allowed, but only as a deliberate decision that NAMES its exact
// platform subset — never as an accident of what happened to be staged.
function parseDeclaredReleasePlatforms(raw) {
  const entries = String(raw ?? '').split(',').map(entry => entry.trim()).filter(Boolean);
  if (entries.length === 0) {
    throw new Error('--platforms requires a comma-separated list of release platforms (e.g. --platforms windows-amd64)');
  }
  const seen = new Set();
  for (const entry of entries) {
    parseReleasePlatform(entry);
    if (seen.has(entry)) {
      throw new Error(`duplicate declared release platform: ${entry}`);
    }
    seen.add(entry);
  }
  return [...seen].sort();
}

// assertDeclaredReleasePlatformSet holds a partial release to the same
// exactness as the six-platform gate: what is published must equal what was
// declared — nothing missing, nothing extra, nothing doubled.
function assertDeclaredReleasePlatformSet(platforms, declaredPlatforms) {
  if (!Array.isArray(declaredPlatforms) || declaredPlatforms.length === 0) {
    throw new Error('a declared release platform set must name at least one platform');
  }
  const declared = [...new Set(declaredPlatforms.map(entry => parseReleasePlatform(entry).platform))].sort();
  return assertReleasePlatformSet(
    platforms,
    declared,
    `release platforms must match the declared --platforms set (${declared.join(', ')})`,
  );
}

function requireLineValue(name, value) {
  const normalized = String(value || '');
  if (!normalized || /[\r\n]/.test(normalized)) throw new Error(`invalid ${name}`);
  return normalized;
}

function canonicalBuildReceipt(receipt) {
  const receiptVersion = receipt && receipt.receipt_version;
  if (!SUPPORTED_BUILD_RECEIPT_VERSIONS.has(receiptVersion)) {
    throw new Error('invalid build receipt version');
  }
  const size = Number(receipt.size);
  const sha256 = String(receipt.sha256 || '').toLowerCase();
  if (!Number.isSafeInteger(size) || size <= 0) throw new Error('invalid build receipt size');
  if (!/^[0-9a-f]{64}$/.test(sha256)) throw new Error('invalid build receipt sha256');
  if (typeof receipt.engine_embedded !== 'boolean') throw new Error('invalid build receipt engine_embedded');
  const engineSize = Number(receipt.engine_size);
  const engineSha256 = String(receipt.engine_sha256 || '').toLowerCase();
  if (receipt.engine_embedded) {
    if (!Number.isSafeInteger(engineSize) || engineSize <= 0) throw new Error('invalid build receipt engine_size');
    if (!/^[0-9a-f]{64}$/.test(engineSha256)) throw new Error('invalid build receipt engine_sha256');
  } else if (engineSize !== 0 || engineSha256 !== '') {
    throw new Error('non-embedded build receipt must have an empty engine identity');
  }
  for (const field of ['dexus_commit', 'agentkit_commit']) {
    if (!/^[0-9a-f]{40}$/.test(String(receipt[field] || '').toLowerCase())) {
      throw new Error(`invalid build receipt ${field}`);
    }
  }
  for (const prefix of ['dexus', 'agentkit']) {
    const dependencyVersion = String(receipt[`${prefix}_version`] || '');
    const dependencyRef = String(receipt[`${prefix}_ref`] || '');
    if (!/^\d+\.\d+\.\d+$/.test(dependencyVersion)
        || (dependencyRef !== `v${dependencyVersion}` && !/^[0-9a-f]{40}$/.test(dependencyRef))) {
      throw new Error(`invalid build receipt ${prefix} version/ref`);
    }
  }

  const lines = [
    receiptVersion,
    `product=${requireLineValue('product', receipt.product)}`,
    `version=${requireLineValue('version', receipt.version)}`,
    `platform=${requireLineValue('platform', receipt.platform)}`,
    `filename=${requireLineValue('filename', receipt.filename)}`,
    `size=${size}`,
    `sha256=${sha256}`,
    `engine_embedded=${receipt.engine_embedded}`,
    `engine_size=${engineSize}`,
    `engine_sha256=${engineSha256}`,
    `dexus_version=${requireLineValue('dexus_version', receipt.dexus_version)}`,
    `dexus_ref=${requireLineValue('dexus_ref', receipt.dexus_ref)}`,
    `dexus_commit=${String(receipt.dexus_commit).toLowerCase()}`,
    `agentkit_version=${requireLineValue('agentkit_version', receipt.agentkit_version)}`,
    `agentkit_ref=${requireLineValue('agentkit_ref', receipt.agentkit_ref)}`,
    `agentkit_commit=${String(receipt.agentkit_commit).toLowerCase()}`,
  ];
  if (receiptVersion === BUILD_RECEIPT_VERSION) {
    const bonsaiCommit = String(receipt.bonsai_commit || '').toLowerCase();
    const bonsaiManifestVersion = String(receipt.bonsai_manifest_version || '');
    const bonsaiManifestSha256 = String(receipt.bonsai_manifest_sha256 || '').toLowerCase();
    if (!/^[0-9a-f]{40}$/.test(bonsaiCommit)) {
      throw new Error('invalid build receipt bonsai_commit');
    }
    if (bonsaiManifestVersion !== BONSAI_DIST_MANIFEST_VERSION) {
      throw new Error('invalid build receipt bonsai_manifest_version');
    }
    if (!/^[0-9a-f]{64}$/.test(bonsaiManifestSha256)) {
      throw new Error('invalid build receipt bonsai_manifest_sha256');
    }
    lines.push(
      `bonsai_commit=${bonsaiCommit}`,
      `bonsai_manifest_version=${bonsaiManifestVersion}`,
      `bonsai_manifest_sha256=${bonsaiManifestSha256}`,
    );
  }
  lines.push(
    `trusted_update_key=${requireLineValue('trusted_update_key', receipt.trusted_update_key)}`,
    `trusted_author_key=${requireLineValue('trusted_author_key', receipt.trusted_author_key)}`,
    `trusted_store_key=${requireLineValue('trusted_store_key', receipt.trusted_store_key)}`,
  );
  return Buffer.from(lines.join('\n'), 'utf8');
}

function createBuildReceipt({
  receiptVersion = BUILD_RECEIPT_VERSION,
  artifactPath,
  product,
  version,
  platform,
  dexusVersion,
  dexusRef,
  dexusCommit,
  agentkitVersion,
  agentkitRef,
  agentkitCommit,
  trustedUpdateKey,
  trustedAuthorKey,
  trustedStoreKey,
  engineEmbedded,
  engineSize,
  engineSha256,
  bonsaiCommit,
  bonsaiManifestVersion,
  bonsaiManifestSha256,
  privateKey,
}) {
  const data = fs.readFileSync(artifactPath);
  if (data.length === 0) throw new Error(`release artifact is empty: ${artifactPath}`);
  const receipt = {
    receipt_version: receiptVersion,
    product,
    version,
    platform,
    filename: path.basename(artifactPath),
    size: data.length,
    sha256: crypto.createHash('sha256').update(data).digest('hex'),
    dexus_version: dexusVersion,
    dexus_ref: dexusRef,
    dexus_commit: dexusCommit,
    agentkit_version: agentkitVersion,
    agentkit_ref: agentkitRef,
    agentkit_commit: agentkitCommit,
    trusted_update_key: trustedUpdateKey,
    trusted_author_key: trustedAuthorKey,
    trusted_store_key: trustedStoreKey,
    engine_embedded: engineEmbedded,
    engine_size: engineSize,
    engine_sha256: engineSha256,
  };
  if (receiptVersion === BUILD_RECEIPT_VERSION) {
    receipt.bonsai_commit = bonsaiCommit;
    receipt.bonsai_manifest_version = bonsaiManifestVersion;
    receipt.bonsai_manifest_sha256 = bonsaiManifestSha256;
  }
  receipt.signature = crypto.sign(null, canonicalBuildReceipt(receipt), privateKey).toString('base64');
  return receipt;
}

function assertBuildReceipt({ artifactPath, receipt, expected, publicKey }) {
  if (!receipt || typeof receipt !== 'object' || Array.isArray(receipt)) {
    throw new Error(`invalid build receipt for ${path.basename(artifactPath)}`);
  }
  const data = fs.readFileSync(artifactPath);
  const actual = {
    receipt_version: receipt && receipt.receipt_version,
    product: receipt && receipt.product,
    version: receipt && receipt.version,
    platform: receipt && receipt.platform,
    filename: receipt && receipt.filename,
    size: receipt && receipt.size,
    sha256: receipt && receipt.sha256,
    dexus_version: receipt && receipt.dexus_version,
    dexus_ref: receipt && receipt.dexus_ref,
    dexus_commit: receipt && receipt.dexus_commit,
    agentkit_version: receipt && receipt.agentkit_version,
    agentkit_ref: receipt && receipt.agentkit_ref,
    agentkit_commit: receipt && receipt.agentkit_commit,
    trusted_update_key: receipt && receipt.trusted_update_key,
    trusted_author_key: receipt && receipt.trusted_author_key,
    trusted_store_key: receipt && receipt.trusted_store_key,
    engine_embedded: receipt && receipt.engine_embedded,
    engine_size: receipt && receipt.engine_size,
    engine_sha256: receipt && receipt.engine_sha256,
    bonsai_commit: receipt && receipt.bonsai_commit,
    bonsai_manifest_version: receipt && receipt.bonsai_manifest_version,
    bonsai_manifest_sha256: receipt && receipt.bonsai_manifest_sha256,
  };
  const expectedReceiptVersion = expected.receiptVersion || receipt.receipt_version;
  const wanted = {
    receipt_version: expectedReceiptVersion,
    product: expected.product,
    version: expected.version,
    platform: expected.platform,
    filename: path.basename(artifactPath),
    size: data.length,
    sha256: crypto.createHash('sha256').update(data).digest('hex'),
    dexus_version: expected.dexusVersion,
    dexus_ref: expected.dexusRef,
    dexus_commit: expected.dexusCommit,
    agentkit_version: expected.agentkitVersion,
    agentkit_ref: expected.agentkitRef,
    agentkit_commit: expected.agentkitCommit,
    trusted_update_key: expected.trustedUpdateKey,
    trusted_author_key: expected.trustedAuthorKey,
    trusted_store_key: expected.trustedStoreKey,
    engine_embedded: expected.engineEmbedded,
    engine_size: expected.engineSize,
    engine_sha256: expected.engineSha256,
  };
  if (expectedReceiptVersion === BUILD_RECEIPT_VERSION) {
    wanted.bonsai_commit = expected.bonsaiCommit;
    wanted.bonsai_manifest_version = expected.bonsaiManifestVersion;
    wanted.bonsai_manifest_sha256 = expected.bonsaiManifestSha256;
  }
  for (const [field, value] of Object.entries(wanted)) {
    if (actual[field] !== value) {
      throw new Error(`build receipt ${field} mismatch for ${path.basename(artifactPath)}`);
    }
  }
  if (typeof receipt.signature !== 'string' || receipt.signature.length === 0) {
    throw new Error(`build receipt signature missing for ${path.basename(artifactPath)}`);
  }
  let signatureValid = false;
  try {
    signatureValid = crypto.verify(
      null,
      canonicalBuildReceipt(receipt),
      publicKey,
      Buffer.from(receipt.signature, 'base64'),
    );
  } catch (_) {
    signatureValid = false;
  }
  if (!signatureValid) {
    throw new Error(`build receipt signature verification failed for ${path.basename(artifactPath)}`);
  }
  return receipt.sha256;
}

module.exports = {
  BUILD_RECEIPT_VERSION,
  LEGACY_BUILD_RECEIPT_VERSION,
  PRODUCTION_RELEASE_PLATFORMS,
  RELEASE_ARTIFACT_SUFFIXES,
  assertCompleteArtifactFileSet,
  assertCompleteProductionPlatformSet,
  assertDeclaredReleasePlatformSet,
  assertEmbeddedEngineArtifact,
  assertNativeExecutable,
  assertWindowsAppExecutable,
  assertWindowsAppResources,
  assertWindowsCUIExecutable,
  assertBuildReceipt,
  canonicalBuildReceipt,
  createBuildReceipt,
  multidexArtifactName,
  parseAdditionalArtifact,
  parseDeclaredReleasePlatforms,
  parseReleasePlatform,
  resolveHostReleaseTarget,
  windowsResourceSpec,
  windowsPEResourceTypes,
  windowsPESubsystem,
};
