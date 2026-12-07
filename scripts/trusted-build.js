const fs = require('node:fs');
const path = require('node:path');

const RAW_ED25519_RE = /^[A-Za-z0-9_-]{43}$/;
const DEFAULT_KEYS_FILE = path.join(__dirname, 'trusted-build-keys.json');

function loadTrustedBuildKeys(file = DEFAULT_KEYS_FILE) {
  let value;
  try {
    value = JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (error) {
    throw new Error(`cannot read trusted build keys at ${file}: ${error.message}`);
  }
  const fields = Object.keys(value || {}).sort();
  if (fields.join(',') !== 'author,store,update') {
    throw new Error(`trusted build keys must contain exactly author, store, and update`);
  }
  for (const field of fields) {
    if (!RAW_ED25519_RE.test(value[field])) {
      throw new Error(`trusted build key ${field} must be a base64url Ed25519 public key`);
    }
  }
  return Object.freeze({ ...value });
}

function assertTrustedBuildKeyParity(pinned, actual) {
  for (const field of ['update', 'author', 'store']) {
    if (pinned[field] !== actual[field]) {
      throw new Error(`trusted ${field} key does not match scripts/trusted-build-keys.json`);
    }
  }
}

function trustedBuildLdflags({ keys, dexusVersion }) {
  if (!/^\d+\.\d+\.\d+$/.test(dexusVersion || '')) {
    throw new Error('invalid embedded Dexus version');
  }
  for (const field of ['update', 'author', 'store']) {
    if (!RAW_ED25519_RE.test(keys?.[field] || '')) {
      throw new Error(`invalid trusted ${field} key`);
    }
  }
  return [
    `-X github.com/quardexus/dexus/internal/version.buildVersion=${dexusVersion}`,
    `-X github.com/quardexus/multidex/internal/selfupdate.trustedPublicKey=${keys.update}`,
    `-X github.com/quardexus/multidex/internal/api.builtinAuthorKey=${keys.author}`,
    `-X github.com/quardexus/multidex/internal/api.builtinStoreKey=${keys.store}`,
  ].join(' ');
}

module.exports = {
  DEFAULT_KEYS_FILE,
  assertTrustedBuildKeyParity,
  loadTrustedBuildKeys,
  trustedBuildLdflags,
};
