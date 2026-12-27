import { bindText, unbindText } from '../i18n.js';

// The shell's own modal dialog for Settings → Security and the "What to
// restore" window: a native <dialog> in the host
// theme, never window.confirm. Escape and the backdrop cancel, Tab stays
// inside, every text is bound to the language and follows a switch while the
// dialog is open, and the dialog sits on whole pixels. The inner sizes are
// whole pixels by the stylesheet (assets/security.css); only the centred
// origin can fall on a half pixel, so it is pinned when the dialog opens and
// whenever its size or the viewport changes.

let serial = 0;

// A text is a string or a render function (tr) => string bound to the
// translation engine.
export function setText(node, text) {
  if (typeof text === 'function') bindText(node, text);
  else node.textContent = text ?? '';
  return node;
}

export function element(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) setText(node, text);
  return node;
}

export function button(className, text, onClick) {
  const node = element('button', className);
  node.type = 'button';
  const label = element('span', 'mdx-security-button-text', text);
  node.append(label);
  if (onClick) node.addEventListener('click', onClick);
  return node;
}

// Pins the dialog's centred origin to the whole pixel at or above and left of
// where the browser put it. Margins are measured from where a zero margin puts
// the dialog, so the phone layout's own placement still holds.
function pinToWholePixels(dialog) {
  if (!dialog.open) return;
  dialog.style.marginTop = dialog.style.marginLeft = '';
  const natural = dialog.getBoundingClientRect();
  if (!(natural.top % 1) && !(natural.left % 1)) return;
  dialog.style.marginTop = dialog.style.marginLeft = '0px';
  const origin = dialog.getBoundingClientRect();
  dialog.style.marginTop = `${Math.floor(natural.top) - origin.top}px`;
  dialog.style.marginLeft = `${Math.floor(natural.left) - origin.left}px`;
}

const FOCUSABLE = 'button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])';

// createSecurityDialog opens a modal dialog with a title, a content area the
// caller fills and an action bar. onCancel runs for Escape, the backdrop and
// a dismissed page; it is not called while the dialog is busy, so a request
// in flight is never abandoned with an unknown outcome.
export function createSecurityDialog({className = '', title, opener = null, onCancel = null, describedBy = null}) {
  const previousFocus = opener || document.activeElement;
  const dialog = document.createElement('dialog');
  dialog.className = `mdx-security-dialog ${className}`.trim();
  const body = element('div', 'mdx-security-body');
  const heading = element('h2', 'mdx-security-title', title);
  heading.id = `mdx-security-title-${++serial}`;
  dialog.setAttribute('aria-labelledby', heading.id);
  const content = element('div', 'mdx-security-content');
  const actions = element('div', 'mdx-security-actions');
  body.append(heading, content);
  dialog.append(body, actions);

  let busy = false, closed = false, backdropPressed = false, observer = null;
  const place = () => { try { pinToWholePixels(dialog); } catch { /* cosmetic only */ } };
  const handle = {
    dialog, body, heading, content, actions,
    get busy() { return busy; },
    get closed() { return closed; },
    setBusy(value) {
      busy = Boolean(value);
      dialog.setAttribute('aria-busy', String(busy));
      dialog.classList.toggle('is-busy', busy);
    },
    describe(node) {
      if (!node.id) node.id = `mdx-security-text-${++serial}`;
      dialog.setAttribute('aria-describedby', node.id);
    },
    place,
    focus(target) {
      const node = typeof target === 'string' ? dialog.querySelector(target) : target;
      (node || dialog.querySelector(FOCUSABLE))?.focus({preventScroll: true});
    },
    close() {
      if (closed) return;
      closed = true;
      window.removeEventListener('pagehide', dismiss);
      window.removeEventListener('resize', place);
      observer?.disconnect();
      if (dialog.open) dialog.close();
      unbindText(dialog);
      dialog.remove();
      if (previousFocus?.isConnected) previousFocus.focus({preventScroll: true});
    },
    cancel() {
      if (busy || closed) return;
      if (onCancel) onCancel();
      else handle.close();
    },
  };
  const dismiss = () => handle.cancel();
  dialog.addEventListener('cancel', event => { if (event.target !== dialog) return; event.preventDefault(); handle.cancel(); });
  dialog.addEventListener('close', () => { if (!closed) handle.close(); });
  dialog.addEventListener('keydown', event => {
    if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); handle.cancel(); return; }
    if (event.key !== 'Tab') return;
    const targets = [...dialog.querySelectorAll(FOCUSABLE)].filter(node => node.getClientRects().length);
    if (!targets.length) return;
    event.preventDefault();
    const index = targets.indexOf(document.activeElement);
    const next = index < 0 ? (event.shiftKey ? targets.length - 1 : 0) : (index + (event.shiftKey ? targets.length - 1 : 1)) % targets.length;
    targets[next].focus({preventScroll: true});
  });
  dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
  dialog.addEventListener('click', event => {
    if (backdropPressed && event.target === dialog) handle.cancel();
    backdropPressed = false;
  });
  if (describedBy) handle.describe(describedBy);
  window.addEventListener('pagehide', dismiss);
  window.addEventListener('resize', place);
  document.body.appendChild(dialog);
  try { dialog.showModal(); }
  catch { handle.close(); return null; }
  // The parts that carry text change size with a language switch or a new
  // state; never observe the dialog itself, whose margin this changes.
  if (typeof ResizeObserver === 'function') {
    observer = new ResizeObserver(place);
    observer.observe(body);
    observer.observe(actions);
  }
  place();
  return handle;
}
