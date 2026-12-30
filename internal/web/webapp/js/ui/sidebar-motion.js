// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// The Windows desktop bridge queries the transport of this session only.
// Never infer it from a browser's user agent or persist it in preferences.
export function initSidebarMotion() {
  if (typeof window.nativeRemoteDesktop !== 'function') return;
  const preference = matchMedia('(prefers-reduced-motion: reduce)');
  let generation = 0;
  async function refresh() {
    const ticket = ++generation;
    let remote = false;
    if (preference.matches) {
      try { remote = (await window.nativeRemoteDesktop()) === true; }
      catch { /* An unavailable bridge leaves the system preference in effect. */ }
    }
    if (generation !== ticket) return;
    const root = document.documentElement;
    if (root.hasAttribute('data-mdx-rdp') === remote) return;
    root.toggleAttribute('data-mdx-rdp', remote);
    document.dispatchEvent(new Event('mdx:sidebar-motion'));
  }
  window.addEventListener('focus', refresh);
  window.addEventListener('pageshow', refresh);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
  preference.addEventListener('change', refresh);
  refresh();
}
