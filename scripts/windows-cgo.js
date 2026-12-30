const fs = require('node:fs');
const path = require('node:path').win32;
const { execFileSync } = require('node:child_process');

// The desktop WebView imports C, even in builds without the model engine.
// Only the compiler child receives these settings. Leave user and Go settings alone.
function windowsDesktopEnv(input, goEnv = execFileSync, isFile = file => fs.statSync(file, { throwIfNoEntry: false })?.isFile()) {
  const env = { ...input, CGO_ENABLED: '1' };
  const { CC, CXX } = JSON.parse(goEnv('go', ['env', '-json', 'CC', 'CXX'], { env, encoding: 'utf8' }));
  // Respect custom compiler paths, wrappers and flags, including go env -w.
  if (!/^gcc(?:\.exe)?$/i.test(CC) || !/^g\+\+(?:\.exe)?$/i.test(CXX)) return env;

  const pathKey = Object.keys(env).find(key => key.toUpperCase() === 'PATH') || 'PATH';
  const original = env[pathKey] || '';
  const dirs = original.split(';').map(entry => entry.replace(/^"(.+)"$/, '$1')).filter(dir => path.isAbsolute(dir));
  const contains = (dir, exe) => {
    try { return isFile(path.join(dir, exe)); } catch { return false; }
  };
  const complete = dir => contains(dir, 'gcc.exe') && contains(dir, 'g++.exe');
  if (dirs.some(complete)) return env;

  if (env.GOARCH === 'amd64') {
    const found = ['C:\\msys64\\ucrt64\\bin', 'C:\\msys64\\mingw64\\bin'].find(complete);
    if (found) {
      env[pathKey] = original ? found + ';' + original : found;
      return env;
    }
  }
  if (dirs.some(dir => contains(dir, 'gcc.exe')) && dirs.some(dir => contains(dir, 'g++.exe'))) return env;
  throw new Error('Windows WebView requires CGO with gcc.exe and g++.exe. Install the MSYS2 UCRT64 package mingw-w64-ucrt-x86_64-gcc or put your MinGW-w64 bin directory on PATH. See docs/building.md#Windows.');
}

module.exports = { windowsDesktopEnv };
