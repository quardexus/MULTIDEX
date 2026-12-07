// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// The publisher as people read it: a publisher whose
// package carries a valid Quardexus ID attestation is "@name"; any other is
// shown by its signed name, next to its key fingerprint. Only an account reads
// with "@": whoever signs a package chooses its name, so a signed name never
// starts with one. The host verifies attestations; this only names what it
// reported.
import { bindText } from '../i18n.js';

export function accountUsername(account) {
  return account && typeof account.username === 'string' ? account.username : '';
}

export function publisherAccountText(tr, username) {
  return tr('publisher.account', '@{username}').replace('{username}', username);
}

// plainPublisherName is a signed name as shown: a leading "@" (also the
// full-width and small forms) and spaces or invisible characters before it are
// dropped, so a package signed "@anna" without an attestation reads "anna".
export function plainPublisherName(name) {
  return typeof name === 'string' ? name.replace(/^[\s\p{Cf}@\uFF20\uFE6B]+/u, '') : '';
}

// bindPublisherName keeps node on the account label or the signed name, in
// the current language.
export function bindPublisherName(node, { account, name } = {}) {
  if (!node) return node;
  const username = accountUsername(account);
  node.classList.toggle('publisher-name--account', Boolean(username));
  if (username) node.dataset.publisherAccount = username;
  else delete node.dataset.publisherAccount;
  return bindText(node, tr => (username ? publisherAccountText(tr, username) : (plainPublisherName(name) || tr('sharing.unknown_publisher', 'Unknown publisher'))));
}

// Only the host's verified install-decision DTO may assert signature validity.
// A display name beginning with @ never establishes an account link.
export function bindPublisherVerification(node, { account, signatureVerified = false } = {}) {
  if (!node) return node;
  node.classList.toggle('hidden', !signatureVerified);
  return bindText(node, tr => !signatureVerified ? '' : accountUsername(account)
    ? tr('publisher.signature_account', 'Signature and link to Quardexus ID verified.')
    : tr('publisher.signature_local', 'Signature verified. Not linked to Quardexus ID.'));
}

// Publisher states the host reports (publisher_attestation.go) and what each
// says; attested shows the account itself.
export const PUBLISHER_STATE_TEXT = {
  local: ['publisher.local', 'Local publisher'],
  reauth_required: ['publisher.reauth_required', 'Sign in again to make this device a publisher of your account'],
  username_required: ['publisher.username_required', 'Set a username in Quardexus ID to attest this device'],
  taken: ['publisher.taken', "This device's key belongs to another Quardexus ID account"],
  revoked: ['publisher.revoked', "This device's key was revoked in Quardexus ID"],
  unavailable: ['publisher.unavailable', 'Quardexus ID does not attest publishers yet'],
  untrusted: ['publisher.untrusted', 'This Multidex build cannot check attestations of this Quardexus ID'],
  unreachable: ['publisher.unreachable', 'Quardexus ID is unreachable'],
  failed: ['publisher.failed', "Could not attest this device's key"],
  key_unavailable: ['publisher.key_unavailable', 'The publisher key is unavailable'],
};

// publisherStateText is the sentence for a reported state.
export function publisherStateText(tr, view) {
  if (view?.busy) return tr('publisher.busy', 'Attesting…');
  if (view?.state === 'attested' && view.username) return publisherAccountText(tr, view.username);
  const [key, fallback] = PUBLISHER_STATE_TEXT[view?.state] || PUBLISHER_STATE_TEXT.local;
  return tr(key, fallback);
}

// publisherAction is the one action a state offers: attest now, sign in again
// (a new key needs a fresh sign-in), retry; none where only the account can act.
export function publisherAction(view, signedIn) {
  // A build without attestation keys for its mode has nothing to offer.
  if (!view || view.busy || !signedIn || view.supported === false) return '';
  switch (view.state) {
    case 'reauth_required': return 'reauth';
    case 'unavailable': case 'unreachable': case 'failed': return 'retry';
    case 'local': return 'attest';
    default: return '';
  }
}

export function publisherActionText(tr, action) {
  if (action === 'reauth') return tr('publisher.sign_in_again', 'Sign in again');
  if (action === 'retry') return tr('profile.retry', 'Retry');
  return tr('publisher.attest', 'Attest');
}

// The profile offers a connection only for an existing, unlinked device key.
// A missing publisher or key_unavailable must never advertise creating a key.
export function profilePublisherVisible(view) {
  const connection = profilePublisherConnection(view);
  return Boolean(view && view.state !== 'key_unavailable'
    && !(connection.state === 'attested' && connection.username)
    && Object.hasOwn(PUBLISHER_STATE_TEXT, connection.state));
}

// The vault may retain account A's verified key while B is being connected.
// Keep the actual owner truthful, and use only the host's explicit match flag
// to offer B's connection action. Never compare display usernames.
export function profilePublisherConnection(view) {
  if (view?.account_matches !== false) return view || {};
  return {...view, state: Object.hasOwn(PUBLISHER_STATE_TEXT, view.connection_state) ? view.connection_state : 'local', username: undefined};
}

export function profilePublisherNoteText(tr, view) {
  const connection = profilePublisherConnection(view);
  const notes = [!['local','attested'].includes(connection.state) && !connection.busy ? publisherStateText(tr, connection) : '',
    publisherNoteText(tr, view)];
  return [...new Set(notes.filter(Boolean))].join(' ');
}

export function profilePublisherActionText(tr, action) {
  return action === 'attest'
    ? tr('publisher.connect', 'Connect with my Quardexus ID')
    : publisherActionText(tr, action);
}

// A warning state is one the user should notice (red/amber text in the rows).
export function publisherStateWarns(view) {
  return ['reauth_required', 'username_required', 'taken', 'revoked', 'failed', 'unreachable', 'key_unavailable'].includes(view?.state)
    || (view?.state === 'attested' && view.error_code === 'publisher_key_taken');
}

// publisherNoteText is a second line for an attested publisher: the signed-in
// account is another one than the account the key belongs to.
export function publisherNoteText(tr, view) {
  if (view?.state === 'attested' && view.error_code === 'publisher_key_taken') return tr(...PUBLISHER_STATE_TEXT.taken);
  return '';
}
