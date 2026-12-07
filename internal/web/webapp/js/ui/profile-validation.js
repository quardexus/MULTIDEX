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
