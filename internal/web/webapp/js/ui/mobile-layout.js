import { t } from '../i18n.js';

// Width determines the layout. The second clause covers a phone rotated into
// landscape without changing ordinary mouse/keyboard desktop windows.
export const mobileLayoutQuery = '(max-width: 767px), (max-width: 950px) and (max-height: 500px) and (pointer: coarse)';

export function initMobileLayout() {
  const root = document.documentElement, layout = document.querySelector('.app-layout');
  const sidebar = document.getElementById('sidebar'), main = document.querySelector('.main-content');
  const panel = document.getElementById('agent-panel');
  if (!layout || !sidebar || !main || !panel || document.getElementById('mobileMenuToggle')) return;
  const media = window.matchMedia(mobileLayoutQuery);
  const header = document.createElement('header'); header.className = 'mobile-shell-header';
  const makeButton = (id, path) => {
    const button = document.createElement('button'); button.id = id; button.type = 'button'; button.className = 'mobile-shell-button';
    if (path) button.innerHTML = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="${path}"/></svg>`;
    return button;
  };
  const menu = makeButton('mobileMenuToggle', 'M4 6h16M4 12h16M4 18h16');
  menu.setAttribute('aria-controls', 'sidebar'); menu.setAttribute('aria-expanded', 'false');
  const brand = document.createElement('span'); brand.className = 'mobile-shell-brand'; brand.textContent = 'MULTIDEX';
  // The chat button wears the AI mark of the desktop agent tab (#agent-fab).
  // The button is named by labels(); the mark itself is not announced.
  const chat = makeButton('mobileChatToggle');
  const mark = document.createElement('span'); mark.className = 'agent-title'; mark.setAttribute('aria-hidden', 'true'); mark.textContent = 'AI';
  chat.append(mark);
  chat.setAttribute('aria-controls', 'agent-panel');
  header.append(menu, brand, chat); layout.prepend(header);
  const close = makeButton('mobileNavClose', 'm6 6 12 12M18 6 6 18');
  sidebar.querySelector('.sidebar-brand')?.append(close);
  const backdrop = document.createElement('button'); backdrop.type = 'button'; backdrop.id = 'mobileNavBackdrop';
  backdrop.className = 'mobile-nav-backdrop'; backdrop.tabIndex = -1; layout.append(backdrop);
  let active = false, navOpen = false, viewportFrame = 0, desktopChatOpen = false;
  const inert = new Map();
  function ownInert(node, value) {
    if (value) { if (!inert.has(node)) inert.set(node, node.inert); node.inert = true; }
    else if (inert.has(node)) { node.inert = inert.get(node); inert.delete(node); }
  }
  function labels() {
    const aiOpen = panel.classList.contains('open');
    for (const [button, label] of [[menu, t('ui.toggle_menu')], [close, t('ui.toggle_menu')], [backdrop, t('ui.toggle_menu')], [chat, t(aiOpen ? 'agent.close' : 'agent.chat')]]) {
      button.title = label; button.setAttribute('aria-label', label);
    }
    chat.setAttribute('aria-expanded', String(aiOpen));
  }
  function exposure() {
    const aiOpen = panel.classList.contains('open');
    ownInert(sidebar, active && !navOpen);
    ownInert(main, active && (navOpen || aiOpen));
    ownInert(panel, active && navOpen);
    ownInert(header, active && navOpen);
    root.classList.toggle('mobile-chat-open', active && aiOpen);
    labels();
    if (active && !aiOpen && panel.contains(document.activeElement)) chat.focus();
  }
  function setNav(value, restoreFocus = false) {
    navOpen = active && value;
    root.classList.toggle('mobile-nav-open', navOpen);
    menu.setAttribute('aria-expanded', String(navOpen));
    exposure();
    if (navOpen) close.focus();
    else if (active && (restoreFocus || sidebar.contains(document.activeElement))) menu.focus();
  }
  function viewport() {
    viewportFrame = 0;
    if (!active) return;
    const view = window.visualViewport;
    // Pinch zoom is not a keyboard resize: preserve zoom and normal panning.
    const usable = view && Math.abs(view.scale - 1) < .01;
    root.style.setProperty('--mdx-mobile-vh', `${usable ? Math.min(window.innerHeight, view.height) : window.innerHeight}px`);
    root.style.setProperty('--mdx-mobile-top', `${usable ? Math.max(0, view.offsetTop) : 0}px`);
  }
  function scheduleViewport() {
    if (active && !viewportFrame) viewportFrame = window.requestAnimationFrame(viewport);
  }
  function layoutChanged() {
    const changed = active !== media.matches;
    if (changed && media.matches) desktopChatOpen = panel.classList.contains('open');
    if (changed && !media.matches && panel.classList.contains('open') !== desktopChatOpen) {
      // Use the normal visibility lifecycle while the mobile preference guard
      // still applies. Mobile navigation does not overwrite the desktop view.
      document.getElementById(desktopChatOpen ? 'agent-fab' : 'agent-close')?.click();
    }
    active = media.matches;
    if (active) root.dataset.mdxLayout = 'mobile';
    else {
      delete root.dataset.mdxLayout;
      root.style.removeProperty('--mdx-mobile-vh'); root.style.removeProperty('--mdx-mobile-top');
      if (viewportFrame) window.cancelAnimationFrame(viewportFrame); viewportFrame = 0;
    }
    setNav(false); viewport();
    if (changed) document.dispatchEvent(new CustomEvent('mdx:layout-mode-changed', {detail: {mobile: active}}));
  }
  menu.addEventListener('click', () => setNav(!navOpen));
  close.addEventListener('click', () => setNav(false, true));
  backdrop.addEventListener('click', () => setNav(false, true));
  chat.addEventListener('click', () => {
    if (!active) return;
    setNav(false);
    document.getElementById(panel.classList.contains('open') ? 'agent-close' : 'agent-fab')?.click();
  });
  sidebar.addEventListener('click', event => {
    if (active && event.target.closest('.nav-item')) {
      // Explicit navigation leaves the full-screen chat. A resize or a
      // background section event alone must not close the user's chat.
      if (panel.classList.contains('open')) document.getElementById('agent-close')?.click();
      setNav(false);
    }
  });
  document.addEventListener('mdx:section-changed', () => { if (active) setNav(false); });
  document.addEventListener('mdx:lang-changed', labels);
  document.addEventListener('keydown', event => {
    if (!active || !navOpen || document.querySelector('dialog[open], .modal-overlay:not(.hidden)')) return;
    if (event.key === 'Escape') { event.preventDefault(); setNav(false, true); return; }
    if (event.key !== 'Tab') return;
    const targets = [...sidebar.querySelectorAll('a[href],button:not(:disabled),input:not(:disabled),select:not(:disabled),[tabindex="0"]')]
      .filter(node => !node.closest('[inert]') && node.getClientRects().length);
    const first = targets[0], last = targets.at(-1);
    if (!first) return;
    if (event.shiftKey && (document.activeElement === first || !sidebar.contains(document.activeElement))) { event.preventDefault(); last.focus(); }
    else if (!event.shiftKey && (document.activeElement === last || !sidebar.contains(document.activeElement))) { event.preventDefault(); first.focus(); }
  });
  new MutationObserver(exposure).observe(panel, {attributes: true, attributeFilter: ['class']});
  media.addEventListener('change', layoutChanged);
  window.addEventListener('resize', scheduleViewport);
  window.visualViewport?.addEventListener('resize', scheduleViewport);
  window.visualViewport?.addEventListener('scroll', scheduleViewport);
  // No desktop preference is changed on entry, rotation, or leaving mobile.
  layoutChanged();
}
