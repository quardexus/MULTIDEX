import {api} from '../api.js';
import {t} from '../i18n.js';
import {developmentTarget} from './development-targets.js';

const text = (key, fallback) => t(`development.${key}`, fallback);
const exactTarget = value => /^(windows|darwin|linux|docker-linux|docker-windows)-(amd64|arm64)$/.test(value || '');
const revision = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);
const optionsValid = value => Array.isArray(value) && value.length <= 32 && value.every(option => exactTarget(option.target) && typeof option.available === 'boolean');
const element = (tag, parent, className = '') => { const node = document.createElement(tag); node.className = className; parent?.appendChild(node); return node; };

// A separate transaction from ordinary config saves: choosing a runtime never
// edits the module command/daemon fields or resubmits an uncertain installation.
export function createModuleExecution(moduleName, current) {
  const root = element('section', null, 'cfg-launch-section module-execution');
  root.hidden = true;
  let disposed = false, busy = false, view = null, uncertain = false;
  const storageKey = `mdx-execution-uncertain:${moduleName}`, endpoint = `/api/v1/modules/${encodeURIComponent(moduleName)}/execution`;
  let uncertaintyMarker = '';
  try { uncertaintyMarker = sessionStorage.getItem(storageKey) || ''; uncertain = !!uncertaintyMarker; } catch {}
  const title = element('h4', root), note = element('p', root, 'development-message');
  const label = element('label', root, 'cfg-field'), caption = element('span', label), select = element('select', label, 'cfg-input');
  select.name = 'execution_target';
  const actions = element('div', root, 'development-actions'), save = element('button', actions, 'btn btn--sm'), refresh = element('button', actions, 'btn btn--sm');
  save.type = refresh.type = 'button';
  const status = element('p', root, 'development-message'); status.setAttribute('role', 'status');
  const alive = () => !disposed && current();
  const controls = () => { select.disabled = busy || uncertain || !view; save.disabled = busy || uncertain || !view || !view.options.some(option => option.target === select.value && option.available); refresh.disabled = busy; root.setAttribute('aria-busy', String(busy)); };
  const remember = () => { try { if (uncertain) sessionStorage.setItem(storageKey, uncertaintyMarker); else if (sessionStorage.getItem(storageKey) === uncertaintyMarker) sessionStorage.removeItem(storageKey); } catch {} };
  function labels() {
    title.textContent = text('execution_title', 'Application execution');
    note.textContent = text('execution_note', 'Changing the delivery target reinstalls the same signed package and restarts this module. Other settings are preserved.');
    caption.textContent = text('delivery_targets', 'Delivery and architecture');
    // Reapplying the selected target explicitly rebinds a changed environment;
    // an intact binding returns the host's idempotent unchanged receipt.
    save.textContent = text('apply', 'Apply'); refresh.textContent = text('refresh', 'Refresh');
    for (const option of select.options) {
      const record = view?.options.find(item => item.target === option.value);
      option.textContent = developmentTarget(option.value, text).label + (record?.message ? ` — ${record.message}` : '');
    }
  }
  async function read() {
    if (!alive() || busy) return;
    busy = true; controls();
    try {
      const next = await api('GET', endpoint);
      if (!alive()) return;
      if (next?.managed === false && !uncertain) { root.hidden = true; return; }
      if (next?.managed !== true || !revision(next.revision) || !exactTarget(next.target) || !optionsValid(next.options)) throw new Error(text('unavailable', 'Development environments are unavailable'));
      view = next;
      if (uncertain) {
        let pending; try { pending = JSON.parse(uncertaintyMarker); } catch {}
        // An unchanged receipt cannot prove a lost PUT has stopped. Its CAS
        // may still commit after this GET; keep the choice locked until the
        // receipt advances, or the original PUT supplies a definite result.
        if (revision(pending?.expected_revision) && next.revision !== pending.expected_revision) { uncertain = false; remember(); }
      }
      select.replaceChildren();
      for (const entry of next.options) { const option = element('option', select); option.value = entry.target; option.disabled = !entry.available; }
      if (!next.options.some(option => option.target === next.target)) { const option = element('option', select); option.value = next.target; option.disabled = true; }
      select.value = next.target;
      root.hidden = !uncertain && next.options.length <= 1 && !next.target.startsWith('docker-'); status.textContent = uncertain ? text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.') : ''; labels();
    } catch (error) {
      if (!alive()) return;
      if (error.status === 404 && !uncertain) root.hidden = true;
      else { root.hidden = false; status.textContent = `${error.message || ''}${uncertain ? ` ${text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')}` : ''}`; }
    } finally { if (alive()) { busy = false; controls(); } }
  }
  select.addEventListener('change', controls); refresh.addEventListener('click', read);
  save.addEventListener('click', async () => {
    if (!alive() || save.disabled) return;
    const target = select.value, expected_revision = view.revision;
    uncertaintyMarker = JSON.stringify({target, expected_revision}); uncertain = true; remember();
    busy = true; controls(); status.textContent = '';
    try {
      // Reverify/stage the exact image and confirm old-runtime cleanup before
      // the signed transaction completes. A transport timeout stays unknown.
      const result = await api('PUT', endpoint, {target, expected_revision}, 600_000);
      if (result?.target !== target || !revision(result.revision)) throw new Error(text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.'));
      uncertain = false; remember();
      if (!alive()) return;
      view = {...view, target, revision: result.revision}; uncertain = false; remember(); status.textContent = text('execution_saved', 'Execution target saved.');
    } catch (error) {
      uncertain = !error.status || error.status >= 500; remember();
      if (!alive()) return;
      status.textContent = `${error.message || ''}${uncertain ? ` ${text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')}` : ''}`;
    } finally { if (alive()) { busy = false; controls(); } }
  });
  document.addEventListener('mdx:lang-changed', labels); labels(); controls();
  return {root, load: read, dispose() { disposed = true; document.removeEventListener('mdx:lang-changed', labels); }};
}

// Called only for a server-issued, verified pre-install choice. Catalog labels
// alone never authorize a runtime. No default is preselected, even with one choice.
let executionDialogQueue = Promise.resolve();
export function choosePackageExecution(details) {
  const result = executionDialogQueue.then(() => showPackageExecution(details));
  executionDialogQueue = result.catch(() => {});
  return result;
}
function showPackageExecution(details) {
  const candidate = details?.candidate, options = details?.execution?.options;
  if (!candidate?.name || !candidate.version || !revision(candidate.sha256) || !optionsValid(options)) return Promise.reject(new Error('Invalid package execution choice'));
  return new Promise(resolve => {
    const opener = document.activeElement, dialog = element('dialog', document.body, 'development-dialog'); dialog.classList.add('execution-choice-dialog');
    const form = element('form', dialog); form.method = 'dialog';
    const header = element('div', form, 'development-dialog-header'), title = element('h3', header);
    const body = element('div', form, 'development-dialog-body');
    const summary = element('p', body, 'development-message'), note = element('p', body, 'development-message');
    summary.textContent = `${candidate.name} · ${candidate.version}`;
    const select = element('select', body); select.name = 'execution_target'; select.setAttribute('aria-label', text('delivery_targets', 'Delivery and architecture'));
    const placeholder = element('option', select); placeholder.value = '';
    for (const entry of options) { const option = element('option', select); option.value = entry.target; option.disabled = !entry.available; }
    const actions = element('div', form, 'development-dialog-footer'), cancel = element('button', actions, 'btn btn--sm btn--ghost'), submit = element('button', actions, 'btn btn--sm btn--success');
    cancel.type = 'button'; submit.type = 'submit'; submit.disabled = true;
    let decision = null, backdropPressed = false;
    dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
    dialog.addEventListener('click', event => { if (backdropPressed && event.target === dialog) dialog.close(); backdropPressed = false; });
    function labels() {
      title.textContent = text('install_choice', 'Choose how to run this application');
      note.textContent = text('install_choice_note', 'Only variants verified in this package are listed. Docker is managed outside Multidex.');
      placeholder.textContent = text('choose', 'Choose…'); cancel.textContent = text('cancel', 'Cancel'); submit.textContent = text('continue', 'Continue');
      for (const option of [...select.options].slice(1)) { const entry = options.find(item => item.target === option.value); option.textContent = developmentTarget(option.value, text).label + (entry.message ? ` — ${entry.message}` : ''); }
    }
    select.addEventListener('change', () => { submit.disabled = !options.some(option => option.target === select.value && option.available); });
    cancel.addEventListener('click', () => dialog.close());
    form.addEventListener('submit', event => { event.preventDefault(); if (submit.disabled) return; decision = {target: select.value, expected_sha256: candidate.sha256}; dialog.close(); });
    dialog.addEventListener('close', () => { document.removeEventListener('mdx:lang-changed', labels); dialog.remove(); opener?.focus?.({preventScroll: true}); resolve(decision); }, {once: true});
    document.addEventListener('mdx:lang-changed', labels); labels(); dialog.showModal(); select.focus();
  });
}
