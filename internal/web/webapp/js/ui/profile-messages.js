// SPDX-License-Identifier: BSD-3-Clause
// What the profile dialog says about IAM failures, kept free of DOM dependencies.

// A message the dialog shows: a server text as it came, or a translation key the dialog renders in the current
// language on every render, so a language switch never leaves an earlier language on screen.
export function profileMessage(key, fallback, params = null) {
  return { key, fallback, params };
}

export function profileMessageText(message, translate, lang = 'en') {
  if (!message) return '';
  if (typeof message === 'string') return message;
  let text = translate(message.key, message.fallback);
  for (const [name, value] of Object.entries(message.params || {})) {
    text = text.replace(`{${name}}`, name === 'wait' ? waitText(value, lang) : String(value ?? ''));
  }
  return text;
}

// "40 seconds", "15 minutes", "24 hours", never shorter than the wait.
function waitText(seconds, lang) {
  const [size, unit] = seconds < 60 ? [1, 'second'] : seconds < 3600 ? [60, 'minute'] : [3600, 'hour'];
  return new Intl.NumberFormat(lang, { style: 'unit', unit, unitDisplay: 'long' }).format(Math.ceil(seconds / size));
}

// IAM failures said in the user's language rather than in the service's English text.
const KNOWN_ERRORS = {
  code_not_sent: ['profile.err_code_not_sent', "Couldn't send the code. Try again later."],
  account_exists: ['profile.err_account_exists', 'An account with this email already exists. Sign in with its password.'],
  token_unverifiable: ['profile.err_token_unverifiable', "Couldn't verify the response from the authentication service. Check the service address or try again later."],
  invite_required: ['profile.err_invite_required', 'An invite code is required to create an account.'],
  invite_invalid: ['profile.err_invite_invalid', 'Invalid or already used invite code.'],
  session_changed: ['profile.err_session_changed', 'Your session changed. Refresh and try again.'],
};

// Only Multidex's own code iam_unreachable, or a request that outlived its timeout, means IAM cannot be reached. An
// HTTP 502 by itself does not: IAM answers 502 code_not_sent when a code email could not go out.
export function isProfileUnreachable(err) {
  return err?.code === 'iam_unreachable' || err?.name === 'TimeoutError';
}

// The message for a failed request: a known IAM failure in the user's language, else the server's own text, else the
// dialog's fallback.
export function profileErrorMessage(err, fallbackKey, fallbackText) {
  const known = KNOWN_ERRORS[err?.code];
  if (known) return profileMessage(known[0], known[1]);
  const wait = Number(err?.details?.retry_after);
  if (err?.code === 'too_many_attempts' && wait > 0) {
    return profileMessage('profile.err_too_many_attempts', 'Too many attempts. Try again in {wait}.', { wait });
  }
  const text = typeof err?.message === 'string' ? err.message.trim() : '';
  return text || profileMessage(fallbackKey, fallbackText);
}

// The message for an OAuth flow that ended in "error": by its error_code when Multidex knows it (account_exists:
// an account with this email exists and IAM cannot mail it a code; code_not_sent), else IAM's text.
export function oauthErrorMessage(oauth) {
  const known = KNOWN_ERRORS[oauth?.error_code];
  if (known) return profileMessage(known[0], known[1]);
  const text = typeof oauth?.error === 'string' ? oauth.error.trim() : '';
  return text || profileMessage('profile.err_oauth_failed', 'OAuth sign-in failed.');
}

// The dialog keeps waiting while the browser is out ("pending") and while Multidex exchanges the code the browser
// brought back ("exchanging").
export function oauthWaiting(status) {
  return status === 'pending' || status === 'exchanging';
}
