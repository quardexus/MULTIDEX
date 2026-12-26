import { loadProviderSettings } from './provider-settings.js';
import { api } from '../api.js';
import { showToast } from '../components/toast.js';
import { t, bindText } from '../i18n.js';
import { currentTheme, setTheme } from '../theme.js';
import { initDevelopmentEnvironments, loadDevelopmentEnvironments } from './development-environments.js';
import { confirmDialog } from './confirm-dialog.js';

let closePreferenceRevision = 0;
let localhostSwitching = false;
let mcpPortRevision = 0;
const mcpPermissionKeys = ['read', 'development', 'app_api', 'app_ui', 'install', 'main_agent', 'host_control', 'maintenance'];
const mcpPermissionRevisions = Object.fromEntries(mcpPermissionKeys.map(key => [key, 0]));

function renderMCPEndpoint() {
  const input = document.getElementById('mcpPortSetting');
  const endpoint = document.getElementById('mcpEndpoint');
  if (!endpoint) return;
  const port = Number(input?.dataset.activePort) || 0;
  bindText(endpoint, (tr) => port
    ? `http://127.0.0.1:${port}/mcp`
    : tr('settings.mcp_port_off', 'MCP disabled'));
}

export function initSettings() {
  initDevelopmentEnvironments();
  // Theme is a client preference: setTheme() persists it and repaints the
  // shell, no server round-trip. Runs after initTheme(), so currentTheme()
  // already reflects the stored choice.
  const themeSel = document.getElementById('themeSetting');
  if (themeSel) {
    themeSel.value = currentTheme();
    themeSel.addEventListener('change', () => {
      setTheme(themeSel.value);
      // setTheme ignores names outside the contract allowlist; reflect
      // whatever actually took effect.
      themeSel.value = currentTheme();
    });
    // The host's stored theme can replace the local one after this picker rendered.
    document.addEventListener('mdx:theme-changed', () => { themeSel.value = currentTheme(); });
  }

  const autostartCb = document.getElementById('autostartDexusSetting');
  if (autostartCb) {
    autostartCb.addEventListener('change', async (e) => {
      try {
        await api('PUT', '/api/v1/settings', { autostart_modules: e.target.checked });
      } catch (err) {
        console.error('Failed to save setting:', err);
        e.target.checked = !e.target.checked;
      }
    });
  }

  const openBrowserCb = document.getElementById('openBrowserSetting');
  if (openBrowserCb) {
    openBrowserCb.addEventListener('change', async (e) => {
      try {
        await api('PUT', '/api/v1/settings', { open_browser: e.target.checked });
      } catch (err) {
        console.error('Failed to save setting:', err);
        e.target.checked = !e.target.checked;
      }
    });
  }

  const closeToTrayCb = document.getElementById('closeToTraySetting');
  if (closeToTrayCb) {
    closeToTrayCb.addEventListener('change', async () => {
      closePreferenceRevision += 1;
      const previous = closeToTrayCb.dataset.value !== 'false';
      const desired = closeToTrayCb.checked;
      closeToTrayCb.disabled = true;
      try {
        await api('PUT', '/api/v1/settings', { close_to_tray: desired });
      } catch (err) {
        closeToTrayCb.checked = previous;
        // A disk error can leave a setting applied for this run. Show the
        // authoritative live value rather than claiming it was rolled back.
        try {
          const current = await api('GET', '/api/v1/settings');
          closeToTrayCb.checked = current.close_to_tray ?? previous;
        } catch (_) { /* retain the last known value if the host is offline */ }
        showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
      } finally {
        closePreferenceRevision += 1;
        closeToTrayCb.dataset.value = String(closeToTrayCb.checked);
        closeToTrayCb.disabled = false;
      }
    });
  }

  const busPolicy = document.getElementById('busPolicySetting');
  if (busPolicy) {
    busPolicy.addEventListener('change', async (event) => {
      const previous = busPolicy.dataset.value || 'open';
      const desired = event.target.value;
      try {
        await api('PUT', '/api/v1/settings', {bus_policy_mode: desired});
        busPolicy.dataset.value = desired;
      } catch (err) {
        busPolicy.value = previous;
        try {
          const current = await api('GET', '/api/v1/settings');
          if (current?.bus_policy_mode) {
            busPolicy.value = current.bus_policy_mode;
            busPolicy.dataset.value = current.bus_policy_mode;
          }
        } catch (_) { /* retain the last known value if the host is offline */ }
        showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
        return;
      }
      try {
        const report = await api('GET', '/api/v1/bus/seed');
        const undeclared = (report.observed || []).filter(item => !item.declared).length;
        if (desired === 'declared' && undeclared) {
          showToast(`${undeclared} observed app connection(s) are not declared and will now be blocked.`, 'warning');
          return;
        }
      } catch (_) { /* policy is saved; seed report is advisory */ }
      showToast(`App API policy: ${desired}`, 'success');
    });
  }

  const onlyLocalhostCb = document.getElementById('onlyLocalhostSetting');
  if (onlyLocalhostCb) {
    onlyLocalhostCb.addEventListener('change', () => {
      // One switch at a time: a click while the previous one is still asked
      // about or applied puts the box back as it was.
      if (localhostSwitching) { onlyLocalhostCb.checked = !onlyLocalhostCb.checked; return; }
      localhostSwitching = true;
      return switchOnlyLocalhost(onlyLocalhostCb, onlyLocalhostCb.checked)
        .finally(() => { localhostSwitching = false; });
    });
  }

  for (const key of mcpPermissionKeys) {
    const checkbox = document.getElementById(`mcpPermission_${key}`);
    if (!checkbox) continue;
    checkbox.addEventListener('change', async () => {
      if (checkbox.disabled) return;
      const previous = checkbox.dataset.value === 'true';
      const desired = checkbox.checked;
      if (desired === previous) return;
      mcpPermissionRevisions[key] += 1;
      checkbox.disabled = true;
      try {
        // A one-group patch cannot overwrite another concurrent checkbox save.
        await api('PUT', '/api/v1/settings', {mcp_permissions: {[key]: desired}});
      } catch (err) {
        checkbox.checked = previous;
        try {
          const current = await api('GET', '/api/v1/settings');
          if (typeof current.mcp_permissions?.[key] === 'boolean') {
            checkbox.checked = current.mcp_permissions[key];
          }
        } catch (_) { /* retain the last confirmed permission */ }
        showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
      } finally {
        mcpPermissionRevisions[key] += 1;
        checkbox.dataset.value = String(checkbox.checked);
        checkbox.disabled = false;
      }
    });
  }

  const mcpPort = document.getElementById('mcpPortSetting');
  if (mcpPort) {
    const commitMCPPort = async () => {
      if (mcpPort.disabled) return;
      const raw = mcpPort.value.trim();
      const desired = raw === '' ? 0 : (/^[0-9]+$/.test(raw) ? Number(raw) : NaN);
      const previous = mcpPort.dataset.value ?? '';
      if (desired === (Number(previous) || 0) && desired === (Number(mcpPort.dataset.activePort) || 0)) {
        mcpPort.value = previous;
        return;
      }
      if (!Number.isInteger(desired) || desired < 0 || desired > 65535) {
        mcpPort.value = previous;
        showToast(t('settings.mcp_port_invalid', 'An MCP port must be a whole number between 0 and 65535'), 'error');
        return;
      }
      mcpPortRevision += 1;
      mcpPort.disabled = true;
      try {
        await api('PUT', '/api/v1/settings', {mcp_port: desired});
        mcpPort.value = desired ? String(desired) : '';
        mcpPort.dataset.activePort = String(desired);
        showToast(desired
          ? `${t('settings.mcp_port_on', 'MCP is on, port')}: ${desired}`
          : t('settings.mcp_port_off', 'MCP disabled'), 'success');
      } catch (err) {
        mcpPort.value = previous;
        // Binding can succeed before persistence fails. Reflect the actual
        // listener instead of advertising a port that has already been closed.
        try {
          const current = await api('GET', '/api/v1/settings');
          const port = Number(current.mcp_port) || 0;
          mcpPort.value = port ? String(port) : '';
          mcpPort.dataset.activePort = String(Number(current.mcp_port_active) || 0);
        } catch (_) { /* retain the last confirmed value */ }
        showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
      } finally {
        mcpPortRevision += 1;
        mcpPort.dataset.value = mcpPort.value;
        mcpPort.disabled = false;
        renderMCPEndpoint();
      }
    };
    mcpPort.addEventListener('change', commitMCPPort);
    mcpPort.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') { event.preventDefault(); mcpPort.blur(); }
    });
    renderMCPEndpoint();
  }

  // The diagnostic debug port is applied hot on the server: a successful save
  // means the port is already listening (or already gone). Commit on blur and
  // on Enter rather than per keystroke, so typing "8099" does not try to bind
  // 8, 80 and 809 on the way.
  const debugPort = document.getElementById('debugPortSetting');
  if (debugPort) {
    const commitDebugPort = async () => {
      const raw = debugPort.value.trim();
      // Keep the control free of native number-input spinner buttons. The
      // text field still accepts decimal digits only and is range-checked
      // before anything reaches the server.
      const desired = raw === '' ? 0 : (/^[0-9]+$/.test(raw) ? Number(raw) : NaN);
      const previous = debugPort.dataset.value ?? '';
      if (String(desired) === String(previous === '' ? 0 : Number(previous))) return;
      if (!Number.isInteger(desired) || desired < 0 || desired > 65535) {
        debugPort.value = previous;
        showToast(t('settings.debug_port_invalid', 'A debug port must be a whole number between 0 and 65535'), 'error');
        return;
      }
      try {
        await api('PUT', '/api/v1/settings', { debug_port: desired });
        debugPort.dataset.value = desired ? String(desired) : '';
        if (desired) debugPort.value = String(desired);
        else debugPort.value = '';
        showToast(
          desired
            ? `${t('settings.debug_port_on', 'Diagnostic port open — full agent control')}: ${desired}`
            : t('settings.debug_port_off', 'Diagnostic port closed'),
          desired ? 'warning' : 'success',
        );
      } catch (err) {
        debugPort.value = previous;
        try {
          const current = await api('GET', '/api/v1/settings');
          if (current && Object.hasOwn(current, 'debug_port')) {
            const live = current.debug_port ? String(current.debug_port) : '';
            debugPort.value = live;
            debugPort.dataset.value = live;
          }
        } catch (_) { /* retain the last known value if the host is offline */ }
        showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
      }
    };
    debugPort.addEventListener('change', commitDebugPort);
    debugPort.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') { e.preventDefault(); debugPort.blur(); }
    });
  }
}

// Without an admin token, turning "Only localhost" off gives every device on
// the local network full control of Multidex. That is intended, but it is
// applied only once the user has read it: a turn-off asks first, and "Don't
// show again" there leaves later turn-offs with the alert alone. With a token
// the network has to present it, so the switch applies at once, as before.
// Cancel sends nothing; the box keeps showing the live setting meanwhile.
async function switchOnlyLocalhost(checkbox, restricted) {
  let tokenSet = null, remember = false;
  if (!restricted) {
    const [token, hidden] = await Promise.all([adminTokenConfigured(), lanDisclaimerHidden()]);
    tokenSet = token;
    if (tokenSet !== true && !hidden) {
      checkbox.checked = true;
      const accepted = await confirmDialog({
        title: tr => tr('settings.lan_disclaimer_title', 'Allow access from the local network?'),
        message: tr => tr('settings.lan_disclaimer_text', 'No password is set: any device on your local network will get full control of Multidex — apps, settings, the agent and the Quardexus account in your profile. Continue only on a network you trust.'),
        confirmLabel: tr => tr('settings.lan_disclaimer_confirm', 'Allow access'),
        cancelLabel: tr => tr('modal.cancel', 'Cancel'),
        icon: 'warning', wholePixels: true, opener: checkbox,
        checkbox: {
          label: tr => tr('settings.lan_disclaimer_hide', 'Don’t show again'),
          onChange: checked => { remember = checked; },
        },
      });
      if (!accepted) return;
    }
  }
  checkbox.checked = restricted;
  try {
    await api('PUT', '/api/v1/settings', { only_localhost: restricted });
  } catch (err) {
    // A rejected switch used to revert in silence, which read as a dead
    // checkbox. Say what the server said and read back the live value.
    console.error('Failed to save setting:', err);
    checkbox.checked = !restricted;
    try {
      const current = await api('GET', '/api/v1/settings');
      if (typeof current?.only_localhost === 'boolean') checkbox.checked = current.only_localhost;
    } catch (_) { /* retain the last known value if the host is offline */ }
    showToast(`${t('settings.save_failed', 'Could not save the setting')}: ${err.message}`, 'error');
    return;
  }
  if (restricted) {
    showToast(t('settings.localhost_on', 'API restricted to this machine'), 'success');
    return;
  }
  if (remember) {
    // Kept only for a turn-off that took effect. Should the host not keep it,
    // the next turn-off asks again, which is the safe side.
    try { await api('PUT', '/api/v1/ui/preferences', { ui_hide_lan_disclaimer: true }); }
    catch (err) { console.warn('Could not keep "Don’t show again" for the network warning:', err); }
  }
  // Switching the interface is instant and needs no credentials, but the
  // exposed side deserves a word: without an admin token the API answers
  // the whole local network.
  const open = tokenSet !== true;
  showToast(
    open
      ? t('settings.localhost_off_open', 'API is now reachable from the local network — no password is set')
      : t('settings.localhost_off', 'API is now reachable from the local network'),
    open ? 'warning' : 'info',
  );
}

// adminTokenConfigured reports whether the API has an admin token behind it:
// true or false as the auth-session endpoint publishes it, null when the host
// could not say. Unknown is treated like "no token": warn rather than skip.
async function adminTokenConfigured() {
  try {
    const session = await api('GET', '/api/v1/auth/session');
    return typeof session?.configured === 'boolean' ? session.configured : null;
  } catch (_) {
    return null;
  }
}

// "Don't show again" is kept by the host beside the theme and the language, so
// every window and client of this installation agrees. Unknown asks again.
async function lanDisclaimerHidden() {
  try {
    return (await api('GET', '/api/v1/ui/preferences'))?.ui_hide_lan_disclaimer === true;
  } catch (_) {
    return false;
  }
}

export async function loadSettings() {
  void loadDevelopmentEnvironments();
  void loadProviderSettings();
  const closeRevision = closePreferenceRevision;
  const mcpRevision = mcpPortRevision;
  const permissionRevisions = {...mcpPermissionRevisions};
  try {
    const settings = await api('GET', '/api/v1/settings');
    const cb = document.getElementById('autostartDexusSetting');
    if (cb) cb.checked = settings.autostart_modules ?? true;
    const ob = document.getElementById('openBrowserSetting');
    if (ob) ob.checked = settings.open_browser ?? true;
    const closeToTray = document.getElementById('closeToTraySetting');
    if (closeToTray && !closeToTray.disabled && closeRevision === closePreferenceRevision) {
      closeToTray.checked = settings.close_to_tray ?? true;
      closeToTray.dataset.value = String(closeToTray.checked);
    }
    const ola = document.getElementById('onlyLocalhostSetting');
    if (ola) ola.checked = settings.only_localhost ?? true;
    const policy = document.getElementById('busPolicySetting');
    if (policy) {
      policy.value = settings.bus_policy_mode || 'open';
      policy.dataset.value = policy.value;
    }
    const mcpPort = document.getElementById('mcpPortSetting');
    if (mcpPort && !mcpPort.disabled && mcpRevision === mcpPortRevision) {
      const port = Number(settings.mcp_port) || 0;
      mcpPort.value = port ? String(port) : '';
      mcpPort.dataset.value = mcpPort.value;
      mcpPort.dataset.activePort = String(Number(settings.mcp_port_active) || 0);
      renderMCPEndpoint();
    }
    for (const key of mcpPermissionKeys) {
      const checkbox = document.getElementById(`mcpPermission_${key}`);
      const value = settings.mcp_permissions?.[key];
      if (checkbox && typeof value === 'boolean' && permissionRevisions[key] === mcpPermissionRevisions[key]
          && (!checkbox.disabled || checkbox.dataset.value === undefined)) {
        checkbox.checked = value;
        checkbox.dataset.value = String(value);
        checkbox.disabled = false;
      }
    }
    const debugPort = document.getElementById('debugPortSetting');
    if (debugPort) {
      const port = Number(settings.debug_port) || 0;
      debugPort.value = port ? String(port) : '';
      debugPort.dataset.value = debugPort.value;
    }
  } catch (e) {
    console.error('loadSettings error:', e);
  }
}
