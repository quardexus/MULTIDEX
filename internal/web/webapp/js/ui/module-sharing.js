import { api } from '../api.js';
import { showToast } from '../components/toast.js';
import { t } from '../i18n.js';
import { formatName } from '../util.js';
import { formatFriendlyError } from './friendly-errors.js';
import { createPackageSaveFeedback, getPackageSaveState, requestPackageSaveStatus, savePackageResponse } from './package-save.js';

// The Sharing column and the package download of the Dexus Engine table.

// The host's last answer: the table is redrawn far more often than it changes.
let enabled = false;
let apps = new Map();

export function setModuleSharing(sharing) {
  enabled = !!sharing.enabled;
  apps = new Map((sharing.apps || []).map(app => [app.name, app]));
  paintModuleSharing();
}

export function paintModuleSharing() {
  document.querySelector('.modules-table')?.classList.toggle('modules-table--sharing', enabled);
  document.querySelectorAll('.module-row .module-share').forEach(box => {
    const app = apps.get(box.dataset.app);
    box.checked = !!app?.shared;
    box.disabled = !app?.archived;
    box.title = app && !app.archived ? t('sharing.not_archived', 'Not archived yet. Reinstall the app to share it.') : '';
  });
}

export function bindModuleSharing(row) {
  row.querySelector('.module-share')?.addEventListener('change', event => shareModule(event.currentTarget));
  row.querySelector('.btn-download')?.addEventListener('click', event => downloadModule(event.currentTarget));
}

async function shareModule(box) {
  const name = box.dataset.app, shared = box.checked;
  const remember = value => { const app = apps.get(name); if (app) app.shared = value; };
  remember(shared);
  try {
    await api('PUT', `/api/v1/sharing/apps/${encodeURIComponent(name)}`, { shared });
    showToast(`${formatName(name)} ${shared ? 'is now shared' : 'is no longer shared'}`, 'success');
  } catch (err) {
    remember(!shared);
    paintModuleSharing();
    showToast(`Could not update sharing for ${formatName(name)}: ${formatFriendlyError(err, t)}`, 'error');
  }
}

// The host sends the archive of the active version.
async function downloadModule(btn) {
  const name = btn.dataset.app;
  if (getPackageSaveState()?.blocked) {
    requestPackageSaveStatus(); showToast(t('package_save.busy'), 'warning'); return;
  }
  const showResult = saved => {
    if (saved.state === 'completed') showToast(`${formatName(name)}: ${t('package_save.completed')}`, 'success');
    else if (saved.state === 'requested') showToast(t('package_save.requested'), 'info');
    else if (saved.state === 'unknown') showToast(t('package_save.unknown'), 'warning');
    else if (saved.state === 'failed') showToast(`${t('package_save.failed')}: ${saved.code}`, 'error');
  };
  const feedback = createPackageSaveFeedback(btn, {
    setBusy: busy => { btn.disabled = busy; }, onLateResult: showResult,
    refreshLabel: t('modal.refresh'), unknownLabel: t('package_save.unknown'),
  });
  btn.disabled = true;
  try {
    const resp = await fetch(`/api/v1/sharing/export/${encodeURIComponent(name)}`, { cache: 'no-store' });
    if (!resp.ok) {
      const detail = await resp.json().catch(() => null);
      throw new Error(detail?.error || `HTTP ${resp.status}`);
    }
    const dispo = resp.headers.get('Content-Disposition') || '';
    const m = dispo.match(/filename="?([^";]+)"?/);
    const suggested = ((m && m[1]) || `${name}.qbox`).replace(/\.qdex$/i, '.qbox');
    const filename = /\.qbox$/i.test(suggested) ? suggested : `${suggested}.qbox`;
    showResult(await savePackageResponse(resp, filename, { onState: feedback.onState }));
  } catch (err) {
    showToast(`${t(err.code === 'save_busy' ? 'package_save.busy' : 'package_save.failed')}: ${err.message}`, 'error');
  } finally {
    feedback.finish();
  }
}
