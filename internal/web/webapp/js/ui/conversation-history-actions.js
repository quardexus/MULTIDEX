import { confirmDialog } from './confirm-dialog.js';

// History actions are separate buttons, never nested inside the open-chat card.
export function createConversationHistoryDelete({parent, session, remove, t, onError}) {
  const button = document.createElement('button');
  button.type = 'button'; button.className = 'agent-history-delete';
  button.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16M9 7V4h6v3M6 7l1 13h10l1-13M10 10v7m4-7v7"/></svg>';
  parent.appendChild(button);
  button.title = t('agent.history_delete', 'Delete conversation');
  button.setAttribute('aria-label', button.title);
  let deleting = false;
  button.addEventListener('click', async () => {
    const value = session();
    if (button.disabled || deleting || !value?.id) return;
    const title = value.title || t('agent.history_new', 'New conversation');
    deleting = true;
    try {
      if (!await confirmDialog({title: t('agent.history_delete', 'Delete conversation'),
        message: t('agent.history_delete_confirm', 'Delete this conversation from history?') + '\n\n' + title,
        confirmLabel: t('agent.schedule_remove', 'Delete'), cancelLabel: t('modal.cancel', 'Cancel'), opener: button})) return;
      // A background status update can replace this history card while the
      // dialog is open. The confirmed identity belongs to the conversation,
      // not to that old DOM node; the controller owns disposal and admission.
      button.disabled = true; button.setAttribute('aria-busy', 'true');
      await remove(value.id);
    }
    catch (error) { onError(error.message || String(error)); }
    finally { deleting = false; button.disabled = false; button.removeAttribute('aria-busy'); }
  });
  return button;
}

export function createConversationHistoryMenu({counter, state, removeAll, t, onResult, onError}) {
  const menu = document.createElement('div'); menu.className = 'agent-history-menu hidden'; menu.id = 'agentHistoryMenu'; menu.setAttribute('role','menu');
  const action = document.createElement('button'); action.type = 'button'; action.className = 'btn btn--sm btn--danger'; action.setAttribute('role','menuitem');
  menu.appendChild(action); document.body.appendChild(menu); counter.setAttribute('aria-controls',menu.id);
  let disposed = false, confirming = false;
  const close = (focus = false) => { menu.classList.add('hidden'); counter.setAttribute('aria-expanded','false'); if (focus) counter.focus(); };
  const refresh = () => { action.textContent = t('agent.history_delete_all'); action.disabled = state().clearing || !state().listTotal || !!state().deleting.length; counter.title = t('agent.history_actions'); };
  const open = event => {
    if (disposed) return;
    event.preventDefault(); refresh();
    if (action.disabled) return;
    const rect = counter.getBoundingClientRect();
    menu.classList.remove('hidden');
    menu.style.left = `${Math.max(4,Math.min(event.clientX || rect.left,window.innerWidth-menu.offsetWidth-4))}px`;
    menu.style.top = `${Math.max(4,Math.min(event.clientY || rect.bottom,window.innerHeight-menu.offsetHeight-4))}px`;
    counter.setAttribute('aria-expanded','true'); action.focus();
  };
  const keys = event => {
    if (!menu.classList.contains('hidden') && event.key === 'Escape') { event.preventDefault(); event.stopImmediatePropagation(); close(true); }
    else if (event.target === counter && (event.key === 'ContextMenu' || event.key === 'F10' && event.shiftKey || event.key === 'Enter' || event.key === ' ')) open(event);
  };
  const outside = event => { if (!menu.contains(event.target) && event.target !== counter) close(); };
  const scrolled = () => close();
  action.addEventListener('click',async()=>{
    refresh(); if (action.disabled || confirming) return;
    close(true);
    confirming = true;
    try {
      let total;
      do {
        total = state().listTotal;
        if (!total || disposed || state().clearing || state().deleting.length) return;
        if (!await confirmDialog({title: t('agent.history_delete_all'),
          message: t('agent.history_delete_all_confirm').replace('{count}', String(total)),
          confirmLabel: t('agent.history_delete_all'), cancelLabel: t('modal.cancel', 'Cancel'), opener: counter})) return;
      } while (!disposed && state().listTotal !== total);
      if (disposed || state().clearing || state().deleting.length) return;
      const result = await removeAll(); if (!disposed && result) onResult(result);
    }
    catch(error) { if (!disposed) onError(error.message || String(error)); }
    finally { confirming = false; }
  });
  counter.addEventListener('contextmenu',open);
  document.addEventListener('keydown',keys,true);
  document.addEventListener('pointerdown',outside);
  window.addEventListener('resize',scrolled);
  window.addEventListener('scroll',scrolled,true);
  return {refresh,close,dispose(){ disposed=true; counter.removeEventListener('contextmenu',open); document.removeEventListener('keydown',keys,true); document.removeEventListener('pointerdown',outside); window.removeEventListener('resize',scrolled); window.removeEventListener('scroll',scrolled,true); menu.remove(); }};
}
