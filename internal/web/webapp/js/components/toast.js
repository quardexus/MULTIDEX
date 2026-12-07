// The toast slides in from the corner, so it is the one place where a late font
// is actually visible: it would appear in the fallback face and re-lay itself out
// mid-animation. Nothing here waits for that — index.html preloads the face the
// toast uses (Rajdhani 600, which the module cards and badges need anyway), so it
// is in place long before any message is shown. The message appears immediately,
// on the same tick as the event that produced it.
import { t } from '../i18n.js';

export function showToast(message, type = 'info', options = {}) {
  let container = document.getElementById('toastContainer');
  if (!container) {
    container = document.createElement('div');
    container.id = 'toastContainer';
    container.className = 'toast-container';
    document.body.appendChild(container);
  }

  const el = document.createElement('div');
  el.className = `toast toast--${type}`;
  el.setAttribute('role', type === 'error' ? 'alert' : 'status');

  const body = document.createElement('span');
  body.className = 'toast__message';
  body.textContent = message;
  el.appendChild(body);

  let removed = false;
  // A message being replaced by the next one is dropped at once: fading it would
  // keep its slot in the column for the length of the fade, and its successor
  // would slide in below it and then jump up as it goes.
  const dismiss = (immediately = false) => {
    if (removed) return;
    removed = true;
    options.onDismiss?.();
    if (immediately) {
      el.remove();
      return;
    }
    el.style.opacity = '0';
    el.style.transition = 'opacity 200ms ease';
    setTimeout(() => el.remove(), 220);
  };

  // Errors are actionable history, not transient decoration. Keep every one in
  // the stack until the user explicitly closes it; later errors append below it
  // instead of replacing or timing out the earlier explanation.
  if (type === 'error' || options.closable) {
    const close = document.createElement('button');
    close.type = 'button';
    close.className = 'toast__close';
    close.setAttribute('aria-label', t('toast.close', 'Close notification'));
    close.textContent = '\u00d7';
    close.addEventListener('click', () => dismiss());
    el.appendChild(close);
  }

  container.appendChild(el);
  // Once the stack fills the viewport, keep the newest queued message visible.
  container.scrollTop = container.scrollHeight;

  if (type !== 'error' && !options.sticky) {
    setTimeout(dismiss, options.durationMs ?? 2800);
  }
  dismiss.update = message => { if (!removed) body.textContent = message; };
  return dismiss;
}
