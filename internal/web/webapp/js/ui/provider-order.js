// Reorder stable IDs only. A drop never edits a provider or selects a route.
export function movedProviderIDs(ids, source, target, after = false) {
  if (source === target || !ids.includes(source) || !ids.includes(target)) return ids;
  const next = ids.filter(id => id !== source);
  next.splice(next.indexOf(target) + Number(after), 0, source);
  return next.every((id, index) => id === ids[index]) ? ids : next;
}

export function bindProviderOrder(list, {getIDs, move, busy, label}) {
  let dragged = '';
  const rows = () => [...list.querySelectorAll('.agent-provider-row')];
  const clear = () => {
    for (const row of rows()) row.classList.remove('provider-drop-before', 'provider-drop-after', 'provider-dragging');
  };
  for (const row of rows()) {
    const id = row.dataset.providerId;
    const handle = row.querySelector('.agent-prov-drag');
    handle.title = label;
    handle.setAttribute('aria-label', `${label}: ${row.querySelector('.agent-provider-name').textContent}`);
    handle.draggable = true;
    handle.addEventListener('dragstart', event => {
      if (busy()) { event.preventDefault(); return; }
      dragged = id;
      row.classList.add('provider-dragging');
      event.dataTransfer.effectAllowed = 'move';
      event.dataTransfer.setData('text/plain', id);
    });
    handle.addEventListener('dragend', () => { dragged = ''; clear(); });
    handle.addEventListener('keydown', event => {
      if (busy() || !['ArrowUp', 'ArrowDown', 'Home', 'End'].includes(event.key)) return;
      event.preventDefault();
      const ids = getIDs(), index = ids.indexOf(id);
      const destination = event.key === 'Home' ? 0 : event.key === 'End' ? ids.length - 1
        : Math.max(0, Math.min(ids.length - 1, index + (event.key === 'ArrowUp' ? -1 : 1)));
      const next = movedProviderIDs(ids, id, ids[destination], destination > index);
      if (next !== ids) void move(next, id);
    });
    row.addEventListener('dragover', event => {
      if (!dragged || dragged === id || busy()) return;
      event.preventDefault();
      event.dataTransfer.dropEffect = 'move';
      clear();
      const after = event.clientY >= row.getBoundingClientRect().top + row.getBoundingClientRect().height / 2;
      row.classList.add(after ? 'provider-drop-after' : 'provider-drop-before');
    });
    row.addEventListener('dragleave', event => {
      if (!row.contains(event.relatedTarget)) row.classList.remove('provider-drop-before', 'provider-drop-after');
    });
    row.addEventListener('drop', event => {
      if (!dragged || dragged === id || busy()) return;
      event.preventDefault();
      const rect = row.getBoundingClientRect();
      const ids = getIDs(), source = dragged;
      const next = movedProviderIDs(ids, source, id, event.clientY >= rect.top + rect.height / 2);
      dragged = ''; clear();
      if (next !== ids) void move(next, source);
    });
  }
}
