import { t } from '../i18n.js';

let conversationImageViewer = null;

export function closeConversationImage(restoreFocus = true, source = '') {
  if (!source || conversationImageViewer?.source === source) conversationImageViewer?.close(restoreFocus);
}

// A native modal stays inside the webview and makes the underlying chat inert.
// It also owns keyboard focus without affecting the chat's scroll position.
export function openConversationImage(source, opener) {
  if (!source) return;
  closeConversationImage(false);
  const previousFocus = opener || document.activeElement;
  const dialog = document.createElement('dialog'); dialog.className = 'agent-image-viewer';
  const closeButton = document.createElement('button'); closeButton.type = 'button';
  closeButton.className = 'agent-image-close'; closeButton.textContent = '×';
  const image = document.createElement('img'); image.className = 'agent-image-full hidden'; image.alt = '';
  const status = document.createElement('div'); status.className = 'agent-image-status'; status.setAttribute('role', 'status');
  dialog.append(closeButton, image, status);
  let closed = false, state = 'loading', backdropPressed = false;
  const translate = () => {
    dialog.setAttribute('aria-label', t('agent.image_view'));
    closeButton.title = t('agent.image_close'); closeButton.setAttribute('aria-label', closeButton.title);
    status.textContent = state === 'error' ? t('agent.image_load_error') : t('home.loading');
  };
  const close = (restoreFocus = true) => {
    if (closed) return;
    closed = true;
    if (conversationImageViewer?.dialog === dialog) conversationImageViewer = null;
    document.removeEventListener('mdx:lang-changed', translate);
    window.removeEventListener('pagehide', dismiss);
    dialog.close(); dialog.remove(); image.removeAttribute('src');
    if (restoreFocus && previousFocus?.isConnected) previousFocus.focus({preventScroll: true});
  };
  const dismiss = () => close(false);
  closeButton.addEventListener('click', () => close());
  dialog.addEventListener('cancel', event => { event.preventDefault(); close(); });
  dialog.addEventListener('close', () => close());
  dialog.addEventListener('keydown', event => {
    if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(); }
    if (event.key === 'Tab') { event.preventDefault(); closeButton.focus({preventScroll: true}); }
  });
  dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
  dialog.addEventListener('click', event => { if (backdropPressed && event.target === dialog) close(); backdropPressed = false; });
  image.addEventListener('load', () => {
    if (closed) return;
    state = 'ready'; image.classList.remove('hidden'); status.classList.add('hidden');
  });
  image.addEventListener('error', () => {
    if (closed) return;
    state = 'error'; image.classList.add('hidden'); status.classList.remove('hidden'); translate();
  });
  document.addEventListener('mdx:lang-changed', translate);
  window.addEventListener('pagehide', dismiss);
  translate(); document.body.appendChild(dialog);
  conversationImageViewer = {dialog, source, close};
  dialog.showModal(); closeButton.focus({preventScroll: true}); image.src = source;
}
