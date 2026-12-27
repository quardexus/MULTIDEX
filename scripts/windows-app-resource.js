const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { resolveReleaseGoWork } = require('./release-workspace');

const { windowsResourceSpec } = require('./release-platform');

const GOVERSIONINFO_PACKAGE = 'github.com/josephspurrier/goversioninfo/cmd/goversioninfo@v1.4.1';
const EXPECTED_ORIGINAL_FILENAME = 'multidex-app.exe';
const EXPECTED_MANIFEST = 'cmd/app/resource/multidex.manifest';

function generatedResourcePath(appRoot, arch) {
  return path.join(appRoot, 'cmd', 'app', `resource_windows_${arch}.syso`);
}

function clearWindowsAppResources(appRoot) {
  for (const arch of ['amd64', 'arm64']) {
    fs.rmSync(generatedResourcePath(appRoot, arch), { force: true });
  }
}

function assertWindowsResourceSources({ appRoot }) {
  const icon = path.join(appRoot, 'cmd', 'app', 'resource', 'multidex.ico');
  const specPath = path.join(appRoot, 'cmd', 'app', 'resource', 'versioninfo.json');
  const manifest = path.join(appRoot, ...EXPECTED_MANIFEST.split('/'));
  for (const file of [icon, specPath, manifest]) {
    if (!fs.existsSync(file) || !fs.statSync(file).isFile() || fs.statSync(file).size <= 0) {
      throw new Error(`MDX Windows resources are missing or empty: ${file}`);
    }
  }

  let spec;
  try {
    spec = JSON.parse(fs.readFileSync(specPath, 'utf8'));
  } catch (error) {
    throw new Error(`invalid Windows version resource spec: ${error.message}`);
  }
  if (spec.StringFileInfo?.OriginalFilename !== EXPECTED_ORIGINAL_FILENAME) {
    throw new Error(`Windows OriginalFilename must be ${EXPECTED_ORIGINAL_FILENAME}`);
  }
  if (String(spec.ManifestPath || '').replaceAll('\\', '/') !== EXPECTED_MANIFEST) {
    throw new Error(`Windows ManifestPath must be ${EXPECTED_MANIFEST}`);
  }

  const manifestXML = fs.readFileSync(manifest, 'utf8');
  if (!/<consoleAllocationPolicy\s+xmlns="http:\/\/schemas\.microsoft\.com\/SMI\/2024\/WindowsSettings">detached<\/consoleAllocationPolicy>/.test(manifestXML)) {
    throw new Error('Windows manifest must embed consoleAllocationPolicy=detached');
  }
  return { icon, spec: specPath, manifest };
}

// stampWindowsAppResources generates the architecture-specific COFF resource
// consumed by the Go linker. It is temporary build input: callers must remove
// it in a finally block so one architecture can never leak into another.
function stampWindowsAppResources({ appRoot, version, target }) {
  const resource = windowsResourceSpec(target);
  if (!resource) return null;

  const sources = assertWindowsResourceSources({ appRoot });
  const { icon, spec } = sources;
  const output = generatedResourcePath(appRoot, target.goarch);

  const [major = '0', minor = '0', patch = '0'] = String(version).split(/[.\-+]/);
  const resourceArgs = [
    ...resource.archFlags,
    `-icon=${icon}`,
    `-o=${output}`,
    `-ver-major=${major}`,
    `-ver-minor=${minor}`,
    `-ver-patch=${patch}`,
    '-ver-build=0',
    `-product-ver-major=${major}`,
    `-product-ver-minor=${minor}`,
    `-product-ver-patch=${patch}`,
    '-product-ver-build=0',
    `-file-version=${version}`,
    `-product-version=${version}`,
    spec,
  ];

  const attempts = [
    { label: 'goversioninfo', command: 'goversioninfo', args: resourceArgs },
    { label: 'go run goversioninfo@v1.4.1', command: 'go', args: ['run', GOVERSIONINFO_PACKAGE, ...resourceArgs] },
  ];
  const childEnv = { ...process.env, GOWORK: resolveReleaseGoWork(appRoot) };
  delete childEnv.UPDATE_SIGNING_KEY;
  delete childEnv.AUTHOR_SIGNING_KEY;
  let lastError = '';
  for (const attempt of attempts) {
    try {
      execFileSync(attempt.command, attempt.args, {
        cwd: appRoot,
        env: childEnv,
        stdio: 'pipe',
      });
      if (!fs.existsSync(output) || fs.statSync(output).size <= 0) {
        throw new Error('no .syso produced');
      }
      return { output, label: attempt.label };
    } catch (error) {
      lastError = String(error?.stderr || error?.message || error).trim().slice(0, 500);
      fs.rmSync(output, { force: true });
    }
  }
  const detail = lastError ? ` (${lastError})` : '';
  throw new Error(`could not stamp Windows version resources; install ${GOVERSIONINFO_PACKAGE}${detail}`);
}

module.exports = {
  EXPECTED_MANIFEST,
  EXPECTED_ORIGINAL_FILENAME,
  assertWindowsResourceSources,
  clearWindowsAppResources,
  generatedResourcePath,
  stampWindowsAppResources,
};
