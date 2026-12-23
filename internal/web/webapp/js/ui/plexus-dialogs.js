// Dialogs of the Plexus page in the frame of the shell's confirmations.
import { t } from '../i18n.js';
import { showToast } from '../components/toast.js';
import { keepOnWholePixels } from './confirm-dialog.js';

let serial = 0;

function part(tag, className, content = '') {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (content) node.textContent = content;
  return node;
}

// open shows a dialog and settles once with whatever closed it.
function open({ title, message, build }) {
  return new Promise(resolve => {
    const previous = document.activeElement;
    const dialog = part('dialog', 'mdx-confirm-dialog plexus-dialog');
    const frame = part('form', 'plexus-dialog-form');
    frame.noValidate = true;
    const body = part('div', 'mdx-confirm-body');
    const heading = part('h2', 'mdx-confirm-title', title);
    heading.id = `plexus-dialog-${++serial}`;
    dialog.setAttribute('aria-labelledby', heading.id);
    body.append(heading);
    const description = part('p', 'mdx-confirm-message', message);
    if (message) body.append(description);
    const actions = part('div', 'mdx-confirm-actions');
    frame.append(body, actions);
    dialog.append(frame);
    let settled = false, stopPlacing = null;
    const close = value => {
      if (settled) return;
      settled = true;
      stopPlacing?.();
      if (dialog.open) dialog.close();
      dialog.remove();
      if (previous?.isConnected) previous.focus({ preventScroll: true });
      resolve(value);
    };
    dialog.addEventListener('cancel', event => { event.preventDefault(); close(null); });
    dialog.addEventListener('close', () => close(null));
    const first = build({ body, actions, frame, close });
    document.body.append(dialog);
    dialog.showModal();
    // Placement is cosmetic: a failure there must not take the dialog away.
    try { stopPlacing = keepOnWholePixels(dialog, body, message ? description : heading, [...body.children, actions]); } catch { /* keep the browser's centring */ }
    (first || actions.querySelector('button'))?.focus({ preventScroll: true });
  });
}

function action(label, kind, run) {
  const node = part('button', kind === 'accept' ? 'mdx-confirm-accept' : 'mdx-confirm-cancel', label);
  node.type = kind === 'accept' ? 'submit' : 'button';
  if (run) node.addEventListener('click', run);
  return node;
}

function control(field) {
  const id = `plexus-field-${++serial}`;
  let input;
  if (field.type === 'select') {
    input = part('select');
    for (const [value, label] of field.options) input.append(new Option(label, value));
  } else {
    input = part(field.type === 'textarea' ? 'textarea' : 'input');
    if (field.type === 'textarea') input.rows = 5; else input.type = field.type || 'text';
    if (field.hint) input.placeholder = field.hint;
    if (field.type !== 'checkbox') input.spellcheck = false;
  }
  input.id = id;
  input.disabled = Boolean(field.disabled);
  if (field.type === 'checkbox') input.checked = Boolean(field.value); else input.value = field.value ?? '';
  const label = part('label', field.type === 'checkbox' ? 'mdx-confirm-choice plexus-choice' : 'plexus-field');
  label.htmlFor = id;
  const caption = part('span', '', field.label);
  if (field.type === 'checkbox') label.append(input, caption); else label.append(caption, input);
  return { input, label };
}

// form resolves to the values after submit() accepted them, to the value of an
// extra button, or to null. An error stays in the dialog with what was typed.
export function form({ title, message = '', fields, confirmLabel, submit, extra = [] }) {
  return open({
    title, message,
    build({ body, actions, frame, close }) {
      const inputs = new Map();
      for (const field of fields) {
        const { input, label } = control(field);
        inputs.set(field.name, { field, input });
        body.append(label);
      }
      const problem = part('p', 'plexus-note plexus-note--bad');
      problem.setAttribute('role', 'alert');
      problem.hidden = true;
      body.append(problem);
      for (const choice of extra) {
        const node = action(choice.label, 'cancel', () => close(choice.value));
        node.classList.add('plexus-extra');
        if (choice.danger) node.classList.add('plexus-extra--danger');
        actions.append(node);
      }
      const accept = action(confirmLabel, 'accept');
      actions.append(action(t('modal.cancel', 'Cancel'), 'cancel', () => close(null)), accept);
      frame.addEventListener('submit', async event => {
        event.preventDefault();
        const empty = [...inputs.values()].find(({ field, input }) => field.required && !input.disabled && !input.value.trim());
        if (empty) { empty.input.focus(); return; }
        const values = Object.fromEntries([...inputs].map(([name, { field, input }]) => [name, field.type === 'checkbox' ? input.checked : input.value]));
        accept.disabled = true;
        problem.hidden = true;
        try {
          await submit(values);
          close(values);
        } catch (error) {
          problem.textContent = error.message;
          problem.hidden = false;
          accept.disabled = false;
        }
      });
      return [...inputs.values()].find(({ input }) => !input.disabled)?.input;
    },
  });
}

// choose resolves to the value of the picked item or null.
export function choose({ title, message = '', items }) {
  return open({
    title, message,
    build({ body, actions, close }) {
      const list = part('div', 'plexus-list');
      for (const item of items) {
        const node = part('button', 'plexus-pick');
        node.type = 'button';
        node.append(part('span', 'plexus-pick-name', item.label));
        if (item.note) node.append(part('span', 'plexus-pick-note', item.note));
        node.addEventListener('click', () => close(item.value));
        list.append(node);
      }
      body.append(list);
      actions.append(action(t('modal.cancel', 'Cancel'), 'cancel', () => close(null)));
      return list.firstElementChild;
    },
  });
}

// showText shows a long text to read or to copy.
export function showText({ title, message = '', text, note = '' }) {
  return open({
    title, message,
    build({ body, actions, close }) {
      const area = part('textarea', 'plexus-text');
      area.readOnly = true;
      area.rows = 7;
      area.value = text;
      area.setAttribute('aria-label', title);
      body.append(area);
      if (note) body.append(part('p', 'plexus-note', note));
      const copy = action(t('nativeMenu.copy', 'Copy'), 'accept', async event => {
        event.preventDefault();
        area.select();
        try { await navigator.clipboard.writeText(text); } catch { document.execCommand('copy'); }
        showToast(t('profile.invite_copied', 'Copied'), 'success');
      });
      actions.append(action(t('modal.close', 'Close'), 'cancel', () => close(null)), copy);
      return copy;
    },
  });
}
