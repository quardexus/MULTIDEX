import { api, listen } from '../api.js';
import { currentLang, t } from '../i18n.js';
import { currentSection } from '../router.js';
import { showToast } from '../components/toast.js';
import { confirmDialog } from './confirm-dialog.js';
import { openProfileDialog } from './profile.js';
import { openAgentPanel } from './conversation-panel.js';
import { loadProviderSettings } from './provider-settings.js';
import { nativeFileSaveAvailable, saveNativeFile } from './package-save.js';
import { createSecurityDialog, element, button, setText } from './security-dialog.js';
import {
  forgetItems, keyStoreLabel, MAX_TRANSFER_FILE_BYTES, normalizedPassword, parseTransferFile,
  passwordCheck, refusalKey, restoreKind, restoreOpenRows, restoreRows, transferContentParts, transferFileName, withCount,
} from './security-model.js';

// Settings → Security and the "What to restore" window. The host's status
// (GET /api/v1/security/secrets) is the
// only source: where the data key lives, what cannot be opened here, what a
// transfer file would carry, and whether the window has something new to say.
// Every text is bound to the language (data-i18n or bindText).

const STATUS_PATH = '/api/v1/security/secrets';
const host = () => document.getElementById('securitySettingsRows');
let status = null;
let statusFailed = false;
let statusRequest = null;
let restoreWindow = null;
let initialized = false;
let renderedFingerprint = '';

const tr = (key, fallback) => (translate) => translate(key, fallback);

export function currentSecurityStatus() { return status; }

export async function refreshSecurityStatus() {
  if (!statusRequest) {
    statusRequest = api('GET', STATUS_PATH).then(next => { status = next; statusFailed = false; return next; }).finally(() => { statusRequest = null; });
  }
  try {
    await statusRequest;
  } catch (error) {
    statusFailed = true;
    console.warn('Security status:', error);
  }
  renderSection();
  restoreWindow?.refresh();
  return status;
}

// The panels above Security end on fractions of a pixel. The panel moves down
// by that fraction, so its rows and their buttons are drawn on whole pixels
// (their own sizes are whole by assets/security.css); the shift is under one
// pixel and is measured again whenever the page above can change.
function pinSection() {
  const section = document.getElementById('securitySettings');
  if (!section || !section.getClientRects().length) return;
  section.style.marginTop = '';
  const top = section.getBoundingClientRect().top;
  const fraction = top - Math.floor(top);
  if (fraction > 0.001 && fraction < 0.999) section.style.marginTop = `${parseFloat(getComputedStyle(section).marginTop) + 1 - fraction}px`;
}

function schedulePin() { requestAnimationFrame(pinSection); }

export function initSecurity() {
  if (initialized) return;
  initialized = true;
  for (const event of ['profile_changed', 'secret_status_changed']) listen(event, () => { if (status) void refreshSecurityStatus(); });
  document.addEventListener('mdx:section-changed', () => { if (currentSection() === 'settings') { void refreshSecurityStatus(); schedulePin(); } });
  document.addEventListener('mdx:lang-changed', schedulePin);
  window.addEventListener('resize', schedulePin);
  const above = document.getElementById('securitySettings')?.previousElementSibling;
  if (above && typeof ResizeObserver === 'function') new ResizeObserver(schedulePin).observe(above);
  void refreshSecurityStatus().then(next => {
    if (next?.restore_window?.show) openRestoreWindow({automatic: true});
  });
}

// ── Settings → Security ──────────────────────────────────────────────────────

function settingsRow(label, description, actions = [], {tone = '', id = ''} = {}) {
  const row = element('div', `settings-row security-row${tone ? ` security-row--${tone}` : ''}`);
  if (id) row.dataset.securityRow = id;
  const text = element('div', 'security-row-text');
  const title = element('div', 'settings-label', label);
  text.append(title);
  if (description) text.append(element('div', 'settings-desc', description));
  row.append(text);
  if (actions.length) {
    const group = element('div', 'security-actions');
    group.append(...actions);
    row.append(group);
  }
  return row;
}

function sectionButton(label, onClick, {danger = false, action = ''} = {}) {
  const node = element('button', `btn btn--sm security-btn${danger ? ' btn--danger' : ''}`);
  node.type = 'button';
  if (action) node.dataset.securityAction = action;
  node.append(element('span', 'security-btn-text', label));
  node.addEventListener('click', () => onClick(node));
  return node;
}

// A tooltip that follows the language: applyTranslations re-reads every
// [data-i18n-title] of the document on a switch.
function boundTitle(node, key, fallback) {
  node.dataset.i18nTitle = key;
  node.dataset.i18nTitleDefault = fallback;
  node.title = t(key, fallback);
}

function renderSection() {
  const root = host();
  if (!root) return;
  const fingerprint = JSON.stringify(status ? [status.key_store, status.another_computer, status.locked, status.locked_providers, status.locked_modules, status.keys,
    status.locked_profile, status.settings, status.forgettable, status.restart_required, status.publisher_local, status.transfer] : ['none', statusFailed]);
  if (fingerprint === renderedFingerprint) return;
  renderedFingerprint = fingerprint;
  const focused = root.contains(document.activeElement) ? document.activeElement.dataset.securityAction : '';
  root.replaceChildren();
  if (!status) {
    root.append(element('p', 'settings-desc security-loading', statusFailed
      ? tr('security.status_failed', 'The security status could not be read.')
      : tr('security.loading', 'Reading the key store…')));
    return;
  }
  const store = status.key_store || {};
  const [locationKey, locationFallback] = keyStoreLabel(store.location);
  const location = element('div', `settings-row security-row${store.available ? '' : ' security-row--warning'}`);
  location.dataset.securityRow = 'store';
  const locationText = element('div', 'security-row-text');
  const value = element('div', 'security-store-value', tr(locationKey, locationFallback));
  value.dataset.location = store.location || '';
  locationText.append(element('div', 'settings-label', tr('security.store_label', 'Where the key is kept')), value,
    element('div', 'settings-desc', store.available
      ? tr('security.store_desc', 'Secrets on this computer are sealed with a data key kept there.')
      : store.location === 'file'
        ? tr('security.store_file_failed', 'The key file cannot be used; secrets stay locked.')
        : tr('security.store_locked', 'The key store is locked. Unlock it and press Retry.')));
  location.append(locationText);
  if (!store.available && store.location !== 'file') {
    const group = element('div', 'security-actions');
    group.append(sectionButton(tr('security.retry', 'Retry'), retryKeyStore, {action: 'retry'}));
    location.append(group);
  }
  root.append(location);

  if (restoreRows(status).length) {
    root.append(settingsRow(tr('security.restore_row', 'Not everything moved from the other computer'),
      tr('security.restore_row_desc', 'Some secrets are waiting to be restored.'),
      [sectionButton(tr('security.restore_open', 'What to restore…'), opener => openRestoreWindow({opener}), {action: 'restore'})], {id: 'restore'}));
  }

  const transfer = status.transfer || {};
  const canExport = Boolean(store.available && transferContentParts(transfer).length);
  const exportButton = sectionButton(tr('security.export', 'Transfer secrets…'), openExportDialog, {action: 'export'});
  exportButton.disabled = !canExport;
  if (!canExport) {
    if (store.available) boundTitle(exportButton, 'security.export_nothing', 'There are no secrets to transfer');
    else boundTitle(exportButton, 'security.store_locked', 'The key store is locked. Unlock it and press Retry.');
  }
  const importButton = sectionButton(tr('security.import', 'Load secrets…'), opener => openImportDialog({opener}), {action: 'import'});
  importButton.disabled = !store.available;
  if (!store.available) boundTitle(importButton, 'security.store_locked', 'The key store is locked. Unlock it and press Retry.');
  root.append(settingsRow(tr('security.transfer_label', 'Transfer secrets'),
    tr('security.transfer_desc', 'A password-protected file with provider keys, module secrets and, for a local publisher, the publisher key, to load on another computer.'),
    [exportButton, importButton], {id: 'transfer'}));

  if (status.forgettable > 0) {
    root.append(settingsRow(
      translate => withCount(translate('security.forget_label', 'Secrets that cannot be opened: {count}'), status.forgettable),
      tr('security.forget_desc', 'They were sealed on another computer or are damaged.'),
      [sectionButton(tr('security.forget', 'Forget unavailable secrets'), confirmForget, {danger: true, action: 'forget'})], {id: 'forget'}));
  }
  if (status.settings?.save_blocked) {
    root.append(settingsRow(tr('security.settings_label', 'The settings could not be read'),
      tr('security.settings_desc', 'Multidex runs with the default settings and saves nothing until you confirm resetting them.'),
      [sectionButton(tr('security.settings_reset', 'Reset settings…'), confirmSettingsReset, {danger: true, action: 'reset'})], {tone: 'warning', id: 'settings'}));
  }
  if (status.restart_required) {
    root.append(settingsRow(tr('security.restart_label', 'Restart Multidex'),
      tr('security.restart_desc', 'Restored or forgotten keys take effect after a restart.'), [], {tone: 'notice', id: 'restart'}));
  }
  if (focused) root.querySelector(`[data-security-action="${focused}"]`)?.focus({preventScroll: true});
  schedulePin();
}

async function retryKeyStore(opener) {
  opener.disabled = true;
  try {
    status = await api('POST', '/api/v1/security/secrets/retry', {});
    renderedFingerprint = '';
    renderSection();
    restoreWindow?.refresh();
    if (!status?.key_store?.available) showToast(t('security.still_locked', 'The key store is still locked.'), 'warning');
  } catch (error) {
    showToast(refusalText(error), 'error');
  } finally {
    if (opener.isConnected) opener.disabled = false;
  }
}

function refusalText(error) {
  const [key, fallback] = refusalKey(error?.code || '');
  return t(key, fallback);
}

async function confirmForget(opener) {
  const items = forgetItems(status);
  const accepted = await confirmDialog({
    title: tr('security.forget_title', 'Forget unavailable secrets?'),
    message: translate => [
      translate('security.forget_text', 'Multidex stops keeping the secrets that cannot be opened on this computer:'),
      ...items.map(([key, fallback, count]) => `• ${count === null ? translate(key, fallback) : withCount(translate(key, fallback), count)}`),
      translate('security.forget_note', 'Secrets that open here are not touched. Forgotten secrets come back only with a transfer file.'),
    ].join('\n'),
    confirmLabel: tr('security.forget_confirm', 'Forget'),
    cancelLabel: tr('modal.cancel', 'Cancel'),
    destructive: true, icon: 'delete', wholePixels: true, opener,
  });
  if (!accepted) return;
  try {
    const answer = await api('POST', '/api/v1/security/secrets/forget', {confirm: true});
    status = answer.status;
    renderedFingerprint = '';
    renderSection();
    void loadProviderSettings();
    showToast(t('security.forgotten', 'The unavailable secrets were forgotten.'), 'success');
  } catch (error) {
    showToast(refusalText(error), 'error');
    void refreshSecurityStatus();
  }
}

async function confirmSettingsReset(opener) {
  const accepted = await confirmDialog({
    title: tr('security.reset_title', 'Reset the settings?'),
    message: tr('security.reset_text', 'The saved settings cannot be opened on this computer. Multidex keeps their files aside and saves the settings it runs with now.'),
    confirmLabel: tr('security.reset_confirm', 'Reset'),
    cancelLabel: tr('modal.cancel', 'Cancel'),
    destructive: true, icon: 'warning', wholePixels: true, opener,
  });
  if (!accepted) return;
  try {
    status = await api('POST', '/api/v1/security/settings/reset', {confirm: true});
    renderedFingerprint = '';
    renderSection();
    showToast(t('security.reset_done', 'The settings were reset.'), 'success');
  } catch (error) {
    showToast(refusalText(error), 'error');
    void refreshSecurityStatus();
  }
}

// ── "What to restore" ────────────────────────────────────────────────────────

function rememberWindow() {
  const state = status?.restore_window?.state;
  if (!state) return;
  void api('POST', '/api/v1/security/secrets/restore-window', {state}).catch(error => console.warn('Restore window:', error));
}

export function openRestoreWindow({opener = null, automatic = false} = {}) {
  if (restoreWindow && !restoreWindow.handle.closed) return restoreWindow;
  const kind = restoreKind(status);
  if (!kind) return null;
  const close = () => { rememberWindow(); handle.close(); restoreWindow = null; };
  const handle = createSecurityDialog({className: 'mdx-restore-dialog', title: tr('security.restore_title', 'What to restore'), opener, onCancel: close});
  if (!handle) return null;
  handle.dialog.dataset.automatic = String(automatic);
  const intro = element('p', 'mdx-security-message');
  const list = element('div', 'mdx-restore-rows');
  handle.content.append(intro, list);
  handle.describe(intro);
  const later = button('mdx-security-cancel', tr('security.later', 'Later'), close);
  const retry = button('mdx-security-accept', tr('security.retry', 'Retry'), async () => {
    retry.disabled = true;
    handle.setBusy(true);
    try {
      status = await api('POST', '/api/v1/security/secrets/retry', {});
      renderedFingerprint = '';
      renderSection();
    } catch (error) {
      showToast(refusalText(error), 'error');
    } finally {
      handle.setBusy(false);
      retry.disabled = false;
      instance.refresh();
    }
  });
  handle.actions.append(later, retry);
  const instance = {
    handle,
    refresh() {
      if (handle.closed) return;
      const next = restoreKind(status);
      if (!next) { close(); return; }
      handle.dialog.dataset.kind = next;
      if (next === 'key_store_locked') {
        setText(handle.heading, tr('security.locked_title', 'The key store is locked'));
        setText(intro, tr('security.locked_text', 'Unlock the key store and press Retry. Until then secrets stay locked; everything else works.'));
        list.replaceChildren();
        retry.hidden = false;
        setText(later.firstChild, tr('security.later', 'Later'));
        return;
      }
      setText(handle.heading, tr('security.restore_title', 'What to restore'));
      setText(intro, tr('security.restore_text', 'This Multidex was moved from another computer. Everything opened except the secrets below.'));
      retry.hidden = true;
      renderRestoreRows(list, instance);
      setText(later.firstChild, restoreOpenRows(status).length ? tr('security.later', 'Later') : tr('security.done', 'Done'));
    },
    close,
  };
  restoreWindow = instance;
  instance.refresh();
  if (!handle.closed) handle.focus(later);
  return instance;
}

function restoreRow(id, title, description, actions = []) {
  const row = element('div', 'mdx-restore-row');
  row.dataset.restoreRow = id;
  const text = element('div', 'mdx-restore-row-text');
  text.append(element('div', 'mdx-restore-row-title', title), element('div', 'mdx-restore-row-desc', description));
  row.append(text);
  if (actions.length) {
    const group = element('div', 'mdx-restore-row-actions');
    group.append(...actions);
    row.append(group);
  }
  return row;
}

function renderRestoreRows(list, instance) {
  const focusedRow = list.contains(document.activeElement) ? document.activeElement.dataset.restoreAction : '';
  list.replaceChildren();
  const rows = restoreRows(status);
  // One button to load the file, in the first row that needs it.
  const loadRow = rows.find(row => ['providers', 'modules', 'publisher'].includes(row.id));
  const loadButton = () => {
    const load = button('mdx-security-cancel mdx-restore-action', tr('security.load_transfer', 'Load transfer file'), event => openImportDialog({opener: event.currentTarget}));
    load.dataset.restoreAction = 'load';
    return load;
  };
  for (const row of rows) {
    if (row.id === 'profile') {
      const signIn = button('mdx-security-accept mdx-restore-action', tr('security.sign_in', 'Sign in'), event => openProfileDialog(event.currentTarget));
      signIn.dataset.restoreAction = 'sign-in';
      list.append(restoreRow('profile', translate => row.username ? `Quardexus ID · @${row.username}` : 'Quardexus ID',
        tr('security.restore_profile', 'The sign-in does not move. Sign in again.'), [signIn]));
    } else if (row.id === 'providers') {
      const enter = button('mdx-security-accept mdx-restore-action', tr('security.enter_keys', 'Enter'), () => { instance.close(); void openLockedProviders(); });
      enter.dataset.restoreAction = 'enter';
      const title = translate => row.count === null || row.count === undefined
        ? translate('security.restore_providers_some', 'Provider keys')
        : withCount(translate('security.restore_providers', 'Provider keys ({count})'), row.count);
      list.append(restoreRow('providers', title, tr('security.restore_providers_desc', 'Enter the keys again or load a transfer file.'), [enter, loadButton()]));
    } else if (row.id === 'modules') {
      list.append(restoreRow('modules', translate => withCount(translate('security.restore_modules', 'Module secrets ({count})'), row.count),
        translate => translate('security.restore_modules_desc', 'Enter them again in the settings of the module or load a transfer file: {modules}').replace('{modules}', () => row.modules.join(', ')),
        row === loadRow ? [loadButton()] : []));
    } else if (row.id === 'publisher') {
      list.append(restoreRow('publisher', tr('security.restore_publisher', 'Publisher key'),
        tr('security.restore_publisher_desc', 'It comes back with a transfer file made on the other computer.'), row === loadRow ? [loadButton()] : []));
    } else if (row.id === 'exchange') {
      list.append(restoreRow('exchange', tr('security.restore_exchange', 'App sharing'),
        tr('security.restore_exchange_desc', 'A new node key was created: paired computers confirm it again.')));
    }
  }
  if (focusedRow) list.querySelector(`[data-restore-action="${focusedRow}"]`)?.focus({preventScroll: true});
}

// Opens the provider list of the AI panel at the providers whose keys must be
// entered again.
async function openLockedProviders() {
  openAgentPanel();
  const gear = document.getElementById('agent-gear');
  if (gear && gear.getAttribute('aria-expanded') !== 'true') gear.click();
  await loadProviderSettings();
  const row = document.querySelector('#providerSettings .agent-provider-row--locked');
  if (!row) return;
  row.scrollIntoView({block: 'center'});
  row.querySelector('button')?.focus({preventScroll: true});
}

// ── Password dialogs ─────────────────────────────────────────────────────────

function passwordField(labelText, autocomplete) {
  const field = element('label', 'mdx-security-field');
  const caption = element('span', 'mdx-security-field-label', labelText);
  const input = element('input', 'mdx-security-input');
  input.type = 'password';
  input.autocomplete = autocomplete;
  input.spellcheck = false;
  input.setAttribute('autocapitalize', 'off');
  field.append(caption, input);
  return {field, input};
}

function contentLine(contents) {
  return translate => transferContentParts(contents)
    .map(([key, fallback, count]) => count === null ? translate(key, fallback) : withCount(translate(key, fallback), count)).join(' · ');
}

// Saves a transfer file. With the system save dialog of the browser
// (showSaveFilePicker: WebView2 on Windows, Chromium) the person chooses where.
// The macOS shell has none: its own save panel runs through the native save of
// package-save.js, which reports what became of the file. Elsewhere it is a
// download (see downloadTarget). Resolves {outcome, filename}, the name the
// file was offered under; outcome is 'saved', 'cancelled', 'unknown' (the
// native save cannot tell), 'offered' (handed to the browser), 'downloads'
// (the Linux shell) or 'unavailable' (this window cannot save it). A save that
// did not happen throws; a native refusal carries its code.
async function saveTransferFile(content, filename, {onState, setBusy} = {}) {
  const blob = new Blob([content], {type: 'application/octet-stream'});
  if (typeof window.showSaveFilePicker === 'function') {
    try {
      const fileHandle = await window.showSaveFilePicker({suggestedName: filename,
        types: [{description: 'Multidex secrets', accept: {'application/octet-stream': ['.mdxsecrets']}}]});
      const writable = await fileHandle.createWritable();
      try { await writable.write(blob); await writable.close(); }
      catch (error) { try { await writable.abort?.(); } catch { /* the write failed already */ } throw error; }
      return {outcome: 'saved', filename};
    } catch (error) {
      if (error?.name === 'AbortError') return {outcome: 'cancelled', filename};
      throw error;
    }
  }
  if (nativeFileSaveAvailable()) {
    // The answer is still to come: the dialog stays until it is known.
    setBusy?.(true);
    try { return {outcome: nativeOutcome((await saveNativeFile(blob, filename, {kind: 'mdxsecrets', onState})).state), filename}; }
    finally { setBusy?.(false); }
  }
  const target = await downloadTarget();
  if (target === 'unavailable') return {outcome: 'unavailable', filename};
  // WebKitGTK never replaces a file: a second file of the day needs its own name.
  const name = target === 'downloads' ? transferFileName(new Date(), {time: true}) : filename;
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = name;
  anchor.hidden = true;
  document.body.append(anchor);
  try { anchor.click(); } finally {
    anchor.remove();
    setTimeout(() => URL.revokeObjectURL(url), 60_000);
  }
  return {outcome: target === 'downloads' ? 'downloads' : 'offered', filename: name};
}

// What the dialog says for a terminal state of the native save. A failure
// wrote nothing, as a cancellation did.
function nativeOutcome(state) {
  if (state === 'completed') return 'saved';
  return state === 'cancelled' || state === 'failed' ? 'cancelled' : 'unknown';
}

// Where a download goes when there is neither a system save dialog nor the
// native save. A remote browser ('browser') does with it what it does with
// downloads. The desktop window binds its native functions into this page (a
// remote browser has none), and the host runs in the same process, so its
// platform is the window's. The Linux shell ('downloads'): WebKitGTK saves
// without a dialog into the Downloads folder (the home folder when the system
// names none) under the suggested name, never over an existing file. The macOS
// shell without its native save ('unavailable'): WKWebView writes nothing.
async function downloadTarget() {
  if (typeof window.nativeQuit !== 'function') return 'browser';
  let platform = '';
  try { platform = String((await api('GET', '/api/v1/version'))?.platform || ''); } catch { /* not known: as before */ }
  if (platform.startsWith('linux-')) return 'downloads';
  return platform.startsWith('darwin-') ? 'unavailable' : 'browser';
}

// A save that did not happen. A native refusal is named; anything else (the
// system save dialog) is shown as it was before. The busy text is shared with
// package export: one native save at a time, whatever the file.
function showSaveFailure(failure) {
  if (typeof failure?.code !== 'string') showToast(String(failure?.message || failure), 'error');
  else if (failure.code === 'save_busy') showToast(t('package_save.busy', 'Another file is being saved, or the result of the last save is unknown'), 'error');
  else showToast(`${t('security.export_failed', 'The file could not be saved')}: ${failure.code}`, 'error');
}

export function openExportDialog(opener = null) {
  const contents = status?.transfer || {};
  const handle = createSecurityDialog({className: 'mdx-transfer-dialog', title: tr('security.export_title', 'Transfer secrets'), opener});
  if (!handle) return null;
  const message = element('p', 'mdx-security-message',
    tr('security.export_text', 'The file is protected by a password you will need on the other computer. The Quardexus ID sign-in and the node key are not transferred.'));
  const summary = element('p', 'mdx-security-summary', contentLine(contents));
  const first = passwordField(tr('security.password', 'Password'), 'new-password');
  const second = passwordField(tr('security.password_repeat', 'Repeat the password'), 'new-password');
  const hint = element('p', 'mdx-security-hint');
  hint.setAttribute('aria-live', 'polite');
  const error = element('p', 'mdx-security-error');
  error.setAttribute('role', 'alert');
  handle.content.append(message, summary, first.field, second.field, hint, error);
  handle.describe(message);
  const cancel = button('mdx-security-cancel', tr('modal.cancel', 'Cancel'), () => handle.cancel());
  const create = button('mdx-security-accept', tr('security.export_create', 'Create file'));
  handle.actions.append(cancel, create);
  let made = null;
  const validate = () => {
    const check = passwordCheck(first.input.value, second.input.value === '' ? undefined : second.input.value);
    const complete = check.ok && second.input.value !== '';
    create.disabled = !complete || handle.busy;
    // An empty field states the rule; a typed one is judged.
    hint.dataset.state = !first.input.value ? '' : check.ok ? (complete ? 'ok' : '') : check.problem;
    if (!first.input.value) setText(hint, tr('security.password_rule', 'At least 10 characters'));
    else if (check.problem === 'short') setText(hint, tr('security.password_short', 'At least 10 characters'));
    else if (check.problem === 'long') setText(hint, tr('security.password_long', 'The password is too long'));
    else if (check.problem === 'mismatch') setText(hint, tr('security.password_mismatch', 'The passwords do not match'));
    else if (!complete) setText(hint, tr('security.password_repeat', 'Repeat the password'));
    else setText(hint, tr('security.password_ok', 'The passwords match'));
    return complete;
  };
  for (const input of [first.input, second.input]) {
    input.addEventListener('input', () => { setText(error, ''); validate(); });
    input.addEventListener('keydown', event => { if (event.key === 'Enter' && !create.disabled) { event.preventDefault(); create.click(); } });
  }
  const showSaved = (outcome, filename) => {
    handle.content.replaceChildren();
    const doneText = {
      saved: tr('security.export_saved', 'The file was saved.'),
      offered: tr('security.export_offered', 'The file was handed to the browser to save.'),
      downloads: tr('security.export_downloads', 'There is no save dialog here: the file goes to your Downloads folder (your home folder if there is none) under the name below.'),
      unknown: tr('security.export_unknown', 'It is not known whether the file was saved. Look in the folder you chose.'),
      unavailable: tr('security.export_unavailable', 'This window cannot save files, so the file was not saved.'),
    }[outcome] || tr('security.export_not_saved', 'The file was not saved.');
    const result = element('p', 'mdx-security-message', doneText);
    const name = element('p', 'mdx-security-file', filename);
    handle.content.append(result, name);
    if (outcome === 'downloads') {
      handle.content.append(element('p', 'mdx-security-hint',
        tr('security.export_downloads_note', 'Multidex cannot check that it arrived: look for it in that folder.')));
    }
    handle.content.append(element('p', 'mdx-security-summary', contentLine(made.contents)));
    handle.dialog.dataset.saved = outcome;
    handle.describe(result);
    handle.actions.replaceChildren();
    const done = button('mdx-security-accept', tr('security.done', 'Done'), () => handle.close());
    // Saving again only where nothing was written and a second try can work:
    // never after an unknown outcome, nor where this window cannot save.
    if (outcome === 'cancelled') {
      const again = button('mdx-security-cancel', tr('security.save_again', 'Save file'), () => void save());
      handle.actions.append(again, done);
    } else handle.actions.append(done);
    handle.focus(done);
  };
  // A late answer of the native save, after the dialog said "not known",
  // replaces that text; once the dialog is closed it comes as a toast.
  let lateAnswer = false;
  const onState = state => {
    if (!state?.late || state.operation_state !== 'terminal' || !made) return;
    lateAnswer = true;
    const outcome = nativeOutcome(state.state);
    if (!handle.closed) {
      showSaved(outcome, made.filename);
      if (state.state === 'failed') showSaveFailure({code: state.code || 'native_failed'});
    } else if (outcome === 'saved') showToast(t('security.export_saved', 'The file was saved.'), 'success');
    else if (outcome === 'cancelled') showToast(t('security.export_not_saved', 'The file was not saved.'), 'warning');
  };
  const save = async () => {
    lateAnswer = false;
    try {
      const saved = await saveTransferFile(made.content, made.filename, {onState, setBusy: busy => handle.setBusy(busy)});
      // A terminal answer that overtook this result has said the last word.
      if (!lateAnswer) showSaved(saved.outcome, saved.filename);
    } catch (failure) {
      showSaved('cancelled', made.filename);
      showSaveFailure(failure);
    }
  };
  create.addEventListener('click', async () => {
    if (!validate() || handle.busy) return;
    handle.setBusy(true);
    create.disabled = cancel.disabled = true;
    create.classList.add('is-pending');
    try {
      const answer = await api('POST', '/api/v1/security/transfer/export', {password: normalizedPassword(first.input.value)}, 120_000);
      first.input.value = second.input.value = '';
      made = {content: answer.content, filename: transferFileName(new Date()), contents: answer.contents};
      handle.setBusy(false);
      await save();
    } catch (failure) {
      handle.setBusy(false);
      create.classList.remove('is-pending');
      cancel.disabled = false;
      const [key, fallback] = refusalKey(failure?.code || '');
      setText(error, tr(key, fallback));
      validate();
    }
  });
  validate();
  handle.focus(first.input);
  return handle;
}

export function openImportDialog({opener = null} = {}) {
  const handle = createSecurityDialog({className: 'mdx-transfer-dialog', title: tr('security.import_title', 'Load secrets'), opener});
  if (!handle) return null;
  const message = element('p', 'mdx-security-message',
    tr('security.import_text', 'Choose a transfer file made on another computer and enter its password. Its secrets are sealed again with the key of this computer.'));
  const picker = element('div', 'mdx-security-file-row');
  const chooser = element('input');
  chooser.type = 'file';
  chooser.accept = '.mdxsecrets,.json,application/json';
  chooser.hidden = true;
  chooser.tabIndex = -1;
  const choose = button('mdx-security-cancel mdx-security-choose', tr('security.choose_file', 'Choose file'), () => chooser.click());
  const fileName = element('span', 'mdx-security-file', tr('security.no_file', 'No file chosen'));
  picker.append(choose, fileName, chooser);
  const summary = element('p', 'mdx-security-summary');
  const password = passwordField(tr('security.file_password', 'Password of the file'), 'off');
  const error = element('p', 'mdx-security-error');
  error.setAttribute('role', 'alert');
  handle.content.append(message, picker, summary, password.field, error);
  handle.describe(message);
  const cancel = button('mdx-security-cancel', tr('modal.cancel', 'Cancel'), () => handle.cancel());
  const load = button('mdx-security-accept', tr('security.import_load', 'Load'));
  handle.actions.append(cancel, load);
  let fileText = '';
  let parsed = null;
  const validate = () => {
    const ready = Boolean(parsed?.ok) && passwordCheck(password.input.value).ok;
    load.disabled = !ready || handle.busy;
    return ready;
  };
  chooser.addEventListener('change', async () => {
    const file = chooser.files?.[0];
    chooser.value = '';
    if (!file) return;
    setText(error, '');
    setText(fileName, file.name);
    if (file.size > MAX_TRANSFER_FILE_BYTES) {
      parsed = {ok: false, problem: 'too_large'};
    } else {
      try { fileText = await file.text(); parsed = parseTransferFile(fileText); }
      catch { parsed = {ok: false, problem: 'damaged'}; }
    }
    if (parsed.ok) {
      const when = parsed.createdAt;
      summary.dataset.state = 'ok';
      setText(summary, translate => {
        const date = new Intl.DateTimeFormat(currentLang(), {dateStyle: 'medium'}).format(when);
        const parts = [translate('security.file_date', 'Made {date}').replace('{date}', date), contentLine(parsed.contents)(translate)].filter(Boolean);
        return parts.join(' · ');
      });
      password.input.focus({preventScroll: true});
    } else {
      summary.dataset.state = 'error';
      const [key, fallback] = parsed.problem === 'unsupported' ? refusalKey('unsupported_file') : refusalKey('damaged_file');
      setText(summary, tr(key, fallback));
    }
    validate();
  });
  password.input.addEventListener('input', () => { setText(error, ''); validate(); });
  password.input.addEventListener('keydown', event => { if (event.key === 'Enter' && !load.disabled) { event.preventDefault(); load.click(); } });
  load.addEventListener('click', async () => {
    if (!validate() || handle.busy) return;
    handle.setBusy(true);
    load.disabled = cancel.disabled = choose.disabled = true;
    load.classList.add('is-pending');
    try {
      const answer = await api('POST', '/api/v1/security/transfer/import',
        {password: normalizedPassword(password.input.value), content: fileText}, 120_000);
      password.input.value = '';
      fileText = '';
      status = answer.status;
      renderedFingerprint = '';
      renderSection();
      restoreWindow?.refresh();
      void loadProviderSettings();
      showImported(handle, answer);
    } catch (failure) {
      load.classList.remove('is-pending');
      cancel.disabled = choose.disabled = false;
      const [key, fallback] = refusalKey(failure?.code || '');
      setText(error, tr(key, fallback));
      if (failure?.code === 'wrong_password') password.input.select();
      void refreshSecurityStatus();
      void loadProviderSettings();
    } finally {
      handle.setBusy(false);
      validate();
    }
  });
  validate();
  handle.focus(choose);
  return handle;
}

function showImported(handle, answer) {
  handle.content.replaceChildren();
  const providers = answer.providers || {};
  const result = element('p', 'mdx-security-message', tr('security.import_done', 'The secrets were loaded.'));
  const counts = element('p', 'mdx-security-summary', translate => [
    withCount(translate('security.import_replaced', 'Keys replaced: {count}'), (providers.replaced || []).length),
    withCount(translate('security.import_added', 'Providers added: {count}'), (providers.added || []).length),
    withCount(translate('security.import_kept', 'Already here: {count}'), (providers.kept || []).length + (answer.modules?.kept || 0)),
  ].join(' · '));
  handle.content.append(result, counts);
  const modules = answer.modules || {};
  if (modules.loaded) handle.content.append(element('p', 'mdx-security-summary', translate => withCount(translate('security.import_modules', 'Module secrets loaded: {count}'), modules.loaded)));
  if (modules.skipped?.length) {
    handle.content.append(element('p', 'mdx-security-message', translate => translate('security.import_modules_skipped',
      'Not loaded, because these modules are not installed or did not take them: {modules}').replace('{modules}', () => modules.skipped.join(', '))));
  }
  const publisher = {
    restored: tr('security.import_publisher_restored', 'The publisher key was restored. It signs after Multidex restarts.'),
    unchanged: tr('security.import_publisher_unchanged', 'This Multidex already has the same publisher key.'),
    kept: tr('security.import_publisher_kept', 'This Multidex keeps its own publisher key.'),
  }[answer.publisher_key];
  if (publisher) handle.content.append(element('p', 'mdx-security-message', publisher));
  handle.describe(result);
  handle.actions.replaceChildren();
  const done = button('mdx-security-accept', tr('security.done', 'Done'), () => handle.close());
  handle.actions.append(done);
  handle.focus(done);
}
