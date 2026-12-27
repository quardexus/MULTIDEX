// SPDX-License-Identifier: BSD-3-Clause
import { api, listen } from '../api.js';
import { t } from '../i18n.js';
import { showToast } from '../components/toast.js';
import { createProfilePresentation, profileEffect } from './profile-presentation.js';
import { createProfileActionGate } from './profile-form-state.js';
import { applySwatchStyle, syncProfileAvatarEffect } from './profile-avatar-effect.js';
import { slowAnimations } from './slow-clock.js';
import {
  isProfileUnreachable,
  oauthErrorMessage,
  oauthWaiting,
  profileErrorMessage,
  profileMessage as msg,
  profileMessageText,
} from './profile-messages.js';
import {
  INVITE_CODE_LENGTH,
  USERNAME_MAX_LENGTH,
  extractInviteCode,
  formatHandle,
  formatInviteCodeInput,
  inviteCodeCaret,
  inviteCodeCharsBefore,
  isProfileCode,
  normalizeLoginInput,
  profileMonogram,
  resolveInviteKeyChar,
  resolveUsernameKeyChar,
  sanitizeUsernameInput,
  validateUsername,
} from './profile-validation.js';
import {
  publisherAction,
  profilePublisherActionText,
  profilePublisherVisible,
  profilePublisherConnection,
  profilePublisherNoteText,
  publisherNoteText,
  publisherStateText,
  publisherStateWarns,
} from './publisher-label.js';

const GOOGLE_MARK_SVG =
  '<svg viewBox="0 0 24 24" width="16" height="16" aria-hidden="true">' +
  '<path fill="#4285F4" d="M23.49 12.27c0-.79-.07-1.54-.2-2.27H12v4.3h6.45a5.52 5.52 0 0 1-2.39 3.62v3h3.87c2.26-2.08 3.56-5.15 3.56-8.65z"/>' +
  '<path fill="#34A853" d="M12 24c3.24 0 5.95-1.07 7.93-2.91l-3.87-3c-1.07.72-2.44 1.15-4.06 1.15-3.12 0-5.77-2.11-6.72-4.95H1.28v3.1A12 12 0 0 0 12 24z"/>' +
  '<path fill="#FBBC05" d="M5.28 14.29A7.2 7.2 0 0 1 4.9 12c0-.79.14-1.56.38-2.29V6.61H1.28A12 12 0 0 0 0 12c0 1.94.46 3.77 1.28 5.39l4-3.1z"/>' +
  '<path fill="#EA4335" d="M12 4.76c1.76 0 3.34.61 4.59 1.8l3.44-3.44C17.94 1.19 15.23 0 12 0A12 12 0 0 0 1.28 6.61l4 3.1c.95-2.84 3.6-4.95 6.72-4.95z"/>' +
  '</svg>';

const GENERIC_OAUTH_SVG =
  '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
  '<circle cx="12" cy="12" r="9"/><path d="M3.6 9h16.8M3.6 15h16.8"/><path d="M12 3a13 13 0 0 1 0 18M12 3a13 13 0 0 0 0 18"/>' +
  '</svg>';

const TITLE_CHECK_SVG = '<svg viewBox="0 0 8 8" width="8" height="8" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m1.5 4 1.5 1.5 3.5-3.5"/></svg>';

const AVATAR_CYCLE_INTERVAL_MS = 10000;

const CLOSE_SVG =
  '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true">' +
  '<path d="M6 6l12 12M18 6L6 18"/>' +
  '</svg>';

// Line icons of the account rows and their square actions, drawn on a 24 px grid.
const lineIcon = (paths, size = 15) =>
  `<svg viewBox="0 0 24 24" width="${size}" height="${size}" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${paths}</svg>`;
const MAIL_ICON = lineIcon('<rect x="2.5" y="4.5" width="19" height="15" rx="2"/><path d="m3 7 9 6 9-6"/>');
const KEY_ICON = lineIcon('<circle cx="15.5" cy="8.5" r="5.5"/><circle cx="16.5" cy="7.5" r=".6" fill="currentColor"/><path d="M11.6 12.4 3 21"/><path d="m7 17 2.5 2.5"/><path d="m4.5 19.5 2 2"/>');
const PACKAGE_ICON = lineIcon('<path d="M21 7.5 12 2.5l-9 5v9l9 5 9-5z"/><path d="m3 7.5 9 5 9-5"/><path d="M12 12.5v9"/><path d="m7.5 5 9 5"/>');
const PENCIL_ICON = lineIcon('<path d="M16.6 3.4a2 2 0 0 1 2.8 0l1.2 1.2a2 2 0 0 1 0 2.8L8.5 19.5 3.5 21 5 16z"/><path d="m14.5 5.5 4 4"/>');
const LINK_ICON = lineIcon('<path d="M10 14a4.5 4.5 0 0 0 6.4 0l3.2-3.2a4.5 4.5 0 0 0-6.4-6.4L12 5.6"/><path d="M14 10a4.5 4.5 0 0 0-6.4 0l-3.2 3.2a4.5 4.5 0 0 0 6.4 6.4l1.2-1.2"/>');
const MAIL_CHECK_ICON = lineIcon('<path d="M21.5 12V6.5a2 2 0 0 0-2-2h-15a2 2 0 0 0-2 2v11a2 2 0 0 0 2 2H12"/><path d="m3 7 9 6 9-6"/><path d="m15.5 18.5 2 2 4-4"/>');
const SECTION_CHEVRON_SVG = lineIcon('<path d="m6 9 6 6 6-6"/>');
// Older notifications load once the list is scrolled this close to its end.
const INBOX_NEAR_END_PX = 48;

let state = {
  loaded: false,
  authenticated: false,
  authBaseUrl: '',
  testMode: false,
  offline: false,
  sessionExpired: false,
  // IAM answered, but Multidex could not verify its token: kept separate from an unreachable IAM.
  tokenUnverifiable: false,
  // The session file does not match the session: not saved (signed in) or not removed (signed out).
  sessionStorageError: false,
  sessionFile: '',
  iamReachable: true,
  invitesEnabled: false,
  inviteRequired: false,
  passwordMinLength: 8,
  user: null,
  profileEpoch: 0,
  providers: [],
  oauth: { status: 'idle' },
  // This installation's publisher key as the account sees it.
  publisher: null,
};
// A publisher attestation started from this window: its button shows the wait.
let attestingPublisher = false;

// Active modal view: 'signin' | 'register' | 'verify' | 'forgot' | 'oauth_wait' | 'oauth_username' | 'oauth_link'
// | 'account' | 'verify_email' | 'change_email' | 'password'
let activeView = 'signin';
// The view the dialog last rendered: a rebuild of the same view carries what
// the person is typing (typingToCarry).
let renderedView = '';
let renderedAccountKey = '';
let renderedOAuthFlowId = '';
let invitesExpanded = false;
// The next page of notifications was asked for by scrolling: its placeholders show under the list.
let inboxMoreRequested = false;
const copiedInviteIds = new Set();
const invalidFieldIds = new Set();
let avatarAttemptedUrl = '';
let loadedAvatarUrl = '';
let avatarLoadFailedUrl = '';
let avatarCyclePhase = 'photo';
let avatarCycleTimer = null;
let compactBrandPhase = 'mdx';
let compactBrandTimer = null;
let compactSidebarWasCompact = false;
let verifyEmail = '';
let unknownVerificationEmail = '';
let draftLogin = '';
let draftRegUsername = '';
let draftRegEmail = '';
let draftRegInviteCode = '';
let draftForgotEmail = '';
let draftOAuthUsername = '';
let draftOAuthInviteCode = '';
let draftNewEmail = '';
// Addresses a code was mailed to during an account subview (email verification, email change, password set/change).
let verifyEmailCodeSentTo = '';
let emailChangeTarget = '';
let emailChangeStep = '';
let emailChangeCurrent = '';
let passwordCodeSentTo = '';
// A server text or a msg(key, fallback, params) rendered in the current language on every render.
let pendingError = '';
let pendingNotice = '';
let busy = false;
const formActions = createProfileActionGate();
let currentProfileAction = null;

function profileFormScope() {
  return JSON.stringify([profileAccountKey(), activeView, state.oauth?.flow_id || '']);
}
function beginProfileAction(kind = '') {
  if (busy) return null;
  const action = formActions.begin(profileFormScope());
  if (action) { action.kind = kind; currentProfileAction = action; busy = true; }
  return action;
}
function profileActionCurrent(action, response = null) {
  if (!formActions.current(action, action?.scope)) return false;
  if (action.scope === profileFormScope()) return true;
  // The host may publish our successful sign-in/change or OAuth start before its HTTP reply.
  // Accept that same/current account's snapshot or flow_id, never a reply for another or older session.
  const snap = response?.profile || response;
  if (action.kind === 'logout' && snap?.authenticated === false && !state.authenticated) return true;
  if (action.kind === 'oauth_start' && response?.flow_id && state.oauth?.flow_id === response.flow_id && oauthWaiting(state.oauth?.status)) return true;
  const key = snap?.authenticated && snap.user ? `${snap.auth_base_url || state.authBaseUrl}|${snap.user.id}` : '';
  return Boolean(key && key === profileAccountKey() && (!Number.isSafeInteger(snap.profile_epoch) || snap.profile_epoch >= state.profileEpoch));
}
function finishProfileAction(action) {
  if (formActions.finish(action)) { currentProfileAction = null; busy = false; }
}
function noteProfileIdentityChange(previous) {
  if (previous && previous !== profileAccountKey() && currentProfileAction?.kind !== 'logout') formActions.invalidate();
}
let retryingConnection = false;
let dialogEl = null;
let oauthPollTimer = null;
let providerPollTimer = null;
const PROVIDER_POLL_INTERVAL_MS = 5000;
let previousFocus = null;
let initialized = false;
let titleMenuOpen = false;
let dialogOpenGen = 0;
let pendingTitleFocus = null;
let sseConnections = 0;
let lastReconnectSyncAt = 0;
const RECONNECT_SYNC_COOLDOWN_MS = 2000;
let profileSnapshotRequest = 0;
let profileStateRevision = 0;
let profileSnapshotFlight = null;
const presentation = createProfilePresentation({
  request: api,
  onProfileChanged: () => loadProfile(false),
  onChange: () => {
    renderSidebarButton();
    if (dialogEl?.open && activeView === 'account') {
      const activeEl = document.activeElement;
      const focus = activeEl?.getAttribute('data-profile-focus');
      const action = activeEl?.getAttribute('data-action');
      const fixedFocus = ['mdx-profile-close','mdx-profile-danger-btn'].find(name => activeEl?.classList.contains(name));
      const scroll = dialogEl.querySelector('.mdx-profile-inbox-scroll')?.scrollTop || 0;
      const dialogScroll = dialogEl.scrollTop;
      const returnTitleFocus = Boolean(
        pendingTitleFocus
        && !presentation.state.selectionBusy
        && pendingTitleFocus.openGen === dialogOpenGen
        && state.authenticated
        && String(state.user?.id || '') === pendingTitleFocus.accountKey
        && (!activeEl || activeEl === document.body || activeEl === dialogEl
          || activeEl.classList?.contains('mdx-profile-title-trigger'))
      );
      if (pendingTitleFocus && !presentation.state.selectionBusy) pendingTitleFocus = null;
      renderDialog();
      const list = dialogEl.querySelector('.mdx-profile-inbox-scroll');
      if (list) list.scrollTop = scroll;
      dialogEl.scrollTop = dialogScroll;
      if (returnTitleFocus) {
        dialogEl.querySelector('.mdx-profile-title-trigger')?.focus({ preventScroll: true });
        return;
      }
      const restore = focus
        ? [...dialogEl.querySelectorAll('[data-profile-focus]')].find(n => n.getAttribute('data-profile-focus') === focus) || (focus.startsWith('read-') ? dialogEl.querySelector('[data-profile-focus="notification-view"]') : null)
        : action ? [...dialogEl.querySelectorAll('[data-action]')].find(n => n.getAttribute('data-action') === action)
        : fixedFocus ? dialogEl.querySelector(`.${fixedFocus}`) : null;
      restore?.focus({ preventScroll: true });
    }
  },
});
let sawSignedOut = false;
function syncPresentation() {
  const next = state.authenticated && state.user ? {
    key: `${state.authBaseUrl}|${state.user.id}`,
    epoch: state.profileEpoch,
  } : null;
  if (!next) sawSignedOut = true;
  if (presentation.sync(next)) {
    // A sign-in in this window reads the invites at once: the first open already knows them.
    if (next && sawSignedOut) void presentation.loadInvites();
    titleMenuOpen = false;
    invitesExpanded = false;
    copiedInviteIds.clear();
    if(state.authenticated && ['verify_email','change_email','password','reauth'].includes(activeView)) {
      activeView='account';draftNewEmail='';verifyEmailCodeSentTo='';emailChangeTarget='';emailChangeStep='';emailChangeCurrent='';passwordCodeSentTo='';
    }
  }
}

// The forms are novalidate (red borders instead of browser bubbles), so the
// address must pass the same rule <input type="email"> applies.
const VALID_EMAIL_RE = /^[a-zA-Z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$/;

function validEmail(value) {
  return value.length <= 254 && VALID_EMAIL_RE.test(value);
}

function minPasswordLength() {
  const n = Number(state.passwordMinLength);
  if (!Number.isSafeInteger(n) || n < 8) return 8;
  return Math.min(128, n);
}

function passwordMinPlaceholder() {
  const minLen = minPasswordLength();
  return t('profile.password_min_placeholder', 'At least 8 characters').replace(/8/g, String(minLen));
}

function passwordTooShortMessage(minLen = minPasswordLength()) {
  const m = msg('profile.err_password_short', 'Password must be at least 8 characters.');
  m.minLength = minLen;
  return m;
}

function fieldErrorAttrs(id) {
  return invalidFieldIds.has(id) ? { classSuffix: ' is-invalid', invalid: 'true' } : { classSuffix: '', invalid: null };
}

function clearInvalidFields() {
  invalidFieldIds.clear();
}

function clearInvalidFieldDom(target) {
  if (!target?.id) return;
  invalidFieldIds.delete(target.id);
  target.classList.remove('is-invalid');
  target.removeAttribute('aria-invalid');
  const wrap = target.closest('.mdx-profile-handle-wrap');
  if (wrap) wrap.classList.remove('is-invalid');
}

function showValidationError(message, fieldIds = []) {
  invalidFieldIds.clear();
  for (const id of fieldIds) {
    if (id) invalidFieldIds.add(id);
  }
  pendingError = message;
  pendingNotice = '';
  renderDialog();
  if (dialogEl?.open && fieldIds.length) {
    const first = document.getElementById(fieldIds[0]);
    first?.focus?.({ preventScroll: true });
  }
}

function stopAvatarCycleTimer() {
  if (avatarCycleTimer) {
    clearInterval(avatarCycleTimer);
    avatarCycleTimer = null;
  }
}

function stopCompactBrandTimer() {
  if (compactBrandTimer) {
    clearInterval(compactBrandTimer);
    compactBrandTimer = null;
  }
}

function compactBrandPhases() {
  const avatarUrl = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
  const hasLoadedPhoto = Boolean(avatarUrl && loadedAvatarUrl === avatarUrl && avatarLoadFailedUrl !== avatarUrl);
  return hasLoadedPhoto ? ['mdx', 'photo', 'profile'] : ['mdx', 'profile'];
}

function startCompactBrandTimer() {
  if (compactBrandTimer) return;
  compactBrandTimer = setInterval(() => {
    const sidebar = document.getElementById('sidebar');
    if (!sidebar || !sidebar.classList.contains('side-compact')) {
      stopCompactBrandTimer();
      return;
    }
    const phases = compactBrandPhases();
    const idx = phases.indexOf(compactBrandPhase);
    compactBrandPhase = phases[(idx + 1) % phases.length];
    syncCompactBrandDOM();
  }, AVATAR_CYCLE_INTERVAL_MS);
}

function syncCompactBrandDOM({ reset = false } = {}) {
  const compactBtn = document.getElementById('brandCompactBtn');
  if (!compactBtn) return;
  const sidebar = document.getElementById('sidebar');
  const isCompact = Boolean(sidebar?.classList.contains('side-compact'));
  const signedIn = Boolean(state.authenticated && state.user);
  const avatarUrl = signedIn && state.user?.avatar ? String(state.user.avatar) : '';
  const hasActivePhoto = Boolean(avatarUrl && avatarLoadFailedUrl !== avatarUrl);
  const compactPhoto = compactBtn.querySelector('.brand-compact-photo');
  const compactMonogram = compactBtn.querySelector('.brand-compact-monogram');
  const compactIcon = compactBtn.querySelector('.brand-compact-icon');
  const profileBtn = document.getElementById('brandProfileBtn');

  compactBtn.classList.toggle('is-authenticated', signedIn);
  if (profileBtn) {
    const label = profileBtn.getAttribute('aria-label');
    if (label) compactBtn.setAttribute('aria-label', label);
  }
  if (compactMonogram) {
    if (signedIn) {
      const letter = profileMonogram(state.user);
      compactMonogram.textContent = letter;
      compactMonogram.dataset.letter = letter;
      compactMonogram.hidden = false;
    } else {
      compactMonogram.textContent = '';
      delete compactMonogram.dataset.letter;
      compactMonogram.hidden = true;
    }
  }
  if (compactIcon) compactIcon.style.display = signedIn ? 'none' : '';

  compactBtn.tabIndex = isCompact ? 0 : -1;
  if (!isCompact) {
    stopCompactBrandTimer();
    return;
  }

  if (reset) {
    compactBrandPhase = 'mdx';
    stopCompactBrandTimer();
  }

  if (compactPhoto) {
    if (hasActivePhoto) {
      if (!compactPhoto.dataset.cycleWired) {
        compactPhoto.dataset.cycleWired = '1';
        compactPhoto.addEventListener('load', () => {
          handleAvatarImgReady(compactPhoto.getAttribute('src') || '', compactPhoto);
        });
        compactPhoto.addEventListener('error', () => {
          handleAvatarImgError(compactPhoto.getAttribute('src') || '');
        });
      }
      if (compactPhoto.getAttribute('src') !== avatarUrl) {
        compactPhoto.setAttribute('src', avatarUrl);
      }
      compactPhoto.hidden = false;
      if (compactPhoto.complete && compactPhoto.naturalWidth > 0 && loadedAvatarUrl !== avatarUrl) {
        handleAvatarImgReady(avatarUrl, compactPhoto);
      }
    } else {
      compactPhoto.hidden = true;
      compactPhoto.removeAttribute('src');
    }
  }

  const phases = compactBrandPhases();
  if (!phases.includes(compactBrandPhase)) compactBrandPhase = 'mdx';
  compactBtn.dataset.compactCycle = 'true';
  compactBtn.dataset.compactPhase = compactBrandPhase;
  startCompactBrandTimer();
}

function syncAvatarAlternateDOM() {
  const avatarUrl = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
  const hasActivePhoto = Boolean(avatarUrl && avatarLoadFailedUrl !== avatarUrl);
  const phase = loadedAvatarUrl === avatarUrl && hasActivePhoto ? avatarCyclePhase : 'monogram';
  // Only the dialog frame alternates; the header badge always shows the letter.
  const frame = dialogEl?.querySelector('.mdx-profile-avatar-frame');
  if (frame) {
    if (hasActivePhoto) {
      frame.dataset.avatarCycle = 'true';
      frame.dataset.avatarPhase = phase;
    } else {
      delete frame.dataset.avatarCycle;
      delete frame.dataset.avatarPhase;
      frame.querySelector(':scope > .mdx-profile-card-avatar')?.remove();
    }
  }
  syncCompactBrandDOM();
}

function startAvatarCycleTimer() {
  if (avatarCycleTimer) return;
  avatarCycleTimer = setInterval(() => {
    const avatarUrl = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
    if (!avatarUrl || loadedAvatarUrl !== avatarUrl || avatarLoadFailedUrl === avatarUrl) {
      stopAvatarCycleTimer();
      return;
    }
    avatarCyclePhase = avatarCyclePhase === 'photo' ? 'monogram' : 'photo';
    syncAvatarAlternateDOM();
  }, AVATAR_CYCLE_INTERVAL_MS);
}

function handleAvatarImgReady(url, img) {
  const curUrl = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
  if (!url || url !== curUrl || !img || img.naturalWidth <= 0) return;
  avatarLoadFailedUrl = '';
  if (loadedAvatarUrl !== url) {
    loadedAvatarUrl = url;
    avatarCyclePhase = 'photo';
  }
  startAvatarCycleTimer();
  syncAvatarAlternateDOM();
}

function handleAvatarImgError(url) {
  const curUrl = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
  if (!url || url !== curUrl) return;
  avatarLoadFailedUrl = url;
  if (loadedAvatarUrl === url) loadedAvatarUrl = '';
  stopAvatarCycleTimer();
  syncAvatarAlternateDOM();
}

function syncAvatarTrackState() {
  const url = state.authenticated && state.user?.avatar ? String(state.user.avatar) : '';
  if (!url) {
    stopAvatarCycleTimer();
    avatarAttemptedUrl = '';
    loadedAvatarUrl = '';
    avatarLoadFailedUrl = '';
    avatarCyclePhase = 'photo';
    return;
  }
  if (url !== avatarAttemptedUrl) {
    stopAvatarCycleTimer();
    avatarAttemptedUrl = url;
    loadedAvatarUrl = '';
    avatarLoadFailedUrl = '';
    avatarCyclePhase = 'photo';
  }
}
function profileAccountKey() { return state.authenticated && state.user ? `${state.authBaseUrl}|${state.user.id}` : ''; }

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (value == null || value === false) continue;
    if (key === 'className') node.className = value;
    else if (key === 'textContent') node.textContent = value;
    else if (key === 'innerHTML') node.innerHTML = value;
    else if (key === 'dataset') Object.assign(node.dataset, value);
    else if (key.startsWith('on') && typeof value === 'function') node.addEventListener(key.slice(2).toLowerCase(), value);
    else if (value === true) node.setAttribute(key, '');
    else node.setAttribute(key, String(value));
  }
  for (const child of children) {
    if (child == null || child === false) continue;
    node.append(typeof child === 'string' ? document.createTextNode(child) : child);
  }
  return node;
}

function usernameReason(reason) {
  switch (reason) {
    case 'empty':
      return msg('profile.err_username_required', 'Enter a username.');
    case 'length':
      return msg('profile.err_username_length', 'Username must be 1 to 16 characters.');
    case 'dots':
      return msg('profile.err_username_dots', 'Dots cannot be at the start, end, or doubled.');
    case 'chars':
    default:
      return msg('profile.err_username_chars', 'Use only Latin letters a–z, digits 0–9, and dots.');
  }
}

function usernameReasonText(reason) {
  return profileMessageText(usernameReason(reason), t);
}

function clearDrafts() {
  draftLogin = '';
  draftRegUsername = '';
  draftRegEmail = '';
  draftRegInviteCode = '';
  draftForgotEmail = '';
  draftOAuthUsername = '';
  draftOAuthInviteCode = '';
}

function isOAuthProviderView() {
  return activeView === 'signin' || activeView === 'register' || activeView === 'reauth';
}

function providersKey() {
  return JSON.stringify(state.providers);
}

function stateKeyWithoutProviders(view = activeView) {
  return JSON.stringify({
    view,
    a: state.authenticated,
    t: state.testMode,
    o: state.offline,
    v: state.tokenUnverifiable,
    s: state.sessionStorageError,
    f: state.sessionFile,
    r: state.iamReachable,
    ie: state.invitesEnabled,
    ir: state.inviteRequired,
    pm: state.passwordMinLength,
    u: state.user,
    epoch: state.profileEpoch,
    oa: state.oauth,
    // Publisher state is only rendered on the account view; avoid tearing down
    // active form inputs (e.g. reauth) when a background refresh sees a different publisher state.
    pb: view === 'account' ? state.publisher : null,
  });
}

function patchOAuthSectionInPlace() {
  const view = dialogEl?.querySelector('.mdx-profile-body .mdx-profile-view');
  if (!view) return false;
  view.querySelector(':scope > .mdx-profile-oauth')?.remove();
  const nextOAuth = buildOAuthSection();
  if (nextOAuth) {
    if (activeView === 'reauth') {
      const backBtn = view.querySelector(':scope > .mdx-profile-link-btn');
      view.insertBefore(nextOAuth, backBtn || null);
    } else {
      view.append(nextOAuth);
    }
  }
  snapDialogPosition();
  return true;
}

// A session IAM refused while the dialog shows it (ended on another device) says so on the sign-in view.
function noteSessionEnded(wasAuthenticated) {
  if (wasAuthenticated && !state.authenticated && state.sessionExpired) {
    pendingError = '';
    pendingNotice = msg('profile.session_expired', 'Your session has expired. Please sign in again.');
  }
}

function applySnapshot(snap) {
  if (!snap || typeof snap !== 'object') return;
  profileStateRevision++;
  const prevBaseKey = stateKeyWithoutProviders();
  const prevProviders = providersKey();
  const wasAuthenticated = state.authenticated;
  const previousAccount = profileAccountKey();
  state = {
    loaded: true,
    authenticated: Boolean(snap.authenticated),
    authBaseUrl: snap.auth_base_url || state.authBaseUrl,
    testMode: Boolean(snap.test_mode),
    offline: Boolean(snap.offline),
    sessionExpired: Boolean(snap.session_expired),
    tokenUnverifiable: Boolean(snap.token_unverifiable),
    sessionStorageError: Boolean(snap.session_storage_error),
    sessionFile: snap.session_file || '',
    iamReachable: snap.iam_reachable !== false,
    invitesEnabled: Boolean(snap.invites_enabled),
    inviteRequired: Boolean(snap.invite_required),
    passwordMinLength: Number.isSafeInteger(snap.password_min_length) && snap.password_min_length >= 8
      ? Math.min(128, snap.password_min_length)
      : state.passwordMinLength,
    user: snap.user || null,
    profileEpoch: Number.isSafeInteger(snap.profile_epoch) ? snap.profile_epoch : 0,
    providers: Array.isArray(snap.providers) ? snap.providers : state.providers,
    oauth: snap.oauth || { status: 'idle' },
    publisher: snap.publisher || null,
  };
  noteProfileIdentityChange(previousAccount);
  if (state.authenticated) {
    unknownVerificationEmail = '';
    clearDrafts();
  }
  noteSessionEnded(wasAuthenticated);
  syncPresentation();
  if (state.authenticated && dialogEl?.open) {
    void presentation.loadInvites();
  }
  renderSidebarButton();
  if (dialogEl?.open) {
    const nextBaseKey = stateKeyWithoutProviders();
    const nextProviders = providersKey();
    if (prevBaseKey === nextBaseKey && prevProviders !== nextProviders) {
      // Hot-update third-party OAuth buttons without detaching inputs or disrupting typing/IME.
      if (!(renderedView === activeView && isOAuthProviderView() && !isAuthUnavailable() && patchOAuthSectionInPlace())) {
        renderDialog();
      }
    } else if (prevBaseKey !== nextBaseKey) {
      syncViewFromState();
      renderDialog();
    }
  }
}

function applyProfileEvent(payload) {
  if (!payload || typeof payload !== 'object') return;
  profileStateRevision++;
  const wasAuthenticated = state.authenticated;
  const previousAccount = profileAccountKey();
  state = {
    ...state,
    loaded: true,
    authenticated: Boolean(payload.authenticated),
    authBaseUrl: payload.auth_base_url || state.authBaseUrl,
    testMode: Boolean(payload.test_mode),
    offline: Boolean(payload.offline),
    iamReachable: typeof payload.iam_reachable === 'boolean'
      ? payload.iam_reachable
      : (payload.offline === false ? true : state.iamReachable),
    sessionExpired: Boolean(payload.session_expired),
    tokenUnverifiable: Boolean(payload.token_unverifiable),
    sessionStorageError: Boolean(payload.session_storage_error),
    sessionFile: payload.session_file || '',
    user: payload.user || null,
    profileEpoch: Number.isSafeInteger(payload.profile_epoch) ? payload.profile_epoch : 0,
  };
  noteProfileIdentityChange(previousAccount);
  noteSessionEnded(wasAuthenticated);
  if (!state.authenticated && dialogEl?.open) {
    // Signed out elsewhere (another window, a refused session): the account views give way to sign-in.
    syncViewFromState();
  }
  if (state.authenticated) {
    unknownVerificationEmail = '';
    clearDrafts();
    state.oauth = { status: 'idle' };
    stopOAuthPolling();
    if (['oauth_wait', 'oauth_username', 'oauth_link', 'signin', 'register', 'verify', 'forgot'].includes(activeView)) {
      activeView = 'account';
      pendingError = '';
      pendingNotice = '';
    } else if (activeView === 'verify_email' && state.user?.email_verified) {
      activeView = 'account';
      verifyEmailCodeSentTo = '';
      pendingError = '';
    }
  }
  syncPresentation();
  if (state.authenticated && dialogEl?.open) {
    void presentation.loadInvites();
  }
  renderSidebarButton();
  if (dialogEl?.open) {
    renderDialog();
  }
}

function applyOAuthEvent(oauthPayload) {
  if (!oauthPayload || typeof oauthPayload !== 'object') return;
  const prevFlowId = state.oauth?.flow_id || '';
  if (oauthPayload.flow_id && oauthPayload.flow_id !== prevFlowId) {
    draftOAuthUsername = '';
    draftOAuthInviteCode = '';
  }
  profileStateRevision++;
  state = { ...state, oauth: oauthPayload };
  if (oauthPayload.status === 'username_required') {
    stopOAuthPolling();
    activeView = 'oauth_username';
    pendingError = '';
    pendingNotice = '';
    if (!dialogEl?.open) openProfileDialog();
    else renderDialog();
    return;
  }
  if (oauthPayload.status === 'link_code_required') {
    stopOAuthPolling();
    activeView = 'oauth_link';
    pendingError = '';
    pendingNotice = '';
    if (!dialogEl?.open) openProfileDialog();
    else renderDialog();
    return;
  }
  if (oauthWaiting(oauthPayload.status)) {
    // The browser came back and Multidex is exchanging its code: still waiting.
    // When pending arrives via SSE before the POST /oauth/start reply (or from another tab),
    // move an open dialog into oauth_wait immediately so live progress is visible.
    if (activeView !== 'oauth_wait') {
      activeView = 'oauth_wait';
      startOAuthPolling();
      if (dialogEl?.open) renderDialog();
    }
    return;
  }
  if (oauthPayload.status === 'completed') {
    stopOAuthPolling();
    void loadProfile(false);
    return;
  }
  if (oauthPayload.status === 'error') {
    stopOAuthPolling();
    pendingNotice = '';
    if (oauthPayload.error_code === 'iam_unreachable') {
      state = { ...state, iamReachable: false };
      pendingError = '';
    } else {
      pendingError = oauthErrorMessage(oauthPayload);
    }
    if (activeView === 'oauth_wait') activeView = state.authenticated ? 'reauth' : 'signin';
    if (dialogEl?.open) renderDialog();
    return;
  }
  if (oauthPayload.status === 'idle') {
    stopOAuthPolling();
    if (activeView === 'oauth_wait' || activeView === 'oauth_username' || activeView === 'oauth_link') {
      activeView = state.authenticated ? 'account' : 'signin';
      if (dialogEl?.open) renderDialog();
    }
  }
}

function syncViewFromState() {
  if (state.oauth?.status === 'username_required') {
    activeView = 'oauth_username';
    return;
  }
  if (state.oauth?.status === 'link_code_required') {
    activeView = 'oauth_link';
    return;
  }
  if (oauthWaiting(state.oauth?.status)) {
    activeView = 'oauth_wait';
    startOAuthPolling();
    return;
  }
  if (state.authenticated) {
    if (activeView === 'verify_email' && state.user?.email_verified) {
      verifyEmailCodeSentTo = '';
      activeView = 'account';
      return;
    }
    // An account change in progress keeps its view when the profile refreshes underneath it.
    if (activeView !== 'verify_email' && activeView !== 'change_email' && activeView !== 'password' && activeView !== 'reauth') activeView = 'account';
    return;
  }
  if (['account', 'oauth_wait', 'oauth_username', 'oauth_link', 'verify_email', 'change_email', 'password', 'reauth'].includes(activeView)) {
    activeView = 'signin';
  }
}

let calmBadge = null;
function renderSidebarButton() {
  const btn = document.getElementById('brandProfileBtn');
  if (!btn) return;
  const icon = btn.querySelector('.brand-profile-icon');
  const monogram = btn.querySelector('.brand-profile-monogram');
  const avatar = btn.querySelector('.brand-profile-avatar');
  const testDot = btn.querySelector('.brand-profile-test-dot');

  const signedIn = state.authenticated && state.user;
  const handleText = signedIn ? formatHandle(state.user.username) : '';
  const appearance = presentation.state.appearance;
  const activePackage = signedIn ? presentation.state.activePackage : null;
  const box = btn.querySelector('.brand-profile-box');
  if (box) {
    const nextEffect = signedIn ? profileEffect(appearance?.active_title?.effect_key) : 'none';
    if (box.dataset.profileEffect !== nextEffect) box.dataset.profileEffect = nextEffect;
    syncProfileAvatarEffect(box, activePackage, signedIn ? appearance?.active_title?.swatch : null);
    // Always in sight: at the pace of the screen this small badge took half a processor core.
    if (box.dataset.profileStyled) calmBadge ??= slowAnimations(box);
    else { calmBadge?.(); calmBadge = null; }
  }
  let unread = btn.querySelector('.brand-profile-unread');
  if (!unread) { unread = el('span', { className: 'brand-profile-unread', 'aria-hidden': 'true' }); btn.append(unread); }
  const count = signedIn ? presentation.state.inbox.unread_count : 0;
  unread.hidden = count === 0;
  unread.textContent = count > 99 ? '99+' : String(count);

  syncAvatarTrackState();
  btn.classList.toggle('is-authenticated', Boolean(signedIn));
  btn.classList.toggle('is-test-mode', Boolean(state.testMode));
  btn.classList.toggle('is-offline', Boolean(signedIn && state.offline));

  if (testDot) {
    testDot.hidden = !state.testMode;
  }

  if (signedIn) {
    // No hover tooltip over the avatar; the name stays in the accessible label.
    btn.removeAttribute('title');
    btn.setAttribute('aria-label', `${t('profile.title', 'Profile')}: ${handleText}${count ? `, ${t('profile.notifications', 'Notifications')}: ${count}` : ''}`);

    if (avatar) {
      avatar.hidden = true;
      avatar.removeAttribute('src');
    }
    if (monogram) {
      const letter = profileMonogram(state.user);
      monogram.textContent = letter;
      monogram.dataset.letter = letter;
      monogram.hidden = false;
    }
    if (icon) icon.style.display = 'none';
  } else {
    const baseTitle = state.testMode
      ? `${t('profile.sign_in_title', 'Profile — Sign in')} (${t('profile.test_badge', 'Dev Mode')})`
      : t('profile.sign_in_title', 'Profile — Sign in');
    btn.removeAttribute('title');
    btn.setAttribute('aria-label', baseTitle);
    if (avatar) {
      avatar.hidden = true;
      avatar.removeAttribute('src');
    }
    if (monogram) {
      monogram.textContent = '';
      monogram.hidden = true;
    }
    if (icon) icon.style.display = '';
  }
  syncCompactBrandDOM();
}

export function loadProfile(forceRefresh = false, { refreshProviders = false, _retried = false } = {}) {
  const forceProviders = Boolean(forceRefresh || refreshProviders);
  if (
    profileSnapshotFlight
    && profileSnapshotFlight.revision === profileStateRevision
    && (profileSnapshotFlight.force || !forceRefresh)
    && (profileSnapshotFlight.forceProviders || !forceProviders)
  ) {
    return profileSnapshotFlight.promise;
  }
  const sequence = ++profileSnapshotRequest, revision = profileStateRevision;
  const flight = { force: forceRefresh, forceProviders, revision, promise: null };
  profileSnapshotFlight = flight;
  flight.promise = (async () => {
  try {
    const query = forceRefresh ? '?refresh=1' : (forceProviders ? '?providers=1' : '');
    const snap = await api('GET', `/api/v1/profile${query}`);
    if (sequence !== profileSnapshotRequest) return null;
    if (revision !== profileStateRevision) {
      if (!_retried) return loadProfile(false, { refreshProviders: forceProviders, _retried: true });
      return null;
    }
    applySnapshot(snap);
    return snap;
  } catch (err) {
    if (sequence !== profileSnapshotRequest || revision !== profileStateRevision) return null;
    console.warn('Profile load error:', err);
    // The server answers a snapshot within its own budget; a request that still times out means IAM hangs.
    if (isProfileUnreachable(err)) {
      state = { ...state, loaded: true, iamReachable: false };
      renderSidebarButton();
      if (dialogEl?.open) renderDialog();
    }
    return null;
  } finally {
    if (profileSnapshotFlight === flight) profileSnapshotFlight = null;
  }
  })();
  return flight.promise;
}

function stopOAuthPolling() {
  if (oauthPollTimer) {
    clearInterval(oauthPollTimer);
    oauthPollTimer = null;
  }
}

function stopProviderPolling() {
  if (providerPollTimer) {
    clearInterval(providerPollTimer);
    providerPollTimer = null;
  }
}

function refreshAuthProviders() {
  if (!dialogEl?.open || !isOAuthProviderView() || document.hidden || busy || retryingConnection) return;
  void loadProfile(false, { refreshProviders: true });
}

function syncProviderPolling() {
  if (!dialogEl?.open || !isOAuthProviderView()) {
    stopProviderPolling();
    return;
  }
  if (providerPollTimer) return;
  providerPollTimer = setInterval(refreshAuthProviders, PROVIDER_POLL_INTERVAL_MS);
}

function startOAuthPolling() {
  stopOAuthPolling();
  oauthPollTimer = setInterval(async () => {
    if (!dialogEl?.open || activeView !== 'oauth_wait') {
      stopOAuthPolling();
      return;
    }
    try {
      const oauth = await api('GET', '/api/v1/profile/oauth/status');
      if (oauth && !oauthWaiting(oauth.status)) {
        applyOAuthEvent(oauth);
      }
    } catch (_) {}
  }, 1500);
}

function ensureDialog() {
  if (dialogEl) return dialogEl;
  dialogEl = document.createElement('dialog');
  dialogEl.id = 'mdxProfileDialog';
  dialogEl.className = 'mdx-profile-dialog';
  let backdropPressed = false;
  dialogEl.addEventListener('pointerdown', e => {
    backdropPressed = e.target === dialogEl;
  });
  dialogEl.addEventListener('click', e => {
    if (backdropPressed && e.target === dialogEl) closeProfileDialog();
    backdropPressed = false;
  });
  dialogEl.addEventListener('cancel', e => {
    e.preventDefault();
    closeProfileDialog();
  });
  dialogEl.addEventListener('input', e => {
    if (e.target instanceof HTMLElement && e.target.matches('input,textarea')) {
      clearInvalidFieldDom(e.target);
    }
  });
  // Scroll does not bubble: listen in the capture phase for the inbox box.
  dialogEl.addEventListener('scroll', e => {
    if (e.target instanceof Element && e.target.classList.contains('mdx-profile-inbox-scroll')) maybeLoadMoreNotifications();
  }, { capture: true, passive: true });
  // A web font that arrives late can change the height (WebKit settles document.fonts before such a face loads).
  // The open invites follow the new size in the next frame: resizing inside the observer would loop it.
  let invitesFrame = 0, lastObservedWidth = 0, lastObservedHeight = 0;
  if (typeof ResizeObserver === 'function') new ResizeObserver(entries => {
    const rect = entries?.[0]?.contentRect || dialogEl.getBoundingClientRect();
    const w = Math.round((rect?.width || 0) * 2), h = Math.round((rect?.height || 0) * 2);
    if (w === lastObservedWidth && h === lastObservedHeight) return;
    lastObservedWidth = w; lastObservedHeight = h;
    snapDialogPosition();
    if (!invitesFrame) invitesFrame = requestAnimationFrame(() => { invitesFrame = 0; syncInvitesHeight(); snapDialogPosition(); });
  }).observe(dialogEl);
  document.body.appendChild(dialogEl);
  return dialogEl;
}

function closeProfileDialog() {
  dialogOpenGen += 1;
  // Closing abandons the form, not an already-sent mutation. Its late answer cannot
  // restore this form; the normal profile reconciliation observes the resulting session.
  formActions.invalidate();
  if (unknownVerificationEmail) {
    draftLogin = unknownVerificationEmail;
    activeView = 'signin';
  }
  unknownVerificationEmail = '';
  draftRegInviteCode = '';
  draftOAuthUsername = '';
  draftOAuthInviteCode = '';
  clearInvalidFields();
  copiedInviteIds.clear();
  for (const field of dialogEl?.querySelectorAll('input[type="password"],input[autocomplete="one-time-code"],.mdx-profile-input--code') || []) {
    field.value = '';
  }
  renderedView = '';
  renderedOAuthFlowId = '';
  titleMenuOpen = false;
  pendingTitleFocus = null;
  stopOAuthPolling();
  stopProviderPolling();
  if (dialogEl?.open) dialogEl.close();
  if (previousFocus?.isConnected) {
    previousFocus.focus({ preventScroll: true });
  }
  previousFocus = null;
}

export function openProfileDialog(opener = null) {
  dialogOpenGen += 1;
  previousFocus = opener || document.activeElement;
  pendingError = '';
  pendingNotice = '';
  if (state.sessionExpired && !state.authenticated) {
    pendingNotice = msg('profile.session_expired', 'Your session has expired. Please sign in again.');
  }
  syncViewFromState();
  const dlg = ensureDialog();
  renderDialog();
  if (!dlg.open) {
    try {
      dlg.showModal();
    } catch (_) {}
  }
  snapDialogPosition();
  focusPrimaryControl();
  syncProviderPolling();
  if (state.authenticated) void presentation.loadInvites();
  // Refresh profile / provider list in the background whenever opened (bypassing the
  // provider cache on auth forms so newly toggled OAuth providers appear immediately).
  void loadProfile(false, { refreshProviders: isOAuthProviderView() }).then(() => presentation.refresh({ invites: Boolean(dialogEl?.open) }));
}

function focusPrimaryControl() {
  if (!dialogEl?.open) return;
  const target = dialogEl.querySelector('input:not([type="hidden"]):not(:disabled), button[data-primary-focus]');
  if (target) target.focus({ preventScroll: true });
}

function dialogHeading() {
  switch (activeView) {
    case 'account':
      return t('profile.title', 'Profile');
    case 'register':
      return t('profile.register_tab', 'Create account');
    case 'verify':
    case 'verify_email':
      return t('profile.verify_title', 'Verify email');
    case 'forgot':
      return t('profile.forgot_title', 'Reset password');
    case 'oauth_wait':
      return t('profile.oauth_waiting_title', 'Continue in browser');
    case 'oauth_username':
      return t('profile.oauth_choose_username_title', 'Choose username');
    case 'oauth_link':
      return t('profile.link_title', 'Confirm your email');
    case 'change_email':
      return t('profile.change_email_title', 'Change email');
    case 'reauth':
      return t('publisher.sign_in_again', 'Sign in again');
    case 'password':
      return state.user?.has_password === false
        ? t('profile.set_password', 'Set password')
        : t('profile.change_password', 'Change password');
    case 'signin':
    default:
      return t('profile.sign_in', 'Sign in');
  }
}

function buildOAuthSection() {
  if (!state.providers.length) return null;
  const buttons = state.providers.map(provider => {
    const iconHtml = provider.key === 'google' ? GOOGLE_MARK_SVG : GENERIC_OAUTH_SVG;
    const label = t('profile.continue_with', 'Continue with {provider}').replace('{provider}', provider.title || provider.key);
    return el('button', {
      type: 'button',
      className: 'mdx-profile-oauth-btn',
      disabled: busy,
      dataset: { provider: provider.key },
      onClick: () => void handleStartOAuth(provider.key),
    }, [
      el('span', { className: 'mdx-profile-oauth-icon', innerHTML: iconHtml }),
      el('span', { className: 'mdx-profile-oauth-label', textContent: label }),
    ]);
  });

  const isLoopback = ['127.0.0.1', 'localhost', '[::1]'].includes(window.location?.hostname || '');
  const children = [
    el('div', { className: 'mdx-profile-divider' }, [
      el('span', { textContent: t('profile.or', 'or') }),
    ]),
    el('div', { className: 'mdx-profile-oauth-list' }, buttons),
  ];
  if (!isLoopback) {
    children.push(el('p', {
      className: 'mdx-profile-desc mdx-profile-oauth-local-note',
      textContent: t('profile.oauth_local_only_note', 'Browser sign-in completes on the computer running Multidex.'),
    }));
  }
  return el('div', { className: 'mdx-profile-oauth' }, children);
}

function buildUsernameField({ id, initialValue = '', onChangeValid = null }) {
  const errAttr = fieldErrorAttrs(id);
  const input = el('input', {
    id,
    type: 'text',
    className: `mdx-profile-input mdx-profile-input--handle${errAttr.classSuffix}`,
    'aria-invalid': errAttr.invalid,
    value: sanitizeUsernameInput(initialValue),
    autocomplete: 'username',
    autocapitalize: 'none',
    autocorrect: 'off',
    spellcheck: 'false',
    placeholder: t('profile.username_placeholder', 'username'),
    required: true,
    disabled: busy,
  });

  const feedback = el('div', { className: 'mdx-profile-field-hint' }, [
    t('profile.username_hint', 'a–z, 0–9, dot · 1–16 chars · permanent, cannot be changed later'),
  ]);

  const updateValidation = () => {
    const clean = sanitizeUsernameInput(input.value);
    if (input.value !== clean) {
      const caret = input.selectionStart ?? clean.length;
      input.value = clean;
      try { input.setSelectionRange(Math.min(caret, clean.length), Math.min(caret, clean.length)); } catch (_) {}
    }
    if (!clean) {
      feedback.className = 'mdx-profile-field-hint';
      feedback.textContent = t('profile.username_hint', 'a–z, 0–9, dot · 1–16 chars · permanent, cannot be changed later');
      onChangeValid?.(false, clean);
      return;
    }
    const result = validateUsername(clean);
    if (!result.valid) {
      feedback.className = 'mdx-profile-field-hint is-error';
      feedback.textContent = usernameReasonText(result.reason);
      onChangeValid?.(false, clean);
    } else {
      feedback.className = 'mdx-profile-field-hint is-ok';
      feedback.textContent = t('profile.username_permanent_preview', '{handle} — permanent username')
        .replace('{handle}', formatHandle(result.normalized));
      onChangeValid?.(true, result.normalized);
    }
  };

  input.addEventListener('keydown', e => {
    const mapped = resolveUsernameKeyChar(e);
    if (!mapped) return;
    const start = input.selectionStart ?? input.value.length;
    const end = input.selectionEnd ?? input.value.length;
    const nextLen = input.value.length - (end - start) + 1;
    if (nextLen > USERNAME_MAX_LENGTH) {
      e.preventDefault();
      return;
    }
    if (e.key === mapped) {
      return;
    }
    e.preventDefault();
    input.setRangeText(mapped, start, end, 'end');
    updateValidation();
  });

  input.addEventListener('input', updateValidation);

  const wrapper = el('div', { className: 'mdx-profile-field' }, [
    el('label', { for: id, className: 'mdx-profile-label', textContent: t('profile.username_label', 'Username') }),
    el('div', { className: `mdx-profile-handle-wrap${fieldErrorAttrs(id).classSuffix}` }, [
      el('span', { className: 'mdx-profile-handle-prefix', textContent: '@', 'aria-hidden': 'true' }),
      input,
    ]),
    feedback,
  ]);

  return { wrapper, input, validate: () => validateUsername(input.value) };
}

function buildInviteCodeField({ id, initialValue = '', required = false, onInput = null }) {
  const errAttr = fieldErrorAttrs(id);
  const input = el('input', {
    id,
    type: 'text',
    className: `mdx-profile-input mdx-profile-input--invite${errAttr.classSuffix}`,
    'aria-invalid': errAttr.invalid,
    value: formatInviteCodeInput(initialValue),
    autocomplete: 'off',
    autocapitalize: 'characters',
    autocorrect: 'off',
    spellcheck: 'false',
    maxlength: 64,
    placeholder: t('profile.invite_code_placeholder', 'QX-XXXX-XXXX-XXXX'),
    required: Boolean(required),
    disabled: busy,
  });
  // The user types only letters and digits; the prefix and dashes follow.
  const prefixEnd = () => (input.value.startsWith('QX-') ? 3 : 0);
  const reformat = deleting => {
    const caret = input.selectionStart ?? input.value.length;
    const count = inviteCodeCharsBefore(input.value.slice(0, caret));
    const next = formatInviteCodeInput(input.value, { deleting });
    if (next === input.value) return;
    input.value = next;
    const position = inviteCodeCaret(next, count);
    if (document.activeElement === input) input.setSelectionRange(position, position);
  };
  const insert = text => {
    input.setRangeText(text, input.selectionStart ?? input.value.length, input.selectionEnd ?? input.value.length, 'end');
    input.dispatchEvent(new Event('input', { bubbles: true }));
  };
  // Edits never land inside the QX- prefix.
  const skipPrefix = () => {
    const prefix = prefixEnd(), start = input.selectionStart;
    if (start != null && start < prefix) input.setSelectionRange(prefix, Math.max(prefix, input.selectionEnd));
  };
  input.addEventListener('keydown', e => {
    const mapped = resolveInviteKeyChar(e);
    if (!mapped && e.key !== 'Backspace' && e.key !== 'Delete') return;
    skipPrefix();
    const start = input.selectionStart, end = input.selectionEnd;
    if (start != null && start === end) {
      if (e.key === 'Backspace' && start > 0 && start === prefixEnd()) {
        // Nothing but the prefix before the caret: it goes only with an empty code.
        e.preventDefault();
        if (input.value === 'QX-') {
          input.select();
          insert('');
        }
        return;
      }
      // Step over a dash so Backspace and Delete remove a code character.
      if (e.key === 'Backspace' && input.value[start - 1] === '-') input.setSelectionRange(start - 1, start - 1);
      if (e.key === 'Delete' && input.value[start] === '-') input.setSelectionRange(start + 1, start + 1);
    }
    if (!mapped) return;
    if (start === end && inviteCodeCharsBefore(input.value) >= INVITE_CODE_LENGTH) {
      e.preventDefault();
      return;
    }
    if (e.key.toUpperCase() === mapped) return;
    e.preventDefault();
    insert(mapped);
  });
  input.addEventListener('input', e => {
    if (e.isComposing) return;
    reformat(String(e.inputType || '').startsWith('delete'));
    onInput?.(input.value);
  });
  input.addEventListener('paste', e => {
    const text = e.clipboardData?.getData('text') || '';
    if (!text) return;
    e.preventDefault();
    const code = extractInviteCode(text);
    if (code) input.select();
    else skipPrefix();
    insert(code ? 'QX' + code : text);
  });
  const wrapper = el('div', { className: 'mdx-profile-field' }, [
    el('label', {
      for: id,
      className: 'mdx-profile-label',
      textContent: required
        ? t('profile.invite_code_label', 'Invite code')
        : t('profile.invite_code_optional_label', 'Invite code (optional)'),
    }),
    input,
    el('div', {
      className: 'mdx-profile-field-hint',
      textContent: t('profile.invite_code_hint', 'Enter the invite code from a Quardexus member'),
    }),
  ]);
  return { wrapper, input };
}

function renderSignInView() {
  const loginErr = fieldErrorAttrs('mdxProfileLogin');
  const loginInput = el('input', {
    id: 'mdxProfileLogin',
    type: 'text',
    className: `mdx-profile-input${loginErr.classSuffix}`,
    'aria-invalid': loginErr.invalid,
    value: draftLogin,
    autocomplete: 'username',
    autocapitalize: 'none',
    spellcheck: 'false',
    placeholder: t('profile.login_placeholder', 'email@example.com or @username'),
    required: true,
    disabled: busy,
    onInput: e => { draftLogin = e.target.value; },
  });
  const passErr = fieldErrorAttrs('mdxProfilePassword');
  const passwordInput = el('input', {
    id: 'mdxProfilePassword',
    type: 'password',
    className: `mdx-profile-input${passErr.classSuffix}`,
    'aria-invalid': passErr.invalid,
    autocomplete: 'current-password',
    placeholder: t('profile.password_placeholder', 'Password'),
    required: true,
    disabled: busy,
  });

  const form = el('form', {
    className: 'mdx-profile-form',
    novalidate: true,
    onSubmit: async e => {
      e.preventDefault();
      if (busy) return;
      draftLogin = loginInput.value;
      const login = normalizeLoginInput(draftLogin);
      const password = passwordInput.value;
      if (!login || !password) {
        const bad = [];
        if (!login) bad.push('mdxProfileLogin');
        if (!password) bad.push('mdxProfilePassword');
        showValidationError(msg('profile.err_login_required', 'Enter your email or @username and password.'), bad);
        return;
      }
      clearInvalidFields();
      await handleLogin(login, password);
    },
  }, [
    el('div', { className: 'mdx-profile-field' }, [
      el('label', { for: 'mdxProfileLogin', className: 'mdx-profile-label', textContent: t('profile.login_label', 'Email or @username') }),
      loginInput,
    ]),
    el('div', { className: 'mdx-profile-field' }, [
      el('div', { className: 'mdx-profile-label-row' }, [
        el('label', { for: 'mdxProfilePassword', className: 'mdx-profile-label', textContent: t('profile.password_label', 'Password') }),
        el('button', {
          type: 'button',
          className: 'mdx-profile-link-btn',
          textContent: t('profile.forgot_link', 'Forgot password?'),
          onClick: () => {
            activeView = 'forgot';
            pendingError = '';
            pendingNotice = '';
            clearInvalidFields();
            renderDialog();
            focusPrimaryControl();
          },
        }),
      ]),
      passwordInput,
    ]),
    el('button', {
      type: 'submit',
      className: 'mdx-profile-submit',
      disabled: busy,
      textContent: busy ? t('profile.working', 'Please wait…') : t('profile.sign_in', 'Sign in'),
    }),
  ]);

  const container = el('div', { className: 'mdx-profile-view' }, [form]);
  const oauth = buildOAuthSection();
  if (oauth) container.append(oauth);
  return container;
}

function renderRegisterView() {
  const handleField = buildUsernameField({
    id: 'mdxProfileRegUsername',
    initialValue: draftRegUsername,
    onChangeValid: (_valid, val) => { draftRegUsername = val; },
  });
  const emailErr = fieldErrorAttrs('mdxProfileRegEmail');
  const emailInput = el('input', {
    id: 'mdxProfileRegEmail',
    type: 'email',
    className: `mdx-profile-input${emailErr.classSuffix}`,
    'aria-invalid': emailErr.invalid,
    value: draftRegEmail,
    autocomplete: 'email',
    placeholder: 'name@example.com',
    required: true,
    disabled: busy,
    onInput: e => { draftRegEmail = e.target.value; },
  });
  const minLen = minPasswordLength();
  const passErr = fieldErrorAttrs('mdxProfileRegPassword');
  const passwordInput = el('input', {
    id: 'mdxProfileRegPassword',
    type: 'password',
    className: `mdx-profile-input${passErr.classSuffix}`,
    'aria-invalid': passErr.invalid,
    autocomplete: 'new-password',
    minlength: String(minLen),
    placeholder: passwordMinPlaceholder(),
    required: true,
    disabled: busy,
  });
  const showInviteField = state.invitesEnabled || state.inviteRequired;
  const inviteField = showInviteField ? buildInviteCodeField({
    id: 'mdxProfileRegInviteCode',
    initialValue: draftRegInviteCode,
    required: state.inviteRequired,
    onInput: val => { draftRegInviteCode = val; },
  }) : null;

  const form = el('form', {
    className: 'mdx-profile-form',
    novalidate: true,
    onSubmit: async e => {
      e.preventDefault();
      if (busy) return;
      draftRegUsername = handleField.input.value;
      draftRegEmail = emailInput.value;
      const inviteCode = inviteField ? inviteField.input.value.trim() : '';
      if (inviteField) draftRegInviteCode = inviteField.input.value;
      const check = handleField.validate();
      if (!check.valid) {
        showValidationError(usernameReason(check.reason), ['mdxProfileRegUsername']);
        return;
      }
      const email = emailInput.value.trim().toLowerCase();
      const password = passwordInput.value;
      if (!validEmail(email)) {
        showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'), ['mdxProfileRegEmail']);
        return;
      }
      if (password.length < minPasswordLength()) {
        showValidationError(passwordTooShortMessage(), ['mdxProfileRegPassword']);
        return;
      }
      if (state.inviteRequired && !inviteCode) {
        showValidationError(msg('profile.err_invite_required', 'An invite code is required to create an account.'), ['mdxProfileRegInviteCode']);
        return;
      }
      clearInvalidFields();
      await handleRegister(check.normalized, email, password, inviteCode);
    },
  }, [
    handleField.wrapper,
    el('div', { className: 'mdx-profile-field' }, [
      el('label', { for: 'mdxProfileRegEmail', className: 'mdx-profile-label', textContent: t('profile.email_label', 'Email') }),
      emailInput,
    ]),
    el('div', { className: 'mdx-profile-field' }, [
      el('label', { for: 'mdxProfileRegPassword', className: 'mdx-profile-label', textContent: t('profile.password_label', 'Password') }),
      passwordInput,
    ]),
    inviteField ? inviteField.wrapper : null,
    el('button', {
      type: 'submit',
      className: 'mdx-profile-submit',
      disabled: busy,
      textContent: busy ? t('profile.working', 'Please wait…') : t('profile.register_submit', 'Create account'),
    }),
  ]);

  const container = el('div', { className: 'mdx-profile-view' }, [form]);
  const oauth = buildOAuthSection();
  if (oauth) container.append(oauth);
  return container;
}

function renderVerifyView() {
  const emailErr = fieldErrorAttrs('mdxProfileVerifyEmail');
  const emailInput = el('input', {
    id: 'mdxProfileVerifyEmail',
    type: 'email',
    className: `mdx-profile-input${emailErr.classSuffix}`,
    'aria-invalid': emailErr.invalid,
    value: verifyEmail,
    autocomplete: 'email',
    required: true,
    disabled: busy,
  });
  const verificationCodeInput = codeInput('mdxProfileVerifyCode');

  return el('div', { className: 'mdx-profile-view' }, [
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.verify_desc', 'Enter the verification code sent to your email address.'),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        const email = emailInput.value.trim().toLowerCase();
        verifyEmail = email;
        if (!validEmail(email)) {
          showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'), ['mdxProfileVerifyEmail']);
          return;
        }
        await handleVerifyEmail(email, verificationCodeInput.value.trim());
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileVerifyEmail', className: 'mdx-profile-label', textContent: t('profile.email_label', 'Email') }),
        emailInput,
      ]),
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileVerifyCode', className: 'mdx-profile-label', textContent: t('profile.verify_code_label', 'Verification code') }),
        verificationCodeInput,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.verify_submit', 'Verify and sign in'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.verify_resend', 'Resend code'),
        onClick: () => void handleResendVerification(emailInput.value.trim().toLowerCase()),
      }),
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.back_to_sign_in', 'Back to sign in'),
        onClick: () => {
          draftLogin = emailInput.value.trim().toLowerCase();
          unknownVerificationEmail = '';
          activeView = 'signin';
          pendingError = '';
          pendingNotice = '';
          clearInvalidFields();
          renderDialog();
          focusPrimaryControl();
        },
      }),
    ]),
  ]);
}

function renderForgotView() {
  const emailErr = fieldErrorAttrs('mdxProfileForgotEmail');
  const emailInput = el('input', {
    id: 'mdxProfileForgotEmail',
    type: 'email',
    className: `mdx-profile-input${emailErr.classSuffix}`,
    'aria-invalid': emailErr.invalid,
    value: draftForgotEmail,
    autocomplete: 'email',
    placeholder: 'name@example.com',
    required: true,
    disabled: busy,
    onInput: e => { draftForgotEmail = e.target.value; },
  });

  return el('div', { className: 'mdx-profile-view' }, [
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.forgot_desc', 'Enter your email address and we will send a password reset link.'),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        const email = emailInput.value.trim().toLowerCase();
        if (!validEmail(email)) {
          showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'), ['mdxProfileForgotEmail']);
          return;
        }
        clearInvalidFields();
        await handleForgotPassword(email);
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileForgotEmail', className: 'mdx-profile-label', textContent: t('profile.email_label', 'Email') }),
        emailInput,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.forgot_submit', 'Send reset link'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.back_to_sign_in', 'Back to sign in'),
        onClick: () => {
          activeView = 'signin';
          pendingError = '';
          pendingNotice = '';
          clearInvalidFields();
          renderDialog();
          focusPrimaryControl();
        },
      }),
    ]),
  ]);
}

function renderOAuthWaitView() {
  const authUrl = state.oauth?.authorize_url || '';
  const actions = [];
  if (authUrl) {
    actions.push(el('a', {
      className: 'mdx-profile-secondary-btn',
      href: authUrl,
      target: '_blank',
      rel: 'noopener noreferrer',
      textContent: t('profile.oauth_open_browser', 'Open browser again'),
    }));
  }
  actions.push(el('button', {
    type: 'button',
    className: 'mdx-profile-secondary-btn',
    disabled: busy,
    'data-primary-focus': 'true',
    textContent: t('profile.cancel', 'Cancel'),
    onClick: () => void handleCancelOAuth(),
  }));

  return el('div', { className: 'mdx-profile-view mdx-profile-wait' }, [
    el('div', { className: 'mdx-profile-spinner', 'aria-hidden': 'true' }),
    el('p', {
      className: 'mdx-profile-desc mdx-profile-desc--center',
      textContent: t('profile.oauth_waiting_desc', 'Finish signing in using the system browser window. Multidex will update automatically.'),
    }),
    el('div', { className: 'mdx-profile-actions-row' }, actions),
  ]);
}

function renderOAuthUsernameView() {
  const prof = state.oauth?.profile || {};
  const suggested = draftOAuthUsername || (prof.email ? sanitizeUsernameInput(prof.email.split('@')[0]) : '');
  const handleField = buildUsernameField({
    id: 'mdxProfileOAuthUsername',
    initialValue: suggested,
    onChangeValid: (_valid, val) => { draftOAuthUsername = val; },
  });
  const showInviteField = state.invitesEnabled || state.inviteRequired;
  const inviteField = showInviteField ? buildInviteCodeField({
    id: 'mdxProfileOAuthInviteCode',
    initialValue: draftOAuthInviteCode,
    required: state.inviteRequired,
    onInput: val => { draftOAuthInviteCode = val; },
  }) : null;

  const previewChildren = [];
  if (prof.avatar) {
    previewChildren.push(el('img', {
      className: 'mdx-profile-card-avatar',
      src: prof.avatar,
      alt: '',
      referrerpolicy: 'no-referrer',
    }));
  } else {
    const letter = profileMonogram({ email: prof.email || prof.name || 'U' });
    previewChildren.push(el('span', { className: 'mdx-profile-card-monogram' }, [
      el('span', { className: 'mdx-profile-card-monogram-glyph', dataset: { letter }, textContent: letter }),
    ]));
  }
  previewChildren.push(el('div', { className: 'mdx-profile-card-meta' }, [
    prof.name ? el('div', { className: 'mdx-profile-card-name', textContent: prof.name }) : null,
    prof.email ? el('div', { className: 'mdx-profile-card-sub', textContent: prof.email }) : null,
  ]));

  return el('div', { className: 'mdx-profile-view' }, [
    el('div', { className: 'mdx-profile-oauth-preview' }, previewChildren),
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.oauth_choose_username_desc', 'Choose your permanent @username to finish creating your account.'),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        const inviteCode = inviteField ? inviteField.input.value.trim() : '';
        if (inviteField) draftOAuthInviteCode = inviteField.input.value;
        const check = handleField.validate();
        if (!check.valid) {
          showValidationError(usernameReason(check.reason), ['mdxProfileOAuthUsername']);
          return;
        }
        if (state.inviteRequired && !inviteCode) {
          showValidationError(msg('profile.err_invite_required', 'An invite code is required to create an account.'), ['mdxProfileOAuthInviteCode']);
          return;
        }
        clearInvalidFields();
        await handleCompleteOAuth(state.oauth?.flow_id || '', check.normalized, inviteCode);
      },
    }, [
      handleField.wrapper,
      inviteField ? inviteField.wrapper : null,
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.oauth_complete_submit', 'Complete sign-up'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.back', 'Back'),
        onClick: () => void handleCancelOAuth(),
      }),
    ]),
  ]);
}

function providerTitle(key) {
  const match = state.providers.find(p => p.key === key);
  if (match?.title) return match.title;
  return key ? key.charAt(0).toUpperCase() + key.slice(1) : 'OAuth';
}

function codeInput(id) {
  const errAttr = fieldErrorAttrs(id);
  return el('input', {
    id,
    type: 'text',
    className: `mdx-profile-input mdx-profile-input--code${errAttr.classSuffix}`,
    'aria-invalid': errAttr.invalid,
    inputmode: 'numeric',
    autocomplete: 'one-time-code',
    // Allow surrounding paste whitespace; never truncate a seven-digit code into a valid one.
    maxlength: 64,
    pattern: '\\s*[0-9]{6}\\s*',
    placeholder: '123456',
    required: true,
    disabled: busy,
  });
}

function backToAccountButton() {
  return el('button', {
    type: 'button',
    className: 'mdx-profile-link-btn',
    disabled: busy,
    textContent: t('profile.back_to_profile', 'Back to profile'),
    onClick: () => openAccountView(),
  });
}

function openAccountView() {
  activeView = 'account';
  verifyEmailCodeSentTo = '';
  emailChangeTarget = '';
  emailChangeStep = '';
  emailChangeCurrent = '';
  passwordCodeSentTo = '';
  pendingError = '';
  pendingNotice = '';
  clearInvalidFields();
  renderDialog();
  focusPrimaryControl();
}

function openAccountSubview(view) {
  activeView = view;
  verifyEmailCodeSentTo = '';
  emailChangeTarget = '';
  emailChangeStep = '';
  emailChangeCurrent = '';
  passwordCodeSentTo = '';
  draftNewEmail = '';
  pendingError = '';
  pendingNotice = '';
  clearInvalidFields();
  renderDialog();
  focusPrimaryControl();
  if (view === 'reauth') refreshAuthProviders();
}

// An OAuth sign-in whose email matches an existing account: IAM mailed a code to that account.
function renderOAuthLinkView() {
  const oauth = state.oauth || {};
  const prof = oauth.profile || {};
  const input = codeInput('mdxProfileLinkCode');
  const previewChildren = [];
  if (prof.avatar) {
    previewChildren.push(el('img', { className: 'mdx-profile-card-avatar', src: prof.avatar, alt: '', referrerpolicy: 'no-referrer' }));
  } else {
    const letter = profileMonogram({ email: prof.email || prof.name || 'U' });
    previewChildren.push(el('span', { className: 'mdx-profile-card-monogram' }, [
      el('span', { className: 'mdx-profile-card-monogram-glyph', dataset: { letter }, textContent: letter }),
    ]));
  }
  previewChildren.push(el('div', { className: 'mdx-profile-card-meta' }, [
    prof.name ? el('div', { className: 'mdx-profile-card-name', textContent: prof.name }) : null,
    prof.email ? el('div', { className: 'mdx-profile-card-sub', textContent: prof.email }) : null,
  ]));

  return el('div', { className: 'mdx-profile-view' }, [
    el('div', { className: 'mdx-profile-oauth-preview' }, previewChildren),
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.link_desc', 'An account with this email already exists. Enter the code we sent to {email} to link {provider} to it.')
        .replace('{email}', oauth.email_hint || prof.email || '')
        .replace('{provider}', providerTitle(oauth.provider || prof.provider)),
    }),
    oauth.code_sent === false
      ? el('p', { className: 'mdx-profile-field-hint', textContent: t('profile.link_code_recent', 'A code was sent there a moment ago — enter the latest one.') })
      : null,
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        await handleConfirmLink(oauth.flow_id || '', input.value.trim());
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileLinkCode', className: 'mdx-profile-label', textContent: t('profile.code_label', 'Code from the email') }),
        input,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.link_submit', 'Link and sign in'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.cancel', 'Cancel'),
        onClick: () => void handleCancelOAuth(),
      }),
    ]),
  ]);
}

// The signed-in account verifies its current unverified address with a code mailed there.
function renderAccountVerifyEmailView() {
  const user = state.user || {};
  if (!verifyEmailCodeSentTo) {
    return el('div', { className: 'mdx-profile-view' }, [
      el('p', {
        className: 'mdx-profile-desc',
        textContent: t('profile.verify_email_desc', 'We will send a verification code to {email}.').replace('{email}', user.email || ''),
      }),
      el('form', {
        className: 'mdx-profile-form',
        novalidate: true,
        onSubmit: async e => {
          e.preventDefault();
          if (busy) return;
          await handleRequestAccountEmailVerifyCode();
        },
      }, [
        el('button', {
          type: 'submit',
          className: 'mdx-profile-submit',
          disabled: busy,
          'data-primary-focus': 'true',
          textContent: busy ? t('profile.working', 'Please wait…') : t('profile.send_code', 'Send code'),
        }),
      ]),
      el('div', { className: 'mdx-profile-secondary-row' }, [backToAccountButton()]),
    ]);
  }

  const input = codeInput('mdxProfileVerifyAccountCode');
  return el('div', { className: 'mdx-profile-view' }, [
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.change_email_code_desc', 'Enter the code sent to {email}.').replace('{email}', verifyEmailCodeSentTo),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        await handleConfirmAccountEmailVerification(input.value.trim());
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileVerifyAccountCode', className: 'mdx-profile-label', textContent: t('profile.code_label', 'Code from the email') }),
        input,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.verify_email_submit', 'Verify email'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.resend_code', 'Send the code again'),
        onClick: () => void handleRequestAccountEmailVerifyCode(),
      }),
      backToAccountButton(),
    ]),
  ]);
}

// The signed-in account moves to a new address:
// - accounts with a password confirm their current password + code at the new address;
// - refreshed passwordless OAuth sessions confirm the current inbox first (or re-sign in via OAuth if lost).
function renderChangeEmailView() {
  const user = state.user || {};
  const hasPassword = user.has_password !== false;
  const resetEmailChange = () => {
    emailChangeTarget = '';
    emailChangeStep = '';
    emailChangeCurrent = '';
    pendingError = '';
    pendingNotice = '';
    renderDialog();
    focusPrimaryControl();
  };

  if (!emailChangeTarget) {
    const newEmailErr = fieldErrorAttrs('mdxProfileNewEmail');
    const emailInput = el('input', {
      id: 'mdxProfileNewEmail',
      type: 'email',
      className: `mdx-profile-input${newEmailErr.classSuffix}`,
      'aria-invalid': newEmailErr.invalid,
      value: draftNewEmail,
      autocomplete: 'email',
      placeholder: 'name@example.com',
      required: true,
      disabled: busy,
      onInput: e => { draftNewEmail = e.target.value; },
    });
    const curPassErr = fieldErrorAttrs('mdxProfileEmailCurrentPassword');
    const currentPasswordInput = hasPassword
      ? el('input', {
          id: 'mdxProfileEmailCurrentPassword',
          type: 'password',
          className: `mdx-profile-input${curPassErr.classSuffix}`,
          'aria-invalid': curPassErr.invalid,
          autocomplete: 'current-password',
          placeholder: t('profile.password_placeholder', 'Password'),
          required: true,
          disabled: busy,
        })
      : null;
    const formFields = [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileNewEmail', className: 'mdx-profile-label', textContent: t('profile.new_email_label', 'New email') }),
        emailInput,
      ]),
    ];
    if (currentPasswordInput) {
      formFields.push(el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileEmailCurrentPassword', className: 'mdx-profile-label', textContent: t('profile.current_password_label', 'Current password') }),
        currentPasswordInput,
      ]));
    }
    formFields.push(el('button', {
      type: 'submit',
      className: 'mdx-profile-submit',
      disabled: busy,
      textContent: busy ? t('profile.working', 'Please wait…') : t('profile.send_code', 'Send code'),
    }));
    const desc = hasPassword
      ? t('profile.change_email_desc_password', 'Enter the new address and your current password. We will send a confirmation code to the new address.')
      : t('profile.change_email_desc', 'Enter the new address. We will send a code there to confirm it.');
    return el('div', { className: 'mdx-profile-view' }, [
      el('p', { className: 'mdx-profile-desc', textContent: desc }),
      el('form', {
        className: 'mdx-profile-form',
        novalidate: true,
        onSubmit: async e => {
          e.preventDefault();
          if (busy) return;
          await handleRequestEmailChange(emailInput.value.trim().toLowerCase(), currentPasswordInput ? currentPasswordInput.value : '');
        },
      }, formFields),
      el('div', { className: 'mdx-profile-secondary-row' }, [backToAccountButton()]),
    ]);
  }

  if (emailChangeStep === 'confirm_current') {
    const input = codeInput('mdxProfileCurrentEmailCode');
    const currentAddr = emailChangeCurrent || user.email || '';
    return el('div', { className: 'mdx-profile-view' }, [
      el('p', {
        className: 'mdx-profile-desc',
        textContent: t('profile.change_email_current_code_desc', 'First, enter the code sent to your current email ({email}).').replace('{email}', currentAddr),
      }),
      el('p', {
        className: 'mdx-profile-field-hint',
        textContent: t('profile.change_email_lost_hint', 'Lost access to this email? Sign out and sign in again with your OAuth provider to confirm your identity.'),
      }),
      el('form', {
        className: 'mdx-profile-form',
        novalidate: true,
        onSubmit: async e => {
          e.preventDefault();
          if (busy) return;
          await handleConfirmCurrentEmailChange(input.value.trim());
        },
      }, [
        el('div', { className: 'mdx-profile-field' }, [
          el('label', { for: 'mdxProfileCurrentEmailCode', className: 'mdx-profile-label', textContent: t('profile.code_label', 'Code from the email') }),
          input,
        ]),
        el('button', {
          type: 'submit',
          className: 'mdx-profile-submit',
          disabled: busy,
          textContent: busy ? t('profile.working', 'Please wait…') : t('profile.change_email_continue', 'Continue'),
        }),
      ]),
      el('div', { className: 'mdx-profile-secondary-row' }, [
        el('button', {
          type: 'button',
          className: 'mdx-profile-link-btn',
          disabled: busy,
          textContent: t('profile.change_email_other', 'Use another address'),
          onClick: resetEmailChange,
        }),
        backToAccountButton(),
      ]),
    ]);
  }

  const input = codeInput('mdxProfileEmailCode');
  return el('div', { className: 'mdx-profile-view' }, [
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.change_email_code_desc', 'Enter the code sent to {email}.').replace('{email}', emailChangeTarget),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        await handleConfirmEmailChange(input.value.trim());
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileEmailCode', className: 'mdx-profile-label', textContent: t('profile.code_label', 'Code from the email') }),
        input,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.change_email_submit', 'Change email'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.change_email_other', 'Use another address'),
        onClick: resetEmailChange,
      }),
      backToAccountButton(),
    ]),
  ]);
}

// The signed-in account sets or changes its password with the code mailed to its address.
function renderPasswordView() {
  const user = state.user || {};
  const rawEmail = String(user.email || '').trim();
  const isPlaceholderEmail = !rawEmail || rawEmail.toLowerCase().endsWith('.oauth');
  if (!passwordCodeSentTo && isPlaceholderEmail) {
    return el('div', { className: 'mdx-profile-view' }, [
      el('p', {
        className: 'mdx-profile-desc',
        textContent: t('profile.password_needs_email', 'Add a real email address to your account first so we can send a confirmation code.'),
      }),
      el('button', {
        type: 'button',
        className: 'mdx-profile-submit',
        disabled: busy,
        'data-primary-focus': 'true',
        textContent: t('profile.change_email_title', 'Change email'),
        onClick: () => openAccountSubview('change_email'),
      }),
      el('div', { className: 'mdx-profile-secondary-row' }, [backToAccountButton()]),
    ]);
  }
  if (!passwordCodeSentTo) {
    const desc = user.has_password === false
      ? t('profile.set_password_desc', 'With a password you can also sign in with your @username or email. We will send a confirmation code to {email}.')
      : t('profile.change_password_desc', 'We will send a confirmation code to {email}.');
    return el('div', { className: 'mdx-profile-view' }, [
      el('p', { className: 'mdx-profile-desc', textContent: desc.replace('{email}', user.email || '') }),
      el('form', {
        className: 'mdx-profile-form',
        novalidate: true,
        onSubmit: async e => {
          e.preventDefault();
          if (busy) return;
          await handleRequestPasswordCode();
        },
      }, [
        el('button', {
          type: 'submit',
          className: 'mdx-profile-submit',
          disabled: busy,
          'data-primary-focus': 'true',
          textContent: busy ? t('profile.working', 'Please wait…') : t('profile.send_code', 'Send code'),
        }),
      ]),
      el('div', { className: 'mdx-profile-secondary-row' }, [backToAccountButton()]),
    ]);
  }

  const input = codeInput('mdxProfilePasswordCode');
  const minLen = minPasswordLength();
  const newPassErr = fieldErrorAttrs('mdxProfileNewPassword');
  const passwordInput = el('input', {
    id: 'mdxProfileNewPassword',
    type: 'password',
    className: `mdx-profile-input${newPassErr.classSuffix}`,
    'aria-invalid': newPassErr.invalid,
    autocomplete: 'new-password',
    placeholder: passwordMinPlaceholder(),
    minlength: minLen,
    required: true,
    disabled: busy,
  });
  return el('div', { className: 'mdx-profile-view' }, [
    el('p', {
      className: 'mdx-profile-desc',
      textContent: t('profile.password_code_desc', 'Enter the code sent to {email} and your new password.').replace('{email}', passwordCodeSentTo),
    }),
    el('form', {
      className: 'mdx-profile-form',
      novalidate: true,
      onSubmit: async e => {
        e.preventDefault();
        if (busy) return;
        await handleSetPassword(input.value.trim(), passwordInput.value);
      },
    }, [
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfilePasswordCode', className: 'mdx-profile-label', textContent: t('profile.code_label', 'Code from the email') }),
        input,
      ]),
      el('div', { className: 'mdx-profile-field' }, [
        el('label', { for: 'mdxProfileNewPassword', className: 'mdx-profile-label', textContent: t('profile.new_password_label', 'New password') }),
        passwordInput,
      ]),
      el('button', {
        type: 'submit',
        className: 'mdx-profile-submit',
        disabled: busy,
        textContent: busy ? t('profile.working', 'Please wait…') : t('profile.password_submit', 'Save password'),
      }),
    ]),
    el('div', { className: 'mdx-profile-secondary-row' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-link-btn',
        disabled: busy,
        textContent: t('profile.resend_code', 'Send the code again'),
        onClick: () => void handleRequestPasswordCode(),
      }),
      backToAccountButton(),
    ]),
  ]);
}

function isAuthUnavailable() {
  return !state.authenticated && !state.iamReachable;
}

// Only iam_unreachable and a timed-out request switch the dialog to the unreachable banner; any other failure (a
// 502 code_not_sent included) is shown as an error under a form that stays usable.
function markIfUnreachable(err) {
  if (isProfileUnreachable(err)) {
    state = { ...state, iamReachable: false };
    pendingError = '';
    return true;
  }
  return false;
}

async function handleRetryConnection() {
  if (busy || retryingConnection) return;
  retryingConnection = true;
  pendingError = '';
  renderDialog();
  try {
    await loadProfile(true);
  } finally {
    retryingConnection = false;
    if (dialogEl?.open) {
      renderDialog();
      if (state.iamReachable && !state.offline) focusPrimaryControl();
    }
  }
}

function syncAccountAvatarFrame(avatarFrame, user) {
  syncAvatarTrackState();
  const nextEffect = profileEffect(presentation.state.appearance?.active_title?.effect_key);
  if (avatarFrame.dataset.profileEffect !== nextEffect) {
    avatarFrame.dataset.profileEffect = nextEffect;
  }
  const existingImg = avatarFrame.querySelector(':scope > .mdx-profile-card-avatar');
  const existingMono = avatarFrame.querySelector(':scope > .mdx-profile-card-monogram');
  const frontLayer = avatarFrame.querySelector(':scope > .mdx-profile-avatar-layer--front');
  const ensureMonogram = () => {
    const monogramLetter = profileMonogram(user);
    if (existingMono) {
      const glyph = existingMono.querySelector('.mdx-profile-card-monogram-glyph');
      if (glyph) {
        if (glyph.dataset.letter !== monogramLetter) glyph.dataset.letter = monogramLetter;
        if (glyph.textContent !== monogramLetter) glyph.textContent = monogramLetter;
      }
    } else {
      const mono = el('span', { className: 'mdx-profile-card-monogram' }, [
        el('span', {
          className: 'mdx-profile-card-monogram-glyph',
          dataset: { letter: monogramLetter },
          textContent: monogramLetter,
        }),
      ]);
      if (frontLayer) avatarFrame.insertBefore(mono, frontLayer);
      else avatarFrame.append(mono);
    }
  };
  const avatarUrl = user.avatar ? String(user.avatar) : '';
  const canCyclePhoto = Boolean(avatarUrl && avatarLoadFailedUrl !== avatarUrl);
  if (canCyclePhoto) {
    avatarFrame.dataset.avatarCycle = 'true';
    avatarFrame.dataset.avatarPhase = loadedAvatarUrl === avatarUrl ? avatarCyclePhase : 'monogram';
    ensureMonogram();
    let img = existingImg;
    if (img) {
      if (img.getAttribute('src') !== avatarUrl) img.setAttribute('src', avatarUrl);
    } else {
      img = el('img', {
        className: 'mdx-profile-card-avatar',
        src: avatarUrl,
        alt: '',
        referrerpolicy: 'no-referrer',
      });
      if (frontLayer) avatarFrame.insertBefore(img, frontLayer);
      else avatarFrame.append(img);
    }
    if (img.dataset.cycleWired !== '1') {
      img.dataset.cycleWired = '1';
      img.addEventListener('load', () => {
        handleAvatarImgReady(img.getAttribute('src') || '', img);
      });
      img.addEventListener('error', () => {
        handleAvatarImgError(img.getAttribute('src') || '');
      });
    }
    if (img.complete && img.naturalWidth > 0) {
      handleAvatarImgReady(avatarUrl, img);
    }
  } else {
    delete avatarFrame.dataset.avatarCycle;
    delete avatarFrame.dataset.avatarPhase;
    if (existingImg) existingImg.remove();
    ensureMonogram();
  }
  syncProfileAvatarEffect(
    avatarFrame,
    presentation.state.activePackage,
    presentation.state.appearance?.active_title?.swatch || null,
  );
  return avatarFrame;
}

function renderAccountCardMetaChildren(user) {
  const handle = formatHandle(user.username);
  return [
    el('div', { className: 'mdx-profile-card-handle', textContent: handle }),
    renderProfileTitle(),
  ].filter(Boolean);
}

// An account row: its icon, the label over the value (and a note), then its square actions.
function accountRow({ icon, label, value = null, note = null, actions = [], dataset = {} }) {
  return el('div', { className: 'mdx-profile-info-row', dataset }, [
    el('span', { className: 'mdx-profile-row-icon', 'aria-hidden': 'true', innerHTML: icon }),
    el('div', { className: 'mdx-profile-info-main' }, [
      el('span', { className: 'mdx-profile-info-label', textContent: label }),
      value,
      note,
    ]),
    actions.length ? el('div', { className: 'mdx-profile-info-actions' }, actions) : null,
  ]);
}

function squareAction({ action, icon, label, disabled, blockedHint = null, onClick }) {
  return el('button', {
    type: 'button',
    className: 'mdx-profile-square-btn',
    dataset: { action },
    'aria-label': label,
    title: disabled && blockedHint ? blockedHint : label,
    disabled,
    innerHTML: icon,
    onClick,
  });
}

function renderAccountColumnChildren(user) {
  // Account changes need a session IAM confirms: blocked while IAM is out of reach or its token does not verify.
  const iamDisconnected = state.offline || !state.iamReachable;
  const changesBlocked = busy || iamDisconnected || state.tokenUnverifiable;
  const blockedHint = iamDisconnected
    ? t('profile.iam_unreachable', 'Authentication service is currently unreachable.')
    : state.tokenUnverifiable
      ? t('profile.err_token_unverifiable', "Couldn't verify the response from the authentication service. Check the service address or try again later.")
      : null;
  const rawEmail = String(user.email || '').trim();
  const isPlaceholderEmail = rawEmail.toLowerCase().endsWith('.oauth');
  const emailUnverified = Boolean(rawEmail) && !user.email_verified;
  const canVerifyEmail = emailUnverified && !isPlaceholderEmail;

  const passwordValue = user.has_password === false
    ? el('span', { className: 'mdx-profile-info-value' }, [t('profile.password_not_set', 'Not set')])
    : user.has_password === true
      ? el('span', { className: 'mdx-profile-info-value mdx-profile-info-value--password' }, [
          el('span', { className: 'mdx-profile-password-dots', 'aria-hidden': 'true', textContent: '••••••••' }),
          el('span', { className: 'mdx-profile-sr-only', textContent: t('profile.password_is_set', 'Set') }),
        ])
      : null;

  const rows = [
    accountRow({
      dataset: { row: 'email' },
      icon: MAIL_ICON,
      label: t('profile.email_label', 'Email'),
      value: el('span', { className: 'mdx-profile-info-value' }, [
        el('span', {
          className: emailUnverified ? 'mdx-profile-email--unverified' : null,
          title: emailUnverified ? t('profile.email_unverified_hint', 'Email is not verified') : null,
          textContent: rawEmail || '—',
        }),
      ]),
      actions: [
        canVerifyEmail ? squareAction({
          action: 'verify-email', icon: MAIL_CHECK_ICON, label: t('profile.verify_email_submit', 'Verify email'),
          disabled: changesBlocked, blockedHint, onClick: () => openAccountSubview('verify_email'),
        }) : null,
        squareAction({
          action: 'change-email', icon: PENCIL_ICON, label: t('profile.change_email_submit', 'Change email'),
          disabled: changesBlocked, blockedHint, onClick: () => openAccountSubview('change_email'),
        }),
      ].filter(Boolean),
    }),
    accountRow({
      dataset: { row: 'password' },
      icon: KEY_ICON,
      label: t('profile.password_label', 'Password'),
      value: passwordValue,
      actions: [squareAction({
        action: 'password', icon: PENCIL_ICON,
        label: user.has_password === false ? t('profile.set_password', 'Set password') : t('profile.change_password', 'Change password'),
        disabled: changesBlocked, blockedHint, onClick: () => openAccountSubview('password'),
      })],
    }),
    renderPublisherRow(changesBlocked, blockedHint),
  ];

  return [
    el('div', { className: 'mdx-profile-info-list' }, rows),
    el('div', { className: 'mdx-profile-account-actions' }, [
      el('button', {
        type: 'button',
        className: 'mdx-profile-danger-btn',
        disabled: busy,
        'data-primary-focus': 'true',
        textContent: t('profile.sign_out', 'Sign out'),
        onClick: () => void handleLogout(),
      }),
    ]),
  ];
}

function renderActivityColumnChildren() {
  return [renderProfileInvites(), renderProfileNotifications()].filter(Boolean);
}

// Without invites and notifications (an IAM that has them off) the overview keeps one column.
function renderAccountView(activity) {
  const user = state.user || {};
  const avatarFrame = syncAccountAvatarFrame(el('span', { className: 'mdx-profile-avatar-frame' }), user);
  return el('div', { className: `mdx-profile-view mdx-profile-view--account${activity.length ? '' : ' mdx-profile-view--single'}`, dataset: { profileView: 'account' } }, [
    el('div', { className: 'mdx-profile-account-col' }, [
      el('div', { className: 'mdx-profile-account-card' }, [
        avatarFrame,
        el('div', { className: 'mdx-profile-card-meta' }, renderAccountCardMetaChildren(user)),
      ]),
      ...renderAccountColumnChildren(user),
    ]),
    activity.length ? el('div', { className: 'mdx-profile-activity-col' }, activity) : null,
  ]);
}

function renderProfileTitle() {
  const details = presentation.state;
  if (details.appearance?.enabled === false || (!details.appearance && !details.appearanceError)) return el('div', {className:'mdx-profile-card-sub',textContent:t('profile.role_user','User')});
  const active = details.appearance?.active_title;
  const activePkg = details.activePackage?.title_id === active?.id ? details.activePackage : null;
  const activeSwatch = active?.swatch
    || activePkg?.swatch
    || (activePkg?.style?.values?.color || activePkg?.style?.values?.['color-light']
      ? { color: activePkg.style.values.color || '', light_color: activePkg.style.values['color-light'] || '' }
      : null);
  const blocked = busy || state.offline || !state.iamReachable || state.tokenUnverifiable;
  const trigger = applySwatchStyle(el('button', {
    type: 'button', className: 'mdx-profile-title-trigger',
    'aria-haspopup': 'menu', 'aria-expanded': titleMenuOpen ? 'true' : 'false',
    'aria-controls': 'mdxProfileTitlesMenu', 'data-profile-focus': 'title-trigger',
    'aria-busy': details.selectionBusy ? 'true' : 'false',
    dataset: details.selectionBusy ? { saving: 'true' } : undefined,
    title: t('profile.choose_title', 'Choose a title'), disabled: blocked,
    onClick: () => { titleMenuOpen = !titleMenuOpen; renderDialog(); dialogEl.querySelector('.mdx-profile-title-trigger')?.focus(); },
    onKeydown: event => {
      if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        event.preventDefault(); titleMenuOpen = true; renderDialog();
        const choices = dialogEl.querySelectorAll('.mdx-profile-title-option');
        choices[event.key === 'ArrowUp' ? choices.length - 1 : 0]?.focus();
      }
    },
  }, [
    el('span', { className: 'mdx-profile-title-text', textContent: active?.name || t('profile.role_user', 'User') }),
    el('span', { className: 'mdx-profile-title-chevron', 'aria-hidden': 'true', textContent: '⌄' }),
  ]), activeSwatch);
  const children = [trigger];
  if (titleMenuOpen) {
    const choices = [{id:null,name:t('profile.no_title', 'No title'),effect_key:'none'}, ...(details.appearance?.titles || [])];
    children.push(el('div', {
      id: 'mdxProfileTitlesMenu', className: 'mdx-profile-title-menu', role: 'menu',
      'aria-label': t('profile.choose_title', 'Choose a title'),
      onKeydown: event => {
        const buttons = [...event.currentTarget.querySelectorAll('button:not(:disabled)')];
        const index = buttons.indexOf(document.activeElement);
        if (['ArrowDown','ArrowUp','Home','End'].includes(event.key)) {
          event.preventDefault();
          const target = event.key === 'Home' ? 0 : event.key === 'End' ? buttons.length - 1 : (index + (event.key === 'ArrowDown' ? 1 : -1) + buttons.length) % buttons.length;
          buttons[target]?.focus();
        } else if (event.key === 'Escape') {
          event.preventDefault(); event.stopPropagation(); titleMenuOpen = false; renderDialog(); dialogEl.querySelector('.mdx-profile-title-trigger')?.focus();
        }
      },
    }, [
      details.appearanceLoading && !details.appearance ? el('div', { className: 'mdx-profile-presentation-note', textContent: t('profile.working','Please wait…') }) : null,
      ...choices.map(choice => el('button', {
        type:'button', className:'mdx-profile-title-option', role:'menuitemradio',
        'aria-checked': (details.appearance?.active_title_id || null) === choice.id ? 'true' : 'false',
        'data-profile-focus': `title-${choice.id || 'none'}`, disabled:blocked || !details.appearance,
        onClick: async () => {
          titleMenuOpen = false;
          const openGen = dialogOpenGen;
          const accountKey = state.authenticated ? String(state.user?.id || '') : '';
          pendingTitleFocus = { openGen, accountKey };
          const pending = presentation.select(choice.id);
          if (dialogEl?.open) {
            renderDialog();
            dialogEl.querySelector('.mdx-profile-title-trigger')?.focus({ preventScroll: true });
          }
          await pending;
          if (pendingTitleFocus?.openGen === openGen && pendingTitleFocus?.accountKey === accountKey) {
            pendingTitleFocus = null;
            if (dialogEl?.open && dialogOpenGen === openGen && activeView === 'account'
                && state.authenticated && String(state.user?.id || '') === accountKey) {
              const activeEl = document.activeElement;
              const shouldReturnFocus = !activeEl || activeEl === document.body || activeEl === dialogEl
                || activeEl.classList?.contains('mdx-profile-title-trigger');
              renderDialog();
              if (shouldReturnFocus) {
                dialogEl.querySelector('.mdx-profile-title-trigger')?.focus({ preventScroll: true });
              }
            }
          }
        },
      }, [
        applySwatchStyle(
          el('span', {
            className: 'mdx-profile-title-swatch',
            dataset: { profileEffect: profileEffect(choice.effect_key) },
            'aria-hidden': 'true',
            innerHTML: (details.appearance?.active_title_id || null) === choice.id ? TITLE_CHECK_SVG : '',
          }),
          choice.swatch || null,
        ),
        applySwatchStyle(
          el('span', {className:'mdx-profile-title-option-text',textContent:choice.name}),
          choice.swatch || null,
        ),
      ])),
    ]));
  }
  return el('div', {className:'mdx-profile-title-control'}, children);
}

function formatMaskedInviteCode(hint) {
  const clean = String(hint || '').trim();
  if (!clean) return 'QX-••••-••••-••••';
  if (/^QX-/i.test(clean)) return `${clean}-••••-••••`;
  return `••••-${clean}`;
}

function resetCopyButtonState(btn) {
  if (!btn) return;
  const id = btn.dataset?.inviteCopy;
  if (id) copiedInviteIds.delete(id);
  btn.classList.remove('is-copied');
  const label = btn.querySelector('.mdx-profile-invite-copy-label');
  const text = t('profile.invite_copy', 'Copy');
  if (label) label.textContent = text;
  else btn.textContent = text;
}

async function copyInviteCode(code, btn = null) {
  if (!code) return;
  try {
    let copied = false;
    if (navigator.clipboard?.writeText) {
      try {
        await navigator.clipboard.writeText(code);
        copied = true;
      } catch (_) {
        copied = false;
      }
    }
    if (!copied) {
      const area = document.createElement('textarea');
      area.value = code;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      const host = dialogEl?.open ? dialogEl : document.body;
      host.append(area);
      area.focus({ preventScroll: true });
      area.select();
      copied = document.execCommand('copy');
      area.remove();
      if (!copied) throw new Error('copy_failed');
    }
    if (btn) {
      const id = btn.dataset?.inviteCopy;
      if (id) copiedInviteIds.add(id);
      btn.classList.add('is-copied');
      const label = btn.querySelector('.mdx-profile-invite-copy-label');
      const copiedText = t('profile.invite_copied', 'Copied');
      if (label) label.textContent = copiedText;
      else btn.textContent = copiedText;
    }
  } catch (_) {
    showToast(t('profile.invite_copy_failed', 'Could not copy invite code'), 'error');
  }
}

// Per account: the profile showed invites, so a reopened one keeps the block while they reload.
const INVITES_SEEN_KEY = 'mdx.profile.invites-seen.v1';
function seenInvites() {
  try { return JSON.parse(localStorage.getItem(INVITES_SEEN_KEY) || '{}') || {}; } catch { return {}; }
}
function rememberInvites(inv) {
  const key = profileAccountKey();
  if (!key) return;
  const seen = seenInvites();
  const before = JSON.stringify(seen[key] ?? null);
  if (inv.enabled !== false && inv.member) seen[key] = { wave: inv.grants_wave_name || null };
  else delete seen[key];
  if (JSON.stringify(seen[key] ?? null) === before) return;
  try { localStorage.setItem(INVITES_SEEN_KEY, JSON.stringify(seen)); } catch { /* storage may be unavailable */ }
}
function rememberedInvites() {
  const key = profileAccountKey();
  const seen = key ? seenInvites()[key] : null;
  return seen ? { enabled: true, member: true, grants_wave_name: seen.wave, pending: true } : null;
}

function renderProfileInvites() {
  const details = presentation.state;
  if (details.invites) rememberInvites(details.invites);
  const inv = details.invites || (details.invitesError ? null : rememberedInvites());
  const blocked = busy || state.offline || !state.iamReachable || state.tokenUnverifiable;
  if (!inv) {
    if (!details.invitesError) return null;
    return el('section', { className: 'mdx-profile-invites', 'aria-label': t('profile.invites_title', 'Invites') }, [
      el('div', { className: 'mdx-profile-invites-heading' }, [
        el('h3', { className: 'mdx-profile-invites-title', textContent: t('profile.invites_title', 'Invites') }),
        el('button', {
          type: 'button',
          className: 'mdx-profile-link-btn',
          'data-profile-focus': 'refresh-invites',
          disabled: blocked || details.invitesLoading,
          textContent: t('profile.refresh_notifications', 'Refresh'),
          onClick: () => void presentation.loadInvites({ force: true }),
        }),
      ]),
      el('div', {
        className: 'mdx-profile-presentation-error',
        role: 'status',
        textContent: t('profile.invites_unavailable', 'Invites are currently unavailable.'),
      }),
    ]);
  }
  if (inv.enabled === false || !inv.member) return null;

  const waveBadgeText = inv.grants_wave_name
    ? inv.grants_wave_name
    : t('profile.invites_no_title_wave', 'No title');
  const waveBadgeClass = inv.grants_wave_name
    ? 'mdx-profile-invites-wave'
    : 'mdx-profile-invites-wave mdx-profile-invites-wave--plain';
  const showInvitesRefresh = Boolean(
    details.invitesError || details.inbox.enabled === false || (details.inbox.enabled == null && !details.inboxError),
  );

  const toggleBtn = el('button', {
    type: 'button',
    className: 'mdx-profile-invites-toggle',
    'data-profile-focus': 'toggle-invites',
    'aria-expanded': invitesExpanded ? 'true' : 'false',
    'aria-controls': 'mdxProfileInvitesBody',
    onClick: () => {
      invitesExpanded = !invitesExpanded;
      if (!invitesExpanded) copiedInviteIds.clear();
      renderDialog();
      dialogEl?.querySelector('[data-profile-focus="toggle-invites"]')?.focus({ preventScroll: true });
    },
  }, [
    el('span', { className: 'mdx-profile-invites-title', textContent: t('profile.invites_title', 'Invites') }),
    el('span', { className: waveBadgeClass, dataset: { invitesWave: inv.grants_wave_name || 'none' }, textContent: waveBadgeText }),
    el('span', { className: 'mdx-profile-invites-chevron', 'aria-hidden': 'true', innerHTML: SECTION_CHEVRON_SVG }),
  ]);

  const headingNodes = [toggleBtn];
  if (showInvitesRefresh) {
    headingNodes.push(el('button', {
      type: 'button',
      className: 'mdx-profile-link-btn',
      'data-profile-focus': 'refresh-invites',
      disabled: blocked || details.invitesLoading,
      textContent: t('profile.refresh_notifications', 'Refresh'),
      onClick: () => void presentation.loadInvites({ force: true }),
    }));
  }

  const bodyNodes = [];
  if (details.invitesError) {
    bodyNodes.push(el('div', {
      className: 'mdx-profile-presentation-error',
      role: 'status',
      textContent: t('profile.invites_unavailable', 'Invites are currently unavailable.'),
    }));
  }

  if (inv.pending) {
    bodyNodes.push(el('p', { className: 'mdx-profile-presentation-note', role: 'status', textContent: t('profile.working', 'Please wait…') }));
  } else if (!inv.unlocked) {
    const req = Math.max(1, inv.required_days || 7);
    const cur = Math.min(req, Math.max(0, inv.online_days || 0));
    const pct = Math.round((cur / req) * 100);
    const progressNote = inv.grants_wave_name
      ? t('profile.invites_locked_wave_note', 'Sign in on {days} distinct UTC days to unlock 3 {wave} invites.')
          .replace('{days}', String(req))
          .replace('{wave}', inv.grants_wave_name)
      : t('profile.invites_locked_plain_note', 'Sign in on {days} distinct UTC days to unlock 3 invites (registration access without a Wave title).')
          .replace('{days}', String(req));

    // One segment per day; a long requirement would make them too thin, so it gets one bar.
    let meter;
    if (req <= 14) {
      meter = Array.from({ length: req }, (_, day) => el('span', { className: `mdx-profile-invites-bar-segment${day < cur ? ' is-done' : ''}` }));
    } else {
      const fill = el('div', { className: 'mdx-profile-invites-bar-fill' });
      fill.style.width = `${pct}%`;
      meter = [fill];
    }

    bodyNodes.push(el('div', { className: 'mdx-profile-invites-progress', dataset: { invitesState: 'locked' } }, [
      el('div', { className: 'mdx-profile-invites-progress-row' }, [
        el('span', { textContent: t('profile.invites_progress_label', 'Active days') }),
        el('span', { className: 'mdx-profile-invites-days' }, [
          `${cur} `,
          el('span', { className: 'mdx-profile-invites-days-of', textContent: `/ ${req}` }),
        ]),
      ]),
      el('div', {
        className: `mdx-profile-invites-bar${req <= 14 ? ' mdx-profile-invites-bar--days' : ''}`,
        role: 'progressbar',
        'aria-label': t('profile.invites_progress_label', 'Active days'),
        'aria-valuemin': '0',
        'aria-valuemax': String(req),
        'aria-valuenow': String(cur),
      }, meter),
      el('p', { className: 'mdx-profile-invites-note', textContent: progressNote }),
    ]));
  } else {
    const unlockedNote = inv.grants_wave_name
      ? t('profile.invites_unlocked_wave_note', 'Each invite grants access and the {wave} title upon registration.')
          .replace('{wave}', inv.grants_wave_name)
      : t('profile.invites_unlocked_plain_note', 'Each invite grants access to register (no Wave title for generation 10+).');
    bodyNodes.push(el('p', { className: 'mdx-profile-invites-note', textContent: unlockedNote }));

    const locale = document.documentElement.lang || undefined;
    bodyNodes.push(el('div', { className: 'mdx-profile-invites-list', role: 'list', dataset: { invitesState: 'unlocked' } }, inv.invites.map(item => {
      const isRedeemed = item.status === 'redeemed';
      const isRevoked = item.status === 'revoked';
      const isActive = item.status === 'active';
      const codeDisplay = isActive && item.code ? item.code : formatMaskedInviteCode(item.code_hint);

      const metaChildren = [];
      if (item.grants_wave_name) {
        metaChildren.push(el('span', { textContent: item.grants_wave_name }));
      }
      if (isRedeemed) {
        if (item.redeemed_by_username) {
          metaChildren.push(el('span', {
            className: 'mdx-profile-invite-handle',
            textContent: formatHandle(item.redeemed_by_username),
          }));
        }
        if (item.redeemed_at) {
          metaChildren.push(el('time', {
            dateTime: item.redeemed_at,
            textContent: new Date(item.redeemed_at).toLocaleString(locale, { dateStyle: 'medium', timeStyle: 'short' }),
          }));
        }
      }

      const isCopied = isActive && item.code && copiedInviteIds.has(item.id);
      const trailing = isActive && item.code
        ? el('button', {
            type: 'button',
            className: `mdx-profile-invite-copy${isCopied ? ' is-copied' : ''}`,
            'data-profile-focus': `copy-invite-${item.id}`,
            dataset: { inviteCopy: item.id },
            onClick: e => void copyInviteCode(item.code, e.currentTarget),
            onMouseleave: e => resetCopyButtonState(e.currentTarget),
            onPointerleave: e => resetCopyButtonState(e.currentTarget),
          }, [
            el('span', {
              className: 'mdx-profile-invite-copy-label',
              textContent: isCopied ? t('profile.invite_copied', 'Copied') : t('profile.invite_copy', 'Copy'),
            }),
          ])
        : el('span', {
            className: `mdx-profile-invite-status mdx-profile-invite-status--${item.status}`,
            textContent: isRedeemed
              ? t('profile.invite_status_redeemed', 'Redeemed')
              : isRevoked
                ? t('profile.invite_status_revoked', 'Revoked')
                : t('profile.invite_status_active', 'Active'),
          });

      return el('div', {
        className: `mdx-profile-invite-row${isRedeemed ? ' is-redeemed' : ''}${isRevoked ? ' is-revoked' : ''}`,
        role: 'listitem',
        dataset: { inviteId: item.id, inviteStatus: item.status },
      }, [
        el('div', { className: 'mdx-profile-invite-main' }, [
          el('div', { className: 'mdx-profile-invite-code-line' }, [
            el('span', {
              className: `mdx-profile-invite-code${isActive && item.code ? '' : ' mdx-profile-invite-code--masked'}`,
              textContent: codeDisplay,
            }),
          ]),
          metaChildren.length ? el('div', { className: 'mdx-profile-invite-meta' }, metaChildren) : null,
        ]),
        trailing,
      ]);
    })));
  }

  return el('section', { className: 'mdx-profile-invites', 'aria-label': t('profile.invites_title', 'Invites') }, [
    el('div', { className: 'mdx-profile-invites-heading' }, headingNodes),
    el('div', { id: 'mdxProfileInvitesBody', className: 'mdx-profile-invites-body', hidden: !invitesExpanded }, bodyNodes),
  ]);
}

// Card-shaped placeholders: the first load of a view, or older notifications on their way.
function notificationSkeleton(className, dataset) {
  return el('div', {
    className,
    role: 'status',
    'aria-busy': 'true',
    'aria-label': t('profile.working', 'Please wait…'),
    dataset,
  }, [
    el('div', { className: 'mdx-profile-notification-skeleton', 'aria-hidden': 'true' }),
    el('div', { className: 'mdx-profile-notification-skeleton', 'aria-hidden': 'true' }),
  ]);
}

function renderProfileNotifications() {
  const details = presentation.state;
  // Shown from the start: a section appearing with the first answer would push the dialog down.
  if (details.inbox.enabled === false) return null;
  const readBlocked = busy || state.tokenUnverifiable;
  const unread = details.inbox.unread_count;
  const heading = el('div', { className: 'mdx-profile-inbox-heading' }, [
    el('h3', { id: 'mdxProfileInboxTitle', className: 'mdx-profile-inbox-title', textContent: t('profile.notifications', 'Notifications') }),
    el('span', { className: 'mdx-profile-unread-count', hidden: unread === 0, textContent: String(unread), 'aria-label': t('profile.unread', 'Unread') }),
    el('button', {
      type: 'button', className: 'mdx-profile-link-btn mdx-profile-inbox-history', 'data-profile-focus': 'notification-view',
      textContent: details.inboxMode === 'history' ? t('profile.show_unread_notifications', 'Show unread') : t('profile.all_notifications', 'View all'),
      onClick: () => {
        void presentation.viewNotifications(details.inboxMode === 'history' ? 'unread' : 'history');
        // The other list starts from its top.
        const box = dialogEl?.querySelector('.mdx-profile-inbox-scroll');
        if (box) box.scrollTop = 0;
      },
    }),
  ]);
  // One fixed-height box holds every state, so loading, an empty inbox and a long list never resize the dialog.
  const box = [];
  const empty = !details.inbox.notifications.length;
  // Placeholders only before a view's first answer; later refreshes keep what is shown.
  if (!details.inboxReady && !details.inboxError && empty) {
    box.push(notificationSkeleton('mdx-profile-inbox-list is-loading', { inboxSkeleton: 'true' }));
  } else if (empty && !details.inboxError) {
    box.push(el('p', { className: 'mdx-profile-presentation-note', textContent: t('profile.no_notifications', 'You are all caught up.') }));
  }
  if (!empty) box.push(el('div', { className: 'mdx-profile-inbox-list', role: 'list' }, details.inbox.notifications.map(item => el('article', {
    className: `mdx-profile-notification${item.read_at ? '' : ' is-unread'}`, role: 'listitem', dataset: { notificationId: item.id },
  }, [
    el('p', { className: 'mdx-profile-notification-text', textContent: item.text }),
    el('div', { className: 'mdx-profile-notification-meta' }, [
      el('time', { dateTime: item.created_at, textContent: new Date(item.created_at).toLocaleString(document.documentElement.lang || undefined, { dateStyle: 'medium', timeStyle: 'short' }) }),
      !item.read_at ? el('button', {
        type: 'button', className: 'mdx-profile-link-btn mdx-profile-notification-read', 'data-profile-focus': `read-${item.id}`,
        disabled: readBlocked, 'aria-disabled': String(readBlocked), textContent: t('profile.mark_read', 'Mark as read'),
        onClick: () => void presentation.read(item.id),
      }) : null,
    ]),
  ]))));
  if (!empty && inboxMoreRequested && details.inboxLoading) box.push(notificationSkeleton('mdx-profile-inbox-more', { inboxMore: 'true' }));
  if (details.inboxError) box.push(el('div', { className: 'mdx-profile-presentation-error', role: 'status', textContent: t('profile.notifications_unavailable', 'Notifications are currently unavailable.') }));
  return el('section', { className: 'mdx-profile-inbox' }, [
    heading,
    el('div', {
      className: 'mdx-profile-inbox-scroll', role: 'region', tabindex: '0', 'aria-labelledby': 'mdxProfileInboxTitle',
      'data-profile-focus': 'notifications-box', 'aria-busy': details.inboxLoading ? 'true' : null,
    }, box),
  ]);
}

// Older notifications follow by next_cursor once the list is scrolled near its end, or is too short to scroll.
// A failed page waits for the next refresh instead of retrying in a loop.
function maybeLoadMoreNotifications() {
  if (!dialogEl?.open || activeView !== 'account' || !state.authenticated) return;
  const details = presentation.state;
  if (!details.inbox.next_cursor || details.inboxLoading || details.inboxError) return;
  if (busy || state.offline || !state.iamReachable || state.tokenUnverifiable) return;
  const box = dialogEl.querySelector('.mdx-profile-inbox-scroll');
  if (!box?.clientHeight || box.scrollHeight - box.scrollTop - box.clientHeight > INBOX_NEAR_END_PX) return;
  inboxMoreRequested = true;
  void presentation.more().finally(() => { inboxMoreRequested = false; });
}

// Keeps the inbox box itself when the account view re-renders, so a scroll in progress is not cut off.
function patchActivityColumn(column, next) {
  const oldInbox = column.querySelector(':scope > .mdx-profile-inbox');
  const oldBox = oldInbox?.querySelector(':scope > .mdx-profile-inbox-scroll');
  const nextInbox = next.find(node => node.classList.contains('mdx-profile-inbox'));
  const nextBox = nextInbox?.querySelector(':scope > .mdx-profile-inbox-scroll');
  if (!oldBox || !nextBox) {
    column.replaceChildren(...next);
    return;
  }
  for (const child of [...column.children]) if (child !== oldInbox) child.remove();
  for (const node of next) if (node !== nextInbox) column.insertBefore(node, oldInbox);
  for (const child of [...oldInbox.children]) if (child !== oldBox) child.remove();
  for (const node of [...nextInbox.children]) if (node !== nextBox) oldInbox.insertBefore(node, oldBox);
  if (nextBox.hasAttribute('aria-busy')) oldBox.setAttribute('aria-busy', 'true');
  else oldBox.removeAttribute('aria-busy');
  oldBox.replaceChildren(...nextBox.childNodes);
}

// Open invites never make the popup taller: the activity column scrolls instead, on phones the whole popup.
function syncInvitesHeight() {
  if (!dialogEl) return;
  const column = dialogEl.querySelector('.mdx-profile-view--account > .mdx-profile-activity-col');
  const columnScroll = column?.scrollTop || 0, dialogScroll = dialogEl.scrollTop;
  if (column) {
    column.classList.remove('mdx-profile-activity-col--scroll');
    column.style.removeProperty('--mdx-profile-activity-height');
    column.style.paddingInlineEnd = '';
  }
  dialogEl.classList.remove('mdx-profile-dialog--fixed');
  dialogEl.style.removeProperty('--mdx-profile-dialog-height');
  const body = column?.querySelector('.mdx-profile-invites-body:not([hidden])');
  if (!body || !dialogEl.open) return;
  const extra = outerHeight(body);
  const view = column.parentElement, account = view.querySelector(':scope > .mdx-profile-account-col');
  if (account && getComputedStyle(view).gridTemplateColumns.trim().split(/\s+/).length > 1) {
    const open = naturalHeight(column), closed = Math.max(naturalHeight(account), open - extra);
    if (open > closed + 0.5) {
      const padding = parseFloat(getComputedStyle(column).paddingInlineEnd) || 0;
      column.style.setProperty('--mdx-profile-activity-height', `${closed}px`);
      column.classList.add('mdx-profile-activity-col--scroll');
      // The scrollbar takes the column's padding, so the cards keep their width.
      const bar = column.offsetWidth - column.clientWidth;
      if (bar > 0) column.style.paddingInlineEnd = `${Math.max(0, padding - bar)}px`;
      column.scrollTop = columnScroll;
    }
  } else {
    const style = getComputedStyle(dialogEl);
    const content = [...dialogEl.children].reduce((sum, node) => sum + outerHeight(node), 0);
    const closed = content - extra + (parseFloat(style.borderTopWidth) || 0) + (parseFloat(style.borderBottomWidth) || 0);
    if (dialogEl.getBoundingClientRect().height > closed + 0.5) {
      dialogEl.style.setProperty('--mdx-profile-dialog-height', `${closed}px`);
      dialogEl.classList.add('mdx-profile-dialog--fixed');
    }
  }
  dialogEl.scrollTop = dialogScroll;
}

function outerHeight(node) {
  const style = getComputedStyle(node);
  return node.getBoundingClientRect().height + (parseFloat(style.marginTop) || 0) + (parseFloat(style.marginBottom) || 0);
}

// A grid item's own height, not stretched to its row.
function naturalHeight(node) {
  const alignSelf = node.style.alignSelf;
  node.style.alignSelf = 'start';
  const height = node.getBoundingClientRect().height;
  node.style.alignSelf = alignSelf;
  return height;
}

function snapDialogPosition() {
  if (!dialogEl?.open) return;
  dialogEl.style.marginTop = '';
  dialogEl.style.marginBottom = '';
  const height = dialogEl.getBoundingClientRect().height;
  if (!height) return;
  const top = Math.max(16, Math.round((window.innerHeight - height) / 2));
  dialogEl.style.marginTop = `${top}px`;
  dialogEl.style.marginBottom = 'auto';
}

function renderDialog() {
  if (!dialogEl) return;
  const typing = typingToCarry();
  const preserveScroll=renderedView===activeView && renderedAccountKey===profileAccountKey();
  const dialogScroll=preserveScroll?dialogEl.scrollTop:0;
  const inboxScroll=preserveScroll?dialogEl.querySelector('.mdx-profile-inbox-scroll')?.scrollTop||0:0;
  const activityScroll=preserveScroll?dialogEl.querySelector('.mdx-profile-activity-col')?.scrollTop||0:0;
  const headerChildren = [
    el('div', { className: 'mdx-profile-header-title' }, [
      el('h2', { id: 'mdxProfileDialogTitle', className: 'mdx-profile-title', textContent: dialogHeading() }),
      state.testMode
        ? el('span', {
            className: 'mdx-profile-pill mdx-profile-pill--test',
            title: state.authBaseUrl,
            textContent: t('profile.test_badge', 'Dev Mode'),
          })
        : null,
    ]),
    el('button', {
      type: 'button',
      className: 'mdx-profile-close',
      'aria-label': t('modal.close', 'Close'),
      innerHTML: CLOSE_SVG,
      onClick: closeProfileDialog,
    }),
  ];

  const unavailable = isAuthUnavailable();
  const showUnreachableBanner = unavailable || (state.authenticated && (!state.iamReachable || state.offline));
  // A token IAM issued but Multidex could not verify is handled separately, never shown as an outage.
  const showUnverifiableBanner = !showUnreachableBanner && state.authenticated && state.tokenUnverifiable;
  const bodyChildren = [];
  if (showUnreachableBanner || showUnverifiableBanner) {
    bodyChildren.push(el('div', {
      className: 'mdx-profile-alert mdx-profile-alert--warn mdx-profile-alert--action',
      role: 'alert',
      dataset: { banner: showUnreachableBanner ? 'unreachable' : 'unverifiable' },
    }, [
      el('span', {
        className: 'mdx-profile-alert-text',
        textContent: showUnreachableBanner
          ? t('profile.iam_unreachable', 'Authentication service is currently unreachable.')
          : t('profile.err_token_unverifiable', "Couldn't verify the response from the authentication service. Check the service address or try again later."),
      }),
      el('button', {
        type: 'button',
        className: 'mdx-profile-retry-btn',
        dataset: { action: 'retry-iam' },
        disabled: retryingConnection,
        'data-primary-focus': unavailable ? 'true' : null,
        textContent: retryingConnection ? t('profile.working', 'Please wait…') : t('profile.retry', 'Retry'),
        onClick: () => void handleRetryConnection(),
      }),
    ]));
  }
  if (activeView === 'account' && !showUnreachableBanner && (presentation.state.appearanceError || presentation.state.selectionError)) {
    bodyChildren.push(el('div', {
      className: 'mdx-profile-alert mdx-profile-alert--warn mdx-profile-alert--action',
      role: 'alert', dataset: { banner: 'titles' },
    }, [
      el('span', {className:'mdx-profile-alert-text',textContent:t('profile.titles_unavailable','Titles could not be updated.')}),
      el('button', {
        type:'button',className:'mdx-profile-retry-btn','data-profile-focus':'retry-titles',
        textContent:t('profile.retry','Retry'),disabled:busy || presentation.state.appearanceLoading || presentation.state.selectionBusy,
        onClick:()=>void presentation.refresh({force:true}),
      }),
    ]));
  }
  if (state.sessionStorageError) {
    // The session file does not match: not saved while signed in, or left on disk after Sign out.
    bodyChildren.push(el('div', {
      className: 'mdx-profile-alert mdx-profile-alert--warn',
      role: 'alert',
      dataset: { banner: 'storage' },
      textContent: state.authenticated
        ? t('profile.err_session_not_saved', "Signed in, but the session couldn't be saved on this computer: after a restart you will need to sign in again.")
        : t('profile.err_session_not_removed', "Signed out, but the saved session couldn't be removed from this computer. Delete this file: {path}")
          .replace('{path}', state.sessionFile || ''),
    }));
  }
  if (pendingError) {
    const errorText = pendingError?.minLength
      ? profileMessageText(pendingError, t).replace(/8/g, String(pendingError.minLength))
      : profileMessageText(pendingError, t);
    bodyChildren.push(el('div', { className: 'mdx-profile-alert mdx-profile-alert--error', role: 'alert', textContent: errorText }));
  }
  if (pendingNotice) {
    bodyChildren.push(el('div', { className: 'mdx-profile-alert mdx-profile-alert--info', role: 'status', textContent: profileMessageText(pendingNotice, t) }));
  }

  const verificationUnknown = activeView === 'verify' && Boolean(unknownVerificationEmail);
  if (verificationUnknown) bodyChildren.push(el('div', {
    className: 'mdx-profile-alert mdx-profile-alert--info mdx-profile-alert--action',
    role: 'status', dataset: { verificationRecovery: 'true' },
  }, [
    el('span', { className: 'mdx-profile-alert-text', textContent: t('profile.verify_unknown', 'Verification may have completed, but its response was lost. Sign in with your email and password to continue.') }),
    el('button', {
      type: 'button', className: 'mdx-profile-retry-btn', disabled: busy,
      dataset: { action: 'verification-signin' }, textContent: t('profile.sign_in', 'Sign in'),
      onClick: () => {
        if (busy) return;
        draftLogin = unknownVerificationEmail; unknownVerificationEmail = '';
        activeView = 'signin'; pendingError = ''; pendingNotice = '';
        renderDialog(); focusPrimaryControl();
      },
    }),
  ]));

  const canPatchAccount = preserveScroll && activeView === 'account' && !unavailable && !verificationUnknown;
  const existingHeader = canPatchAccount ? dialogEl.querySelector(':scope > .mdx-profile-header') : null;
  const existingBody = canPatchAccount ? dialogEl.querySelector(':scope > .mdx-profile-body') : null;
  const existingView = existingBody?.querySelector(':scope > .mdx-profile-view[data-profile-view="account"]') || null;
  const existingAccountCol = existingView?.querySelector(':scope > .mdx-profile-account-col') || null;
  const existingActivityCol = existingView?.querySelector(':scope > .mdx-profile-activity-col') || null;
  const existingCard = existingAccountCol?.querySelector(':scope > .mdx-profile-account-card') || null;
  const existingAvatarFrame = existingCard?.querySelector(':scope > .mdx-profile-avatar-frame') || null;
  const existingCardMeta = existingCard?.querySelector(':scope > .mdx-profile-card-meta') || null;

  const activity = activeView === 'account' && !unavailable && !verificationUnknown ? renderActivityColumnChildren() : [];
  dialogEl.setAttribute('aria-labelledby', 'mdxProfileDialogTitle');
  // The signed-in overview is the wide two-column dialog; every other view keeps the narrow one.
  dialogEl.classList.toggle('mdx-profile-dialog--account', activity.length > 0);
  if (existingHeader && existingBody && existingView && Boolean(existingActivityCol) === (activity.length > 0) && existingCard && existingAvatarFrame && existingCardMeta) {
    // Keep the live account card and avatar frame mounted in place so dropdown
    // toggles, notification updates and backend refreshes never restart CSS animations.
    existingHeader.replaceChildren(...headerChildren);
    for (const child of Array.from(existingBody.children)) {
      if (child !== existingView) child.remove();
    }
    for (const alert of bodyChildren) {
      existingBody.insertBefore(alert, existingView);
    }
    const user = state.user || {};
    syncAccountAvatarFrame(existingAvatarFrame, user);
    existingCardMeta.replaceChildren(...renderAccountCardMetaChildren(user));
    for (const child of Array.from(existingAccountCol.children)) {
      if (child !== existingCard) child.remove();
    }
    existingAccountCol.append(...renderAccountColumnChildren(user));
    if (existingActivityCol) patchActivityColumn(existingActivityCol, activity);
  } else {
    const surfaceChildren = [];
    if (!state.authenticated && (activeView === 'signin' || activeView === 'register')) {
      surfaceChildren.push(el('div', { className: 'mdx-profile-tabs', role: 'tablist' }, [
        el('button', {
          type: 'button',
          role: 'tab',
          'aria-selected': String(activeView === 'signin'),
          className: `mdx-profile-tab${activeView === 'signin' ? ' is-active' : ''}`,
          disabled: unavailable,
          textContent: t('profile.sign_in', 'Sign in'),
          onClick: () => {
            activeView = 'signin';
            pendingError = '';
            pendingNotice = '';
            clearInvalidFields();
            renderDialog();
            focusPrimaryControl();
            refreshAuthProviders();
          },
        }),
        el('button', {
          type: 'button',
          role: 'tab',
          'aria-selected': String(activeView === 'register'),
          className: `mdx-profile-tab${activeView === 'register' ? ' is-active' : ''}`,
          disabled: unavailable,
          textContent: t('profile.register_tab', 'Create account'),
          onClick: () => {
            activeView = 'register';
            pendingError = '';
            pendingNotice = '';
            clearInvalidFields();
            renderDialog();
            focusPrimaryControl();
            refreshAuthProviders();
          },
        }),
      ]));
    }

    switch (activeView) {
      case 'account':
        surfaceChildren.push(renderAccountView(activity));
        break;
      case 'register':
        surfaceChildren.push(renderRegisterView());
        break;
      case 'verify':
        surfaceChildren.push(renderVerifyView());
        break;
      case 'forgot':
        surfaceChildren.push(renderForgotView());
        break;
      case 'oauth_wait':
        surfaceChildren.push(renderOAuthWaitView());
        break;
      case 'oauth_username':
        surfaceChildren.push(renderOAuthUsernameView());
        break;
      case 'oauth_link':
        surfaceChildren.push(renderOAuthLinkView());
        break;
      case 'verify_email':
        surfaceChildren.push(renderAccountVerifyEmailView());
        break;
      case 'change_email':
        surfaceChildren.push(renderChangeEmailView());
        break;
      case 'password':
        surfaceChildren.push(renderPasswordView());
        break;
      case 'reauth':
        surfaceChildren.push(renderReauthView());
        break;
      case 'signin':
      default:
        surfaceChildren.push(renderSignInView());
        break;
    }

    if (unavailable || verificationUnknown) {
      bodyChildren.push(el('fieldset', {
        className: 'mdx-profile-surface is-unreachable',
        disabled: true,
        'aria-disabled': 'true',
      }, surfaceChildren));
    } else {
      bodyChildren.push(...surfaceChildren);
    }

    dialogEl.replaceChildren(
      el('div', { className: 'mdx-profile-header' }, headerChildren),
      el('div', { className: 'mdx-profile-body' }, bodyChildren),
    );
  }
  dialogEl.setAttribute('aria-busy', String(busy));
  // Freeze navigation/resend controls too: changing a form while its mutation is
  // unresolved must not start a second action or discard the visible submitted values.
  if (busy) for (const control of dialogEl.querySelectorAll('.mdx-profile-body input,.mdx-profile-body textarea,.mdx-profile-body select,.mdx-profile-body button')) control.disabled = true;
  restoreTyping(typing);
  renderedView = activeView;
  renderedAccountKey = profileAccountKey();
  renderedOAuthFlowId = state.oauth?.flow_id || '';
  syncInvitesHeight();
  snapDialogPosition();
  syncProviderPolling();
  dialogEl.scrollTop=dialogScroll;
  const inbox=dialogEl.querySelector('.mdx-profile-inbox-scroll');if(inbox)inbox.scrollTop=inboxScroll;
  const activityCol=dialogEl.querySelector('.mdx-profile-activity-col');if(activityCol)activityCol.scrollTop=activityScroll;
  // After this render settles: a list too short to scroll asks for its next page at once.
  if (activeView === 'account') queueMicrotask(maybeLoadMoreNotifications);
}

// Keep the same form's values through pending, error, language and background
// renders. Disabled submitted inputs are carried too, so waiting does
// not blank the form. Values only live in the current DOM and this synchronous
// render; another view/account/OAuth flow and closing the dialog discard sensitive inputs.
function typingToCarry() {
  const oauthView = activeView === 'oauth_username' || activeView === 'oauth_link';
  if (!dialogEl?.open || renderedView !== activeView || renderedAccountKey !== profileAccountKey()
      || (oauthView && renderedOAuthFlowId !== (state.oauth?.flow_id || ''))) return null;
  const fields = [...dialogEl.querySelectorAll('input,textarea')]
    .filter(input => input.id && !input.readOnly && ['text','password','email','search','tel','number','textarea'].includes(input.type))
    .map(input => [input.id, input.type, input.value]);
  const active = document.activeElement;
  const focused = active && active !== dialogEl && dialogEl.contains(active) && active.id ? active.id : '';
  const focusKey=dialogEl.contains(active)?active?.getAttribute('data-profile-focus'):null;
  const action=dialogEl.contains(active)?active?.getAttribute('data-action'):null;
  const fixedFocus = dialogEl.contains(active)
    ? ['mdx-profile-close','mdx-profile-danger-btn'].find(name => active?.classList?.contains(name)) || null
    : null;
  return fields.length || focused || focusKey || action || fixedFocus ? { fields, focused, focusKey, action, fixedFocus, start:active?.selectionStart,end:active?.selectionEnd } : null;
}

function restoreTyping(typing) {
  if (!typing) return;
  for (const [id, type, value] of typing.fields) {
    const input = dialogEl.querySelector(`#${CSS.escape(id)}`);
    if (input?.type === type && !input.readOnly) input.value = value;
  }
  const field = typing.focused ? dialogEl.querySelector(`#${CSS.escape(typing.focused)}`)
    : typing.focusKey ? [...dialogEl.querySelectorAll('[data-profile-focus]')].find(node=>node.getAttribute('data-profile-focus')===typing.focusKey)
    : typing.action ? [...dialogEl.querySelectorAll('[data-action]')].find(node=>node.getAttribute('data-action')===typing.action)
    : typing.fixedFocus ? dialogEl.querySelector(`.${typing.fixedFocus}`) : null;
  if (!field || field.disabled) return;
  field.focus({ preventScroll: true });
  if (['text', 'password', 'email', 'search'].includes(field.type)) {
    try { field.setSelectionRange(typing.start ?? field.value.length, typing.end ?? field.value.length); } catch { /* no caret here */ }
  }
}

// ── Publisher ───────────────────────────────────────────────────────────────

// applyPublisherEvent follows the attestation of this device's key; only the
// account view shows it, so other views (a form being typed) are left alone.
function applyPublisherEvent(payload) {
  if (!payload || typeof payload !== 'object') return;
  profileStateRevision++;
  state = { ...state, publisher: payload };
  // Settings (provider-settings.js) shows the same state without its own stream.
  document.dispatchEvent(new CustomEvent('mdx:publisher-attestation', { detail: payload }));
  if (dialogEl?.open && activeView === 'account') renderDialog();
}

function renderPublisherRow(changesBlocked, blockedHint) {
  const view = state.publisher;
  if (!profilePublisherVisible(view)) {
    const note = publisherNoteText(t, view);
    return note ? accountRow({
      dataset: { row: 'publisher-warning' },
      icon: PACKAGE_ICON,
      label: t('publisher.local', 'Local publisher'),
      note: el('div', { className: 'mdx-profile-info-note mdx-profile-info-note--warn', role: 'status', textContent: note }),
    }) : null;
  }
  const busyNow = attestingPublisher || Boolean(view.busy);
  const connection = profilePublisherConnection(view);
  const action = publisherAction({ ...connection, busy: false }, state.authenticated);
  const warns = publisherStateWarns(connection) || publisherStateWarns(view);
  const note = profilePublisherNoteText(t, {...view,busy:busyNow});
  // A key held by another account names its owner; otherwise this device's key is not linked yet.
  const value = view.account_matches === false
    ? el('span', { className: 'mdx-profile-info-value', textContent: publisherStateText(t, { ...view, busy: false }) })
    : busyNow
      ? el('span', { className: 'mdx-profile-info-value', role: 'status', textContent: t('publisher.connecting', 'Connecting…') })
      : el('span', { className: 'mdx-profile-info-value', textContent: t('publisher.not_linked', 'Not linked to your account') });
  const actionBlocked = changesBlocked && action !== 'reauth';
  return accountRow({
    dataset: { row: 'publisher', publisherState: view.state || 'local' },
    icon: PACKAGE_ICON,
    label: view.account_matches === false ? t('publisher.label', 'Publisher') : t('publisher.local', 'Local publisher'),
    value,
    note: note ? el('div', { className: `mdx-profile-info-note${warns ? ' mdx-profile-info-note--warn' : ''}`, role: warns ? 'status' : null, textContent: note }) : null,
    actions: action ? [squareAction({
      action: `publisher-${action}`, icon: LINK_ICON, label: profilePublisherActionText(t, action),
      disabled: busyNow || busy || actionBlocked, blockedHint: actionBlocked ? blockedHint : null,
      onClick: () => (action === 'reauth' ? openAccountSubview('reauth') : void handleAttestPublisher()),
    })] : [],
  });
}

async function handleAttestPublisher() {
  if (attestingPublisher || state.publisher?.busy || busy || !profilePublisherVisible(state.publisher)) return;
  attestingPublisher = true;
  if (dialogEl?.open) renderDialog();
  try {
    const view = await api('POST', '/api/v1/profile/publisher');
    state = { ...state, publisher: view };
    document.dispatchEvent(new CustomEvent('mdx:publisher-attestation', { detail: view }));
    if (view?.state === 'attested' && view.username && view.account_matches !== false && !view.error_code) {
      showToast(t('publisher.attested_toast', 'This device publishes as {label}').replace('{label}', publisherStateText(t, view)), 'success');
    } else if (view?.error_code === 'not_signed_in') {
      showToast(t('publisher.not_signed_in', 'Sign in to Quardexus ID first'), 'info');
    }
  } catch (err) {
    showToast(profileMessageText(profileErrorMessage(err, 'publisher.failed', "Could not attest this device's key"), t), 'error');
  } finally {
    attestingPublisher = false;
    if (dialogEl?.open) renderDialog();
  }
}

// renderReauthView signs the same account in again: binding a new publisher
// key needs a sign-in of the last minutes (IAM: reauth_required).
function renderReauthView() {
  const handle = formatHandle(state.user?.username);
  const loginErr = fieldErrorAttrs('mdxProfileReauthLogin');
  const loginInput = el('input', {
    id: 'mdxProfileReauthLogin',
    type: 'text',
    className: `mdx-profile-input${loginErr.classSuffix}`,
    'aria-invalid': loginErr.invalid,
    value: state.user?.username ? handle : (state.user?.email || ''),
    autocomplete: 'username',
    autocapitalize: 'none',
    spellcheck: 'false',
    required: true,
    disabled: busy,
  });
  const passErr = fieldErrorAttrs('mdxProfileReauthPassword');
  const passwordInput = el('input', {
    id: 'mdxProfileReauthPassword',
    type: 'password',
    className: `mdx-profile-input${passErr.classSuffix}`,
    'aria-invalid': passErr.invalid,
    autocomplete: 'current-password',
    placeholder: t('profile.password_placeholder', 'Password'),
    required: true,
    disabled: busy,
  });
  const form = el('form', {
    className: 'mdx-profile-form',
    novalidate: true,
    onSubmit: async e => {
      e.preventDefault();
      if (busy) return;
      const login = normalizeLoginInput(loginInput.value);
      const password = passwordInput.value;
      if (!login || !password) {
        const bad = [];
        if (!login) bad.push('mdxProfileReauthLogin');
        if (!password) bad.push('mdxProfileReauthPassword');
        showValidationError(msg('profile.err_login_required', 'Enter your email or @username and password.'), bad);
        return;
      }
      clearInvalidFields();
      await handleLogin(login, password, true);
    },
  }, [
    el('p', { className: 'mdx-profile-desc', dataset: { note: 'reauth' }, textContent: t('publisher.reauth_required', 'Sign in again to make this device a publisher of your account') }),
    el('div', { className: 'mdx-profile-field' }, [
      el('label', { for: 'mdxProfileReauthLogin', className: 'mdx-profile-label', textContent: t('profile.login_label', 'Email or @username') }),
      loginInput,
    ]),
    el('div', { className: 'mdx-profile-field' }, [
      el('label', { for: 'mdxProfileReauthPassword', className: 'mdx-profile-label', textContent: t('profile.password_label', 'Password') }),
      passwordInput,
    ]),
    el('button', {
      type: 'submit',
      className: 'mdx-profile-submit',
      disabled: busy,
      textContent: busy ? t('profile.working', 'Please wait…') : t('profile.sign_in', 'Sign in'),
    }),
  ]);
  const container = el('div', { className: 'mdx-profile-view' }, [form]);
  const oauth = buildOAuthSection();
  if (oauth) container.append(oauth);
  container.append(backToAccountButton());
  return container;
}

// openPublisherReauth opens the profile on the sign-in-again view (or the
// sign-in itself when the session is gone).
export function openPublisherReauth(opener = null) {
  openProfileDialog(opener);
  if (state.authenticated) {
    activeView = 'reauth';
    pendingError = '';
    pendingNotice = '';
    renderDialog();
    focusPrimaryControl();
    refreshAuthProviders();
  }
}

// ── API Actions ──────────────────────────────────────────────────────────────

// A finished sign-in closes the dialog, unless the session could not be saved on this computer: then the account
// view stays open with that warning, which closing would hide.
function finishSignIn(snap) {
  applySnapshot(snap);
  activeView = 'account';
  showToast(t('profile.signed_in_toast', 'Signed in as {handle}').replace('{handle}', formatHandle(snap?.user?.username)), 'success');
  if (state.sessionStorageError) {
    if (dialogEl?.open) renderDialog();
    return;
  }
  closeProfileDialog();
}

async function handleLogin(login, password, reauth = false) {
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/login', { login, password });
    if (!profileActionCurrent(action, snap)) return;
    if (reauth) {
      // A fresh sign-in lets Quardexus ID bind this device's key; the account
      // view stays open and follows the attestation (publisher_attestation).
      applySnapshot(snap);
      activeView = 'account';
      if (dialogEl?.open) renderDialog();
      return;
    }
    finishSignIn(snap);
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      // Unreachable banner + disabled form surface take over.
    } else if (err?.code === 'email_not_verified') {
      verifyEmail = err.details?.email || (login.includes('@') ? login : '');
      activeView = 'verify';
      pendingError = '';
      pendingNotice = msg('profile.verify_required_notice', 'Please verify your email to finish signing in.');
    } else {
      pendingError = profileErrorMessage(err, 'profile.err_sign_in_failed', 'Sign-in failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleRegister(username, email, password, inviteCode = '') {
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const payload = inviteCode ? { username, email, password, invite_code: inviteCode } : { username, email, password };
    const res = await api('POST', '/api/v1/profile/register', payload);
    if (!profileActionCurrent(action, res)) return;
    if (res?.verification_required) {
      verifyEmail = res.email || email;
      activeView = 'verify';
      pendingNotice = msg('profile.verify_sent_notice', 'A verification code has been sent to {email}.', { email: verifyEmail });
    } else if (res?.profile) {
      finishSignIn(res.profile);
    }
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      if (err?.code === 'invite_required') {
        state = { ...state, invitesEnabled: true, inviteRequired: true };
        void loadProfile(false);
      }
      pendingError = profileErrorMessage(err, 'profile.err_register_failed', 'Registration failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleVerifyEmail(email, code) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfileVerifyCode']);
    return;
  }
  clearInvalidFields();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/verify-email', { email, code });
    if (!profileActionCurrent(action, snap)) return;
    finishSignIn(snap);
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      // The code may already be consumed at IAM. Reconcile the local session once;
      // never replay verification or mail a new code to discover account state.
      unknownVerificationEmail = email;
      // A profile read started before verification is not its reconciliation.
      profileStateRevision++;
      await loadProfile(false);
    } else {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleResendVerification(email) {
  if (!email) {
    showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'), ['mdxProfileVerifyEmail']);
    return;
  }
  clearInvalidFields();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    await api('POST', '/api/v1/profile/resend-verification', { email });
    if (!profileActionCurrent(action)) return;
    pendingNotice = msg('profile.verify_resent_notice', 'If this email is registered and unverified, a new code has been sent.');
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Could not resend code.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleForgotPassword(email) {
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    await api('POST', '/api/v1/profile/forgot-password', email ? { email } : {});
    if (!profileActionCurrent(action)) return;
    pendingNotice = msg('profile.forgot_sent_notice', 'If an active account exists for this email, a password reset link has been sent.');
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_forgot_failed', 'Could not send reset link.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleLogout() {
  const action = beginProfileAction('logout');
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  let signedOut = false;
  try {
    const snap = await api('POST', '/api/v1/profile/logout');
    if (!profileActionCurrent(action, snap)) return;
    verifyEmailCodeSentTo = '';
    emailChangeTarget = '';
    emailChangeStep = '';
    emailChangeCurrent = '';
    passwordCodeSentTo = '';
    applySnapshot(snap);
    activeView = 'signin';
    signedOut = true;
    showToast(t('profile.signed_out_toast', 'Signed out'), 'info');
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    pendingError = profileErrorMessage(err, 'profile.err_logout_failed', 'Could not sign out.');
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
    // Sign out keeps the profile open on the sign-in form.
    if (signedOut) focusPrimaryControl();
  }
}

async function handleStartOAuth(provider) {
  const action = beginProfileAction('oauth_start');
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const res = await api('POST', '/api/v1/profile/oauth/start', { provider });
    if (!profileActionCurrent(action, res)) return;
    state = {
      ...state,
      oauth: {
        status: res?.status || 'pending',
        flow_id: res?.flow_id || '',
        provider: res?.provider || provider,
        authorize_url: res?.authorize_url || '',
      },
    };
    activeView = 'oauth_wait';
    if (res && res.browser_opened === false) {
      pendingNotice = msg('profile.oauth_open_manual', 'Could not open browser automatically. Use the button below.');
    }
    startOAuthPolling();
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_oauth_failed', 'Could not start OAuth sign-in.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleCompleteOAuth(flowId, username, inviteCode = '') {
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const payload = inviteCode ? { flow_id: flowId, username, invite_code: inviteCode } : { flow_id: flowId, username };
    const snap = await api('POST', '/api/v1/profile/oauth/complete', payload);
    if (!profileActionCurrent(action, snap)) return;
    finishSignIn(snap);
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      // Unreachable banner + disabled form surface take over.
    } else {
      if (err?.code === 'invite_required') {
        state = { ...state, invitesEnabled: true, inviteRequired: true };
        void loadProfile(false);
      }
      if (err?.code === 'signup_invalid') {
        draftOAuthUsername = '';
        draftOAuthInviteCode = '';
        state = { ...state, oauth: { status: 'idle' } };
        activeView = state.authenticated ? 'account' : 'signin';
      }
      pendingError = profileErrorMessage(err, 'profile.err_oauth_failed', 'Could not complete sign-up.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) renderDialog();
  }
}

async function handleConfirmLink(flowId, code) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfileLinkCode']);
    return;
  }
  clearInvalidFields();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/oauth/link', { flow_id: flowId, code });
    if (!profileActionCurrent(action, snap)) return;
    finishSignIn(snap);
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      // Unreachable banner + disabled form surface take over.
    } else {
      if (err?.code === 'link_invalid') {
        state = { ...state, oauth: { status: 'idle' } };
        activeView = 'signin';
      }
      pendingError = profileErrorMessage(err, 'profile.err_oauth_failed', 'OAuth sign-in failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleRequestAccountEmailVerifyCode() {
  const email = String(state.user?.email || '').trim().toLowerCase();
  if (!email || !email.includes('@')) {
    pendingError = msg('profile.err_email_invalid', 'Enter a valid email address.');
    renderDialog();
    return;
  }
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const resend = Boolean(verifyEmailCodeSentTo);
    await api('POST', '/api/v1/profile/resend-verification', { email });
    if (!profileActionCurrent(action)) return;
    verifyEmailCodeSentTo = email;
    if (resend) pendingNotice = msg('profile.code_sent_notice', 'A code has been sent to {email}.', { email: verifyEmailCodeSentTo });
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

function captureProfileMutationBaseline() {
  return {
    account: profileAccountKey(),
    profileEpoch: state.profileEpoch,
    email: String(state.user?.email || ''),
    emailVerified: Boolean(state.user?.email_verified),
    hasPassword: Boolean(state.user?.has_password),
  };
}

async function reconcileAfterUnreachableMutation(before) {
  // IAM may have applied the change and revoked/rotated the session before
  // the response was lost; reconcile once without replaying the POST.
  // If the server snapshot still shows the exact same unchanged session, keep
  // iamReachable = false so the unreachable banner and Retry action stay visible.
  profileStateRevision++;
  await loadProfile(false);
  const unchanged = state.authenticated
    && profileAccountKey() === before.account
    && state.profileEpoch === before.profileEpoch
    && Boolean(state.user?.email_verified) === before.emailVerified
    && String(state.user?.email || '') === before.email
    && Boolean(state.user?.has_password) === before.hasPassword;
  if (unchanged) {
    state = { ...state, iamReachable: false };
  }
}

async function handleConfirmAccountEmailVerification(code) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfileVerifyAccountCode']);
    return;
  }
  const email = String(verifyEmailCodeSentTo || state.user?.email || '').trim().toLowerCase();
  if (!email || !email.includes('@')) {
    showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'));
    return;
  }
  clearInvalidFields();
  const before = captureProfileMutationBaseline();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/verify-email', { email, code });
    if (!profileActionCurrent(action, snap)) return;
    applySnapshot(snap);
    activeView = 'account';
    verifyEmailCodeSentTo = '';
    pendingNotice = msg('profile.email_verified_notice', 'Your email {email} is verified.', { email: snap?.user?.email || email });
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      await reconcileAfterUnreachableMutation(before);
    } else {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleRequestEmailChange(email, currentPassword = '') {
  if (!validEmail(email)) {
    showValidationError(msg('profile.err_email_invalid', 'Enter a valid email address.'), ['mdxProfileNewEmail']);
    return;
  }
  if (state.user?.has_password !== false && !currentPassword) {
    showValidationError(msg('profile.err_current_password_required', 'Enter your current password.'), ['mdxProfileEmailCurrentPassword']);
    return;
  }
  clearInvalidFields();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const payload = currentPassword ? { email, current_password: currentPassword } : { email };
    const res = await api('POST', '/api/v1/profile/email', payload);
    if (!profileActionCurrent(action, res)) return;
    emailChangeTarget = res?.email || email;
    emailChangeStep = res?.step || 'confirm_new';
    emailChangeCurrent = res?.current_email || state.user?.email || '';
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_email_invalid', 'Enter a valid email address.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleConfirmCurrentEmailChange(code) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfileCurrentEmailCode']);
    return;
  }
  clearInvalidFields();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const res = await api('POST', '/api/v1/profile/email/confirm-current', { code });
    if (!profileActionCurrent(action, res)) return;
    emailChangeStep = res?.step || 'confirm_new';
    if (res?.email) emailChangeTarget = res.email;
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleConfirmEmailChange(code) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfileEmailCode']);
    return;
  }
  clearInvalidFields();
  const before = captureProfileMutationBaseline();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/email/confirm', { code });
    if (!profileActionCurrent(action, snap)) return;
    applySnapshot(snap);
    activeView = 'account';
    emailChangeTarget = '';
    emailChangeStep = '';
    emailChangeCurrent = '';
    draftNewEmail = '';
    pendingNotice = msg('profile.email_changed_notice', 'Your email is now {email}.', { email: snap?.user?.email || '' });
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      await reconcileAfterUnreachableMutation(before);
    } else {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleRequestPasswordCode() {
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const resend = Boolean(passwordCodeSentTo);
    const res = await api('POST', '/api/v1/profile/password/code', {});
    if (!profileActionCurrent(action, res)) return;
    passwordCodeSentTo = res?.email || state.user?.email || '';
    // The code step says where the first code went; a notice confirms only a resend.
    if (resend) pendingNotice = msg('profile.code_sent_notice', 'A code has been sent to {email}.', { email: passwordCodeSentTo });
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (!markIfUnreachable(err)) {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleSetPassword(code, password) {
  if (!isProfileCode(code)) {
    showValidationError(msg('profile.err_code_required', 'Enter the code from the email.'), ['mdxProfilePasswordCode']);
    return;
  }
  const minLen = minPasswordLength();
  if (password.length < minLen) {
    showValidationError(passwordTooShortMessage(minLen), ['mdxProfileNewPassword']);
    return;
  }
  clearInvalidFields();
  const before = captureProfileMutationBaseline();
  const action = beginProfileAction();
  if (!action) return;
  pendingError = '';
  pendingNotice = '';
  renderDialog();
  try {
    const snap = await api('POST', '/api/v1/profile/password', { code, password });
    if (!profileActionCurrent(action, snap)) return;
    applySnapshot(snap);
    activeView = 'account';
    passwordCodeSentTo = '';
    pendingNotice = msg('profile.password_saved_notice', 'Password saved. You can now also sign in with {handle} or your email.',
      { handle: formatHandle(snap?.user?.username) });
  } catch (err) {
    if (!profileActionCurrent(action)) return;
    if (markIfUnreachable(err)) {
      await reconcileAfterUnreachableMutation(before);
    } else {
      pendingError = profileErrorMessage(err, 'profile.err_verify_failed', 'Verification failed.');
    }
  } finally {
    finishProfileAction(action);
    if (dialogEl?.open) {
      renderDialog();
      focusPrimaryControl();
    }
  }
}

async function handleCancelOAuth() {
  const action = beginProfileAction();
  if (!action) return;
  stopOAuthPolling();
  draftOAuthUsername = '';
  draftOAuthInviteCode = '';
  renderDialog();
  try {
    await api('POST', '/api/v1/profile/oauth/cancel');
  } catch (_) {}
  if (profileActionCurrent(action)) {
    draftOAuthUsername = '';
    draftOAuthInviteCode = '';
    state = { ...state, oauth: { status: 'idle' } };
    activeView = state.authenticated ? 'account' : 'signin';
    pendingError = '';
    pendingNotice = '';
  }
  finishProfileAction(action);
  if (dialogEl?.open) {
    renderDialog();
    focusPrimaryControl();
  }
}

export function initProfile() {
  if (initialized) return;
  initialized = true;

  const btn = document.getElementById('brandProfileBtn');
  if (btn) {
    btn.addEventListener('click', () => openProfileDialog(btn));
  }
  const compactBtn = document.getElementById('brandCompactBtn');
  if (compactBtn) {
    compactBtn.addEventListener('click', () => openProfileDialog(compactBtn));
  }
  const sidebar = document.getElementById('sidebar');
  if (sidebar && typeof MutationObserver === 'function') {
    compactSidebarWasCompact = sidebar.classList.contains('side-compact');
    const sidebarObserver = new MutationObserver(() => {
      const isCompact = sidebar.classList.contains('side-compact');
      if (isCompact === compactSidebarWasCompact) return;
      compactSidebarWasCompact = isCompact;
      syncCompactBrandDOM({ reset: isCompact });
    });
    sidebarObserver.observe(sidebar, { attributes: true, attributeFilter: ['class'] });
  }

  listen('profile_changed', ({ payload }) => applyProfileEvent(payload));
  listen('profile_oauth_update', ({ payload }) => applyOAuthEvent(payload));
  listen('publisher_attestation', ({ payload }) => applyPublisherEvent(payload));
  listen('connected', () => {
    sseConnections += 1;
    // Initial boot already calls loadProfile(false); only reconcile after an SSE reconnect
    // so profile changes missed while disconnected update the sidebar even when the popup is closed.
    if (sseConnections <= 1) return;
    const now = Date.now();
    if (now - lastReconnectSyncAt < RECONNECT_SYNC_COOLDOWN_MS) return;
    lastReconnectSyncAt = now;
    void loadProfile(false).then(() => {
      if (!state.authenticated) return;
      if (dialogEl?.open) void presentation.refresh({ invites: true });
      else if (presentation.state.pendingReadsCount > 0) void presentation.syncPendingReads({ force: true });
    });
  });

  document.addEventListener('mdx:lang-changed', () => {
    renderSidebarButton();
    if (dialogEl?.open) renderDialog();
  });
  window.addEventListener('resize', snapDialogPosition);
  window.addEventListener('online', () => {
    if (dialogEl?.open && isOAuthProviderView()) refreshAuthProviders();
    if (state.authenticated && presentation.state.pendingReadsCount > 0) {
      void presentation.syncPendingReads({ force: true });
    }
  });
  document.addEventListener('pointerdown', event => {
    if(titleMenuOpen && !event.target.closest?.('.mdx-profile-title-control')) {
      titleMenuOpen=false;
      dialogEl?.querySelector('.mdx-profile-title-menu')?.remove();
      dialogEl?.querySelector('.mdx-profile-title-trigger')?.setAttribute('aria-expanded','false');
    }
  });
  window.addEventListener('focus', () => {
    if (dialogEl?.open) {
      if (state.authenticated) {
        void loadProfile(false, { refreshProviders: isOAuthProviderView() }).then(() => presentation.refresh({ invites: true }));
      } else if (isOAuthProviderView()) {
        refreshAuthProviders();
      }
      return;
    }
    if (state.authenticated) void presentation.refresh({ invites: true });
  });
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    if (dialogEl?.open && isOAuthProviderView()) refreshAuthProviders();
    if (!state.authenticated) return;
    void presentation.refresh({ invites: true });
  });
  // Notifications and invites stay current while the page is visible, with the
  // profile window open or closed; reads stay quiet until something changes.
  setInterval(() => {
    if (!state.authenticated) return;
    if (!document.hidden) void presentation.refresh({ invites: true });
    else if (presentation.state.pendingReadsCount > 0) void presentation.syncPendingReads();
  }, 30000);

  renderSidebarButton();
  void loadProfile(false);
}
