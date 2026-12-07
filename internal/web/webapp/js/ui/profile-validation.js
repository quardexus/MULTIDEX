// SPDX-License-Identifier: BSD-3-Clause
// Pure helpers for IAM @username and login normalization/validation.

export const USERNAME_MIN_LENGTH = 1;
export const USERNAME_MAX_LENGTH = 16;
export const USERNAME_PATTERN = /^[a-z0-9]+(\.[a-z0-9]+)*$/;

/**
 * Sanitizes live text typed into a @username input:
 * - strips leading whitespace and leading @ characters
 * - converts ASCII uppercase letters to lowercase
 * - removes any character outside a-z, 0-9, and dot
 * - caps length at 16 characters
 */
export function sanitizeUsernameInput(raw) {
  const value = typeof raw === 'string' ? raw : '';
  const stripped = value.replace(/^\s+/, '').replace(/^@+/, '').toLowerCase();
  return stripped.replace(/[^a-z0-9.]/g, '').slice(0, USERNAME_MAX_LENGTH);
}

/**
 * Maps a KeyboardEvent to an allowed @username character (a-z, 0-9, or '.')
 * using physical key codes when the active OS keyboard layout produces a
 * non-ASCII character (for example Cyrillic in a Russian layout).
 * Returns null for shortcuts, navigation/editing keys, or unmapped symbols.
 */
export function resolveUsernameKeyChar(event) {
  if (!event || event.ctrlKey || event.metaKey || event.altKey || event.isComposing) {
    return null;
  }
  const key = typeof event.key === 'string' ? event.key : '';
  const code = typeof event.code === 'string' ? event.code : '';
  if (/^[a-zA-Z0-9.]$/.test(key)) {
    return key.toLowerCase();
  }
  if (key.length > 1 && key !== 'Process' && key !== 'Unidentified') {
    return null;
  }
  const letter = /^Key([A-Z])$/.exec(code);
  if (letter) {
    return letter[1].toLowerCase();
  }
  if (!event.shiftKey) {
    const digit = /^(?:Digit|Numpad)([0-9])$/.exec(code);
    if (digit) {
      return digit[1];
    }
    if (code === 'Period' || code === 'NumpadDecimal') {
      return '.';
    }
  }
  return null;
}

/**
 * Validates a username against the permanent IAM handle policy:
 * 1..16 chars, lowercase a-z / 0-9 / single dots (no leading/trailing/double dots).
 */
export function validateUsername(raw) {
  const trimmed = (typeof raw === 'string' ? raw : '').trim();
  const withoutAt = trimmed.startsWith('@') ? trimmed.slice(1) : trimmed;
  const normalized = withoutAt.toLowerCase();
  if (!normalized.length) {
    return { valid: false, normalized: '', reason: 'empty' };
  }
  if (normalized.length > USERNAME_MAX_LENGTH) {
    return { valid: false, normalized, reason: 'length' };
  }
  if (/[^a-z0-9.]/.test(normalized)) {
    return { valid: false, normalized, reason: 'chars' };
  }
  if (normalized.startsWith('.') || normalized.endsWith('.') || normalized.includes('..')) {
    return { valid: false, normalized, reason: 'dots' };
  }
  if (!USERNAME_PATTERN.test(normalized)) {
    return { valid: false, normalized, reason: 'chars' };
  }
  return { valid: true, normalized, reason: '' };
}

/**
 * Normalizes a login identifier (email or @username):
 * lowercases and strips a leading @ when not an email address.
 */
export function normalizeLoginInput(raw) {
  const trimmed = (typeof raw === 'string' ? raw : '').trim().toLowerCase();
  if (trimmed.startsWith('@') && !trimmed.slice(1).includes('@')) {
    return trimmed.slice(1);
  }
  return trimmed;
}

export function formatHandle(username) {
  const clean = (typeof username === 'string' ? username : '').trim().replace(/^@+/, '').toLowerCase();
  return clean ? `@${clean}` : '';
}

export function profileMonogram(user) {
  const source = (user?.username || user?.email || '').trim().replace(/^@+/, '');
  const match = source.match(/[a-z0-9]/i);
  return match ? match[0].toUpperCase() : '?';
}

// Email and OAuth linking codes are exactly six ASCII digits. Outer paste whitespace is harmless.
export function isProfileCode(value) {
  return typeof value === 'string' && /^[0-9]{6}$/.test(value.trim());
}

export const INVITE_CODE_LENGTH = 12;

const inviteChars = raw => String(raw ?? '').toUpperCase().replace(/[^A-Z0-9]/g, '');
const inviteBody = clean => (clean.startsWith('QX') ? clean.slice(2) : clean).slice(0, INVITE_CODE_LENGTH);

// Formats typed or pasted text as QX-XXXX-XXXX-XXXX: the prefix and dashes are
// added, other separators dropped. A lone "Q" waits, it may begin the prefix.
export function formatInviteCodeInput(raw, { deleting = false } = {}) {
  const clean = inviteChars(raw);
  if (clean === 'Q') return deleting ? '' : 'Q';
  const body = inviteBody(clean);
  if (!body) return clean === 'QX' && !deleting ? 'QX-' : '';
  return 'QX-' + body.match(/.{1,4}/g).join('-');
}

// Code characters in text before the caret, to keep the caret after reformatting.
export function inviteCodeCharsBefore(raw) {
  const clean = inviteChars(raw);
  return clean === 'Q' ? 1 : inviteBody(clean).length;
}

export function inviteCodeCaret(formatted, count) {
  const start = formatted.startsWith('QX-') ? 3 : 0;
  let seen = 0;
  for (let i = start; i < formatted.length && count > 0; i++) {
    if (formatted[i] !== '-' && ++seen === count) return i + 1;
  }
  return count > 0 ? formatted.length : start;
}

// Finds an invite code in pasted text, with or without the QX prefix.
export function extractInviteCode(text) {
  const value = String(text ?? '').toUpperCase();
  const prefixed = /QX[\s_-]*([A-Z0-9]{4})[\s_-]*([A-Z0-9]{4})[\s_-]*([A-Z0-9]{4})(?![A-Z0-9])/.exec(value);
  if (prefixed) return prefixed.slice(1).join('');
  const grouped = /(?:^|[^A-Z0-9])([A-Z0-9]{4})[\s_-]+([A-Z0-9]{4})[\s_-]+([A-Z0-9]{4})(?![A-Z0-9])/.exec(value);
  if (grouped) return grouped.slice(1).join('');
  const bare = /(?:^|[^A-Z0-9])([A-Z0-9]{12})(?![A-Z0-9])/.exec(value);
  return bare ? bare[1] : null;
}

// Maps a key press to an invite code character by physical key, so the code
// can be typed in any keyboard layout. Null for shortcuts and editing keys.
export function resolveInviteKeyChar(event) {
  if (!event || event.ctrlKey || event.metaKey || event.altKey || event.isComposing) {
    return null;
  }
  const key = typeof event.key === 'string' ? event.key : '';
  const code = typeof event.code === 'string' ? event.code : '';
  if (/^[a-zA-Z0-9]$/.test(key)) {
    return key.toUpperCase();
  }
  if (key.length > 1 && key !== 'Process' && key !== 'Unidentified') {
    return null;
  }
  const letter = /^Key([A-Z])$/.exec(code);
  if (letter) {
    return letter[1];
  }
  const digit = !event.shiftKey && /^(?:Digit|Numpad)([0-9])$/.exec(code);
  return digit ? digit[1] : null;
}
