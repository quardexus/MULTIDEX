// Pure helpers for Settings → Security and the "What to restore" window.
// Kept free of DOM dependencies; security.js renders what these return.

// v2 also carries the secrets of modules.
export const TRANSFER_FORMATS = ['multidex-secrets-transfer-v1', 'multidex-secrets-transfer-v2'];
export const TRANSFER_EXTENSION = '.mdxsecrets';
export const MIN_TRANSFER_PASSWORD = 10;
const MAX_TRANSFER_PASSWORD_BYTES = 1024;
export const MAX_TRANSFER_FILE_BYTES = 4 * 1024 * 1024;

// The password exactly as the host derives the key from it: the NFC form.
export function normalizedPassword(value) {
  return String(value ?? '').normalize('NFC');
}

// Characters as the host counts them (code points of the NFC form).
export function passwordLength(value) {
  return [...normalizedPassword(value)].length;
}

// problem: '' (fine), 'short', 'long' or 'mismatch'. The repeat is compared
// only once it was typed (repeat === undefined skips it: the import dialog).
export function passwordCheck(password, repeat) {
  const normalized = normalizedPassword(password);
  const length = [...normalized].length;
  if (length < MIN_TRANSFER_PASSWORD) return {ok: false, problem: 'short', length};
  if (new TextEncoder().encode(normalized).length > MAX_TRANSFER_PASSWORD_BYTES) return {ok: false, problem: 'long', length};
  if (repeat !== undefined && normalizedPassword(repeat) !== normalized) return {ok: false, problem: 'mismatch', length};
  return {ok: true, problem: '', length};
}

// Where the data key lives, as an i18n key and its English default.
export function keyStoreLabel(location) {
  switch (location) {
    case 'windows-credential-manager': return ['security.store_credential_manager', 'Windows Credential Manager'];
    case 'keychain': return ['security.store_keychain', 'Keychain'];
    case 'secret-service': return ['security.store_secret_service', 'Secret Service'];
    case 'file': return ['security.store_file', 'File: this system has no key store'];
    case 'test-file':
    case 'test-memory': return ['security.store_test', 'Test key store'];
    default: return ['security.store_unknown', 'Unknown'];
  }
}

function lockedOf(status, kind) {
  return (status?.locked || []).find(report => report?.kind === kind) || null;
}

function keyOf(status, kind) {
  return (status?.keys || []).find(key => key?.kind === kind) || null;
}

// The rows of the "What to restore" window: only what did not move. The host
// decides when the window opens by itself; Settings offers it
// again while rows are left. Mirrors restoreWindowFor in secret_actions.go.
export function restoreRows(status) {
  if (!status?.key_store?.available || !status.another_computer) return [];
  const rows = [];
  const profile = lockedOf(status, 'profile');
  if (profile) rows.push({id: 'profile', username: status.locked_profile?.username || ''});
  const providers = lockedOf(status, 'providers');
  const lockedProviders = Array.isArray(status.locked_providers) ? status.locked_providers.length : 0;
  if (providers || lockedProviders) {
    rows.push({id: 'providers', count: lockedProviders || (providers?.whole_file ? null : (providers?.locked || 0) + (providers?.damaged || 0))});
  }
  const modules = status.locked_modules || [];
  if (modules.length) {
    rows.push({id: 'modules', count: modules.reduce((sum, module) => sum + module.names.length, 0), modules: modules.map(module => module.module)});
  }
  const author = keyOf(status, 'author-key');
  if (author?.state === 'locked' && author.another_computer && status.publisher_local) rows.push({id: 'publisher'});
  const exchange = ['node-identity', 'dexus-p2p-identity'].some(kind => {
    const key = keyOf(status, kind);
    return key?.state === 'regenerated' && key.another_computer;
  });
  if (exchange) rows.push({id: 'exchange'});
  return rows;
}

// What the window is about: 'key_store_locked', 'another_computer' or ''.
export function restoreKind(status) {
  if (!status?.key_store) return '';
  // A key file that cannot be used is not unlocked: Settings says so.
  if (!status.key_store.available) return status.key_store.location === 'file' ? '' : 'key_store_locked';
  return restoreRows(status).length ? 'another_computer' : '';
}

// Rows that still ask for something (the node key message is information).
export function restoreOpenRows(status) {
  return restoreRows(status).filter(row => row.id !== 'exchange');
}

// The open part of a transfer file, read before the password is asked: a
// file that is not one, is damaged or comes from a newer Multidex is told at
// once. Only format, date and counts are open; nothing else is read.
export function parseTransferFile(text) {
  if (typeof text !== 'string') return {ok: false, problem: 'damaged'};
  if (text.length > MAX_TRANSFER_FILE_BYTES) return {ok: false, problem: 'too_large'};
  if (!text.trim()) return {ok: false, problem: 'damaged'};
  let file;
  try { file = JSON.parse(text.replace(/^﻿/, '')); } catch { return {ok: false, problem: 'not_transfer'}; }
  if (!file || typeof file !== 'object' || Array.isArray(file)) return {ok: false, problem: 'not_transfer'};
  if (typeof file.format !== 'string' || !file.format.startsWith('multidex-secrets-transfer-')) return {ok: false, problem: 'not_transfer'};
  if (!TRANSFER_FORMATS.includes(file.format)) return {ok: false, problem: 'unsupported'};
  const contents = file.contents, created = Date.parse(file.created_at);
  if (!contents || typeof contents !== 'object' || !Number.isInteger(contents.provider_keys) || contents.provider_keys < 0 ||
      !Number.isInteger(contents.module_secrets ?? 0) || contents.module_secrets < 0 || typeof contents.publisher_key !== 'boolean' || !Number.isFinite(created) || typeof file.ciphertext !== 'string' || !file.ciphertext) {
    return {ok: false, problem: 'damaged'};
  }
  if (file.kdf?.name !== 'argon2id' || file.cipher?.name !== 'aes-256-gcm') return {ok: false, problem: 'unsupported'};
  return {ok: true, createdAt: new Date(created), contents};
}

// A file name with the local date: multidex-secrets-2026-11-26.mdxsecrets.
// With time, also the local time to the second (multidex-secrets-2026-11-27-
// 013045.mdxsecrets): the Linux shell saves without a dialog and never over
// an existing file, so a second file of the same day needs a name of its own.
export function transferFileName(date = new Date(), {time = false} = {}) {
  const pad = value => String(value).padStart(2, '0');
  const clock = time ? `-${pad(date.getHours())}${pad(date.getMinutes())}${pad(date.getSeconds())}` : '';
  return `multidex-secrets-${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}${clock}${TRANSFER_EXTENSION}`;
}

// The parts of "what is in the file": [key, English default, count|null].
export function transferContentParts(contents) {
  const parts = [];
  if (contents?.provider_keys > 0) parts.push(['security.content_provider_keys', 'Provider keys: {count}', contents.provider_keys]);
  if (contents?.module_secrets > 0) parts.push(['security.content_module_secrets', 'Module secrets: {count}', contents.module_secrets]);
  if (contents?.publisher_key) parts.push(['security.content_publisher_key', 'Publisher key', null]);
  return parts;
}

// What "Forget unavailable secrets" would drop, for its confirmation.
export function forgetItems(status) {
  const items = [];
  const counts = kind => {
    const report = lockedOf(status, kind);
    return report ? (report.key_missing || 0) + (report.damaged || 0) : 0;
  };
  const providers = counts('providers');
  if (providers) items.push(['security.forget_item_providers', 'Provider keys: {count}', providers]);
  const modules = counts('module-secrets');
  if (modules) items.push(['security.content_module_secrets', 'Module secrets: {count}', modules]);
  if (counts('profile')) items.push(['security.forget_item_profile', 'Quardexus ID sign-in', null]);
  if (counts('author-key') || counts('publisher-account-signers')) items.push(['security.forget_item_publisher', 'Publisher key (a new one is created at the next start)', null]);
  if (counts('node-identity') || counts('dexus-p2p-identity')) items.push(['security.forget_item_node', 'Node key (a new one is created at the next start)', null]);
  const development = counts('mcp-development');
  if (development) items.push(['security.forget_item_development', 'Saved MCP operations: {count}', development]);
  return items;
}

// The message for a refusal code of the security routes.
export function refusalKey(code) {
  switch (code) {
    case 'wrong_password': return ['security.error_wrong_password', 'The password is wrong or the file was changed. Nothing was changed.'];
    case 'damaged_file': return ['security.error_damaged_file', 'This is not a readable transfer file. Nothing was changed.'];
    case 'unsupported_file': return ['security.error_unsupported_file', 'This transfer file was made by a newer Multidex. Nothing was changed.'];
    case 'key_store_unavailable': return ['security.error_key_store', 'The key store is locked. Unlock it and try again.'];
    case 'nothing_to_transfer': return ['security.error_nothing', 'There are no secrets to transfer.'];
    case 'password_too_short': return ['security.password_short', 'At least 10 characters'];
    case 'password_too_long': return ['security.password_long', 'The password is too long'];
    case 'providers_unreadable': return ['security.error_providers', 'The saved providers cannot be changed on this computer. Nothing was changed.'];
    case 'publisher_key_failed': return ['security.error_publisher_key', 'Provider keys were loaded, but the publisher key could not be written.'];
    case 'forget_failed': return ['security.error_forget', 'Some unavailable secrets could not be forgotten. Status was refreshed.'];
    case 'reset_failed': return ['security.error_reset', 'The settings reset did not finish cleanly. Status was refreshed.'];
    default: return ['security.error_generic', 'The action failed or its outcome is unknown. Check the refreshed status.'];
  }
}

// Fills {count} in a translated text.
export function withCount(text, count) {
  return String(text).replace('{count}', String(count));
}
