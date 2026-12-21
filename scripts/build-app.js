#!/usr/bin/env node

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

const {
  assertEmbeddedEngineArtifact,
  assertWindowsAppExecutable,
  resolveHostReleaseTarget,
} = require('./release-platform');
const { assertDexusModuleVersionParity } = require('./release-metadata');
const { clearWindowsAppResources, stampWindowsAppResources } = require('./windows-app-resource');
const { prepareBuiltinEngine } = require('./builtin-engine');
const { prepareWebAssets } = require('./web-assets');
const { loadTrustedBuildKeys, trustedBuildLdflags } = require('./trusted-build');
const { loadReleaseDependencyIdentity, resolveReleaseGoWork } = require('./release-workspace');

const appRoot = path.resolve(__dirname, '..');

function option(name, fallback = '') {
  const index = process.argv.indexOf(name);
  return index >= 0 ? process.argv[index + 1] : fallback;
}

function appVersion() {
  const source = fs.readFileSync(path.join(appRoot, 'internal', 'config', 'version.go'), 'utf8');
  const match = source.match(/(?:var|const) AppVersion = "([^"]+)"/);
  if (!match) throw new Error('could not read AppVersion from internal/config/version.go');
  return match[1];
}

const target = resolveHostReleaseTarget();
const defaultName = `multidex-app${target.executableSuffix}`;
const output = path.resolve(appRoot, option('--output', path.join('bin', defaultName)));
const version = option('--version', appVersion());
const requestedTags = option('--tags');
const ldflags = option('--ldflags', '-s -w');
const trustedKeys = loadTrustedBuildKeys();
// Development tags can use the same pinned dependency/engine boundary as a
// release without changing the production release's build tags or publishing.
const requirePrepared = process.argv.includes('--require-prepared-dependencies');
const releaseDependencies = requirePrepared
  ? loadReleaseDependencyIdentity(appRoot, { allowSiblingFallback: false })
  : undefined;
const embeddedDexusVersion = assertDexusModuleVersionParity(
  path.join(appRoot, 'go.mod'),
  releaseDependencies ? path.join(releaseDependencies.dexus.checkout, 'version.json') : undefined,
);
const securityLdflags = trustedBuildLdflags({ keys: trustedKeys, dexusVersion: embeddedDexusVersion });
const effectiveLdflags = [ldflags, target.appLdflags, securityLdflags].filter(Boolean).join(' ');
const releaseGoWork = resolveReleaseGoWork(appRoot, process.env, { requirePrepared });
const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'multidex-app-build-'));
const tempOutput = path.join(tempDir, path.basename(output));
let engine, failure;
try {
  engine = prepareBuiltinEngine({
    appRoot,
    disabled: process.argv.includes('--no-builtin-engine'),
    required: process.argv.includes('--require-builtin-engine'),
    releaseDependencies,
  });
  const webAssets = prepareWebAssets(appRoot, releaseGoWork);
  const tags = [requestedTags, engine.tag, webAssets.tag].filter(Boolean).join(',');
  clearWindowsAppResources(appRoot);
  if (engine.embedded) {
    console.log(`Built-in engine payload: ${(engine.bytes / 1024 / 1024).toFixed(1)} MiB`);
  } else {
    console.log(`Built-in engine payload: omitted (${engine.reason})`);
  }
  console.log(`Embedded Dexus version: ${embeddedDexusVersion}`);
  console.log('Compiled backend trust: update, package-author, and store keys pinned');
  if (target.goos === 'windows') {
    const stamped = stampWindowsAppResources({ appRoot, version, target });
    console.log(`Windows icon and version resources: ${stamped.label}`);
  }
  const args = ['build', '-buildvcs=false'];
  if (tags) args.push('-tags', tags);
  if (effectiveLdflags) args.push(`-ldflags=${effectiveLdflags}`);
  args.push('-o', tempOutput, './cmd/app');
  execFileSync('go', args, {
    cwd: appRoot,
    env: { ...process.env, GOWORK: releaseGoWork, GOOS: target.goos, GOARCH: target.goarch },
    stdio: 'inherit',
  });
  assertWindowsAppExecutable(tempOutput, target, { version });
  if (engine.embedded) assertEmbeddedEngineArtifact(tempOutput, engine);
  fs.mkdirSync(path.dirname(output), { recursive: true });
  fs.copyFileSync(tempOutput, output);
  console.log(`Built: ${output}`);
} catch (error) {
  failure = error;
}
// Every step runs; the first error is the one reported.
for (const clean of [
  () => engine?.cleanup(),
  () => clearWindowsAppResources(appRoot),
  () => fs.rmSync(tempDir, { recursive: true, force: true }),
]) {
  try { clean(); } catch (error) { failure ??= error; }
}
if (failure) throw failure;
