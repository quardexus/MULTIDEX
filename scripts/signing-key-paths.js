const os = require('node:os');
const path = require('node:path');

function userConfigRoot({ env = process.env, platform = process.platform, home = os.homedir() } = {}) {
  let base;
  if (platform === 'win32') {
    base = env.APPDATA || (env.USERPROFILE ? path.join(env.USERPROFILE, 'AppData', 'Roaming') : '');
  } else if (platform === 'darwin') {
    base = path.join(home, 'Library', 'Application Support');
  } else {
    base = env.XDG_CONFIG_HOME || path.join(home, '.config');
  }
  if (!base) throw new Error('cannot locate the per-user signing-key directory');
  return path.resolve(base, 'Quardexus', 'Multidex', 'release-keys');
}

function defaultUpdateSigningKeyPath(options) {
  return path.join(userConfigRoot(options), 'ed25519_private.pem');
}

function defaultAuthorSigningKeyPath(options) {
  return path.join(userConfigRoot(options), 'author.pem');
}

module.exports = {
  defaultAuthorSigningKeyPath,
  defaultUpdateSigningKeyPath,
  userConfigRoot,
};
