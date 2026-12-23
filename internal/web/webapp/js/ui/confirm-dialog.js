import { bindText, unbindText } from '../i18n.js';

let activeConfirmation = null;
let confirmationSerial = 0;

const ICONS = {
  delete: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7h16M9 7V4h6v3M6 7l1 13h10l1-13M10 10v7m4-7v7"/></svg>',
  warning: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4 2.8 19.5h18.4L12 4Zm0 6v4.5m0 3h.01"/></svg>',
  unload: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.65" stroke-linecap="round" stroke-linejoin="round"><path d="M12 5.5 19.5 14h-15L12 5.5ZM5 18h14"/></svg>',
  stop: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.65" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="8.5"/><rect x="9" y="9" width="6" height="6" rx="1"/></svg>',
  update: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.65" stroke-linecap="round" stroke-linejoin="round"><path d="M12 5.5v10m0-10-4 4m4-4 4 4M5.5 18.5h13"/></svg>',
};

// A text is a string, or a render function (tr) => string that is bound to the
// translation engine, so an open dialog follows a language switch.
function setText(node, text) {
  if (typeof text === 'function') bindText(node, text);
  else node.textContent = text;
}

// The browser centres a modal dialog at (viewport - size) / 2, half a pixel off
// whenever that difference is odd, and the fractional line heights of the
// title and the message leave the checkbox and the buttons below them on a
// fraction too; a control on a half pixel is drawn blurred and its label off
// its optical middle. On request the message and the body are padded to whole
// pixels and the dialog is pinned to the whole pixel at or above and left of
// where the browser put it, when it opens and whenever the text (a language
// switch) or the viewport changes. Margins are measured, not read back from
// the computed style, which Chromium rounds to six digits; the margin that
// pins the dialog is taken from where a zero margin puts it, so the phone
// layout's own top placement still holds.
export function keepOnWholePixels(dialog, body, description, parts) {
  const place = () => {
    if (!dialog.open) return;
    dialog.style.marginTop = dialog.style.marginLeft = description.style.paddingBottom = body.style.paddingBottom = '';
    const end = description.getBoundingClientRect().bottom - body.getBoundingClientRect().top;
    if (end % 1) description.style.paddingBottom = `${Math.ceil(end) - end}px`;
    const height = body.getBoundingClientRect().height;
    if (height % 1) body.style.paddingBottom = `${parseFloat(getComputedStyle(body).paddingBottom) + Math.ceil(height) - height}px`;
    const natural = dialog.getBoundingClientRect();
    if (!(natural.top % 1) && !(natural.left % 1)) return;
    dialog.style.marginTop = dialog.style.marginLeft = '0px';
    const origin = dialog.getBoundingClientRect();
    dialog.style.marginTop = `${Math.floor(natural.top) - origin.top}px`;
    dialog.style.marginLeft = `${Math.floor(natural.left) - origin.left}px`;
  };
  place();
  // The content boxes of the parts that carry text, never of the dialog or the
  // body: the padding set here changes those, and an observer of them would
  // report its own correction again as a loop. Once the dialog reaches its
  // maximum height and scrolls, new text changes only these parts anyway.
  const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(place) : null;
  for (const part of parts) observer?.observe(part);
  window.addEventListener('resize', place);
  return () => { observer?.disconnect(); window.removeEventListener('resize', place); };
}

// Keep destructive confirmations in the host theme. Native dialog makes the
// underlying workspace inert and owns focus on every supported webview.
export function confirmDialog({title, message, confirmLabel, cancelLabel, destructive = true, opener, checkbox, icon: symbol = 'delete', wholePixels = false}) {
  activeConfirmation?.(false);
  return new Promise(resolve => {
    const previousFocus = opener || document.activeElement;
    const dialog = document.createElement('dialog'); dialog.className = 'mdx-confirm-dialog';
    dialog.classList.toggle('mdx-confirm-dialog--danger', destructive);
    const body = document.createElement('div'); body.className = 'mdx-confirm-body';
    const head = document.createElement('div'); head.className = 'mdx-confirm-head';
    const resolvedIcon = Object.prototype.hasOwnProperty.call(ICONS, symbol) ? symbol : 'delete';
    const icon = document.createElement('span'); icon.className = 'mdx-confirm-icon'; icon.setAttribute('aria-hidden', 'true');
    icon.dataset.icon = resolvedIcon;
    icon.innerHTML = ICONS[resolvedIcon];
    const copy = document.createElement('div'); copy.className = 'mdx-confirm-copy';
    const heading = document.createElement('h2'); heading.className = 'mdx-confirm-title'; setText(heading, title);
    heading.id = `mdx-confirm-title-${++confirmationSerial}`;
    const description = document.createElement('p'); description.className = 'mdx-confirm-message'; setText(description, message);
    description.id = `mdx-confirm-message-${confirmationSerial}`;
    dialog.setAttribute('aria-labelledby', heading.id); dialog.setAttribute('aria-describedby', description.id);
    const actions = document.createElement('div'); actions.className = 'mdx-confirm-actions';
    const cancel = document.createElement('button'); cancel.type = 'button'; cancel.className = 'mdx-confirm-cancel'; setText(cancel, cancelLabel);
    const accept = document.createElement('button'); accept.type = 'button'; accept.className = 'mdx-confirm-accept'; setText(accept, confirmLabel);
    copy.append(heading, description); head.append(icon, copy); body.append(head); actions.append(cancel, accept); dialog.append(body, actions);
    let choice = null, choiceRow = null;
    if (checkbox) {
      const label = document.createElement('label'); label.className = 'mdx-confirm-choice';
      choiceRow = label;
      choice = document.createElement('input'); choice.type = 'checkbox'; choice.checked = false;
      const caption = document.createElement('span');
      if (typeof checkbox.label === 'function') bindText(caption, checkbox.label);
      else caption.textContent = checkbox.label || '';
      label.append(choice, caption); body.append(label);
      choice.addEventListener('change', () => checkbox.onChange?.(choice.checked));
    }
    let settled = false, backdropPressed = false, stopPlacing = null;
    const finish = value => {
      if (settled) return;
      settled = true;
      if (activeConfirmation === finish) activeConfirmation = null;
      window.removeEventListener('pagehide', dismiss);
      stopPlacing?.();
      if (dialog.open) dialog.close();
      unbindText(dialog);
      dialog.remove();
      if (previousFocus?.isConnected) previousFocus.focus({preventScroll: true});
      resolve(value);
    };
    const dismiss = () => finish(false);
    activeConfirmation = finish;
    cancel.addEventListener('click', dismiss);
    accept.addEventListener('click', () => finish(true));
    dialog.addEventListener('cancel', event => { event.preventDefault(); dismiss(); });
    dialog.addEventListener('close', dismiss);
    dialog.addEventListener('keydown', event => {
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); dismiss(); }
      if (event.key === 'Tab') {
        event.preventDefault();
        const targets = choice ? [choice, cancel, accept] : [cancel, accept];
        const index = targets.indexOf(document.activeElement);
        targets[(index + (event.shiftKey ? targets.length - 1 : 1)) % targets.length].focus({preventScroll: true});
      }
    });
    dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
    dialog.addEventListener('click', event => {
      if (backdropPressed && event.target === dialog) dismiss();
      backdropPressed = false;
    });
    window.addEventListener('pagehide', dismiss);
    document.body.appendChild(dialog);
    try { dialog.showModal(); cancel.focus({preventScroll: true}); }
    catch { finish(false); return; }
    // Placement is cosmetic: a failure there must not take the decision away.
    if (wholePixels) {
      try { stopPlacing = keepOnWholePixels(dialog, body, description, [head, heading, description, ...(choiceRow ? [choiceRow] : []), actions]); } catch { /* keep the browser's centring */ }
    }
  });
}
