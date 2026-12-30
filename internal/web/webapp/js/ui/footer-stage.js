// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Until January 1, 2027 UTC. Later releases keep the static [beta] in index.html.
// This describes the application, not the signed-in account's title.
export function initFooterStage() {
  const label = document.querySelector('#sidebarVersionButton .footer-stage');
  if (!label) return;
  const cutoff = Date.parse('2027-01-01T00:00:00Z');
  let timer;
  function refresh() {
    clearTimeout(timer);
    const remaining = cutoff - Date.now();
    if (remaining <= 0) {
      label.textContent = '[beta]';
      document.removeEventListener('visibilitychange', refresh);
      window.removeEventListener('pageshow', refresh);
      return;
    }
    label.textContent = '[alpha]';
    timer = setTimeout(refresh, Math.min(remaining, 86400000));
  }
  document.addEventListener('visibilitychange', refresh);
  window.addEventListener('pageshow', refresh);
  refresh();
}
