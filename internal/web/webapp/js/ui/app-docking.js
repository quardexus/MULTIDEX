import {createSplitters} from './app-splitters.js';
import {paneMinimum, dockLayout, dockSides, dockSideAt, layoutNames, layoutRects, removeLayoutName, paintLayoutRect,
  showInWorkspace, undockInWorkspace, dockInWorkspace, removeFromWorkspace} from './app-layout.js';

export function createAppDocking({container, bar, getEntries, onSelect, onChange, onDragStart, onDetach, label = side => side}) {
  // tree is the visible layout; kept holds the splits set aside meanwhile.
  let tree = null, kept = [], focused = null, desktopFocus = null, drag = null, overlay = null, disposed = false, suppressClick = false, repaintTimer = 0, focusTimer = 0;
  const listeners = new AbortController();
  const document = container.ownerDocument, win = document.defaultView;
  const entries = () => getEntries();
  const compact = () => document.documentElement.dataset.mdxLayout === 'mobile';
  const eligible = name => { const entry = entries().get(name); return entry && !entry.background && !entry.closed; };
  const inside = (x, y, rect) => rect.width > 0 && rect.height > 0 && x >= rect.left && x <= rect.right && y >= rect.top && y <= rect.bottom;

  const splitters = createSplitters(container, render, () => !disposed && !compact() && !drag, onDragStart);
  const observer = new win.ResizeObserver(() => {
    if (!disposed && !compact() && tree && typeof tree !== 'string') render();
  });
  observer.observe(container);

  function syncFrameFocus() {
    if (disposed || compact() || drag || splitters.active || document.hidden) return;
    for (const [name, entry] of entries()) {
      if (document.activeElement === entry.iframe && layoutNames(tree).includes(name) && focused !== name) {
        onSelect(name);
        break;
      }
    }
  }

  function refreshFocusWatcher() {
    const section = container.closest('.content-section');
    const active = !disposed && !compact() && !document.hidden && document.hasFocus() && layoutNames(tree).length > 1 && (!section || section.classList.contains('active'));
    if (active && !focusTimer) {
      // An opaque iframe does not expose its pointer events, and moving focus
      // from one iframe to another need not blur the parent window again.
      // Observe only parent-document focus while a visible split is present;
      // this reads no child content and does not measure or reload a frame.
      focusTimer = win.setInterval(syncFrameFocus, 125);
    } else if (!active && focusTimer) {
      win.clearInterval(focusTimer); focusTimer = 0;
    }
  }

  function render() {
    // Preserve the desktop split tree and the actual iframe nodes. A narrow
    // viewport presents its focused pane, then restores the same split later.
    if (disposed) return;
    const splits = new Map();
    const visible = compact() ? focused : tree;
    const size = visible && typeof visible !== 'string' ? container.getBoundingClientRect() : null;
    const boxes = layoutRects(visible, size, (node, geometry) => splits.set(node, geometry));
    splitters.paint(splits);
    for (const [name, entry] of entries()) {
      const box = boxes.get(name), active = !!box && !entry.background;
      entry.iframe?.classList.toggle('active', active);
      entry.iframe?.classList.toggle('app-pane-focused', active && name === focused);
      entry.loading?.classList.toggle('active', active && !entry.loaded);
      entry.frozenCover?.classList.toggle('active', active);
      if (box) {
        // Only panes touching the bottom edge have rounded lower corners.
        for (const layer of [entry.iframe, entry.loading, entry.frozenCover]) {
          if (!layer) continue;
          layer.classList.toggle('app-pane-above', box.y + box.height < 1 - 1e-9);
          paintLayoutRect(layer, box);
        }
      }
    }
    container.classList.toggle('app-frames--split', boxes.size > 1);
    refreshFocusWatcher();
    return boxes;
  }

  function select(name) {
    if (disposed || !eligible(name)) return;
    if (drag || splitters.active) cancel();
    // On mobile, leave the desktop groups in place until the viewport widens.
    if (!tree || !compact()) ({tree, kept} = showInWorkspace({tree, kept}, name));
    focused = name;
    render();
  }

  function finish(deferRepaint = false) {
    const previous = drag;
    drag = null;
    overlay?.remove(); overlay = null;
    container.classList.remove('app-frames--docking');
    if (!previous) return;
    suppressClick ||= previous.started;
    try { if (previous.opener.hasPointerCapture(previous.pointerId)) previous.opener.releasePointerCapture(previous.pointerId); } catch { /* detached source */ }
    if (deferRepaint) {
      // The ordinary click follows pointerup. Replacing its button before the
      // browser dispatches it would make a non-drag click disappear.
      win.clearTimeout(repaintTimer);
      repaintTimer = win.setTimeout(() => { repaintTimer = 0; if (!disposed && !drag) onChange?.(); }, 0);
    } else if (!disposed) onChange?.();
  }
  function cancel() { splitters.cancel(); finish(); }

  function remove(name) {
    if (drag || splitters.active) cancel();
    ({tree, kept} = removeFromWorkspace({tree, kept}, name));
    if (focused === name) focused = layoutNames(tree)[0] || null;
    render();
    return focused;
  }

  function allowed(source, target, side) {
    if (disposed || compact() || !eligible(source) || !eligible(target) || source === target || !dockSides.includes(side)) return false;
    const rect = container.getBoundingClientRect();
    const box = layoutRects(removeLayoutName(tree, source), rect).get(target);
    if (!box) return false;
    const dim = side === 'left' || side === 'right' ? 'width' : 'height';
    return rect[dim] * box[dim] >= 2 * paneMinimum[dim];
  }

  function dock(source, target, side) {
    splitters.cancel();
    if (!allowed(source, target, side)) return false;
    ({tree, kept} = dockInWorkspace({tree, kept}, source, target, side));
    focused = source;
    cancel(); render(); onSelect(source); onChange?.();
    return true;
  }

  function undock(name) {
    if (disposed || !eligible(name)) return;
    splitters.cancel();
    ({tree, kept} = undockInWorkspace({tree, kept}, name)); focused = name;
    cancel(); render(); onSelect(name); onChange?.();
  }

  function showTargets() {
    overlay = document.createElement('div'); overlay.className = 'app-dock-overlay';
    const hint = document.createElement('div'); hint.className = 'app-dock-preview'; hint.hidden = true; overlay.append(hint);
    for (const [target, box] of layoutRects(tree, container.getBoundingClientRect())) {
      const pane = document.createElement('div'); pane.className = 'app-dock-target';
      pane.dataset.app = target; paintLayoutRect(pane, box);
      for (const side of dockSides) {
        const zone = document.createElement('div'); zone.className = `app-dock-sector app-dock-sector--${side}`;
        zone.dataset.side = side;
        const caption = document.createElement('span'); caption.textContent = label(side); zone.append(caption);
        zone.classList.toggle('disabled', !allowed(drag.name, target, side)); pane.append(zone);
      }
      overlay.append(pane);
    }
    container.append(overlay); container.classList.add('app-frames--docking');
  }

  function previewAt(x, y) {
    if (!drag?.started || !overlay) return null;
    const hint = overlay.querySelector('.app-dock-preview'); hint.hidden = true;
    overlay.querySelectorAll('.selected').forEach(item => item.classList.remove('selected'));
    const rect = container.getBoundingClientRect();
    if (!inside(x, y, rect)) return null;
    for (const [target, box] of layoutRects(tree, rect)) {
      const paneRect = {left: rect.left + box.x * rect.width, top: rect.top + box.y * rect.height,
        width: box.width * rect.width, height: box.height * rect.height};
      const side = dockSideAt(x, y, paneRect);
      if (!side || !allowed(drag.name, target, side)) continue;
      const pane = [...overlay.querySelectorAll('.app-dock-target')].find(item => item.dataset.app === target);
      pane?.querySelector(`.app-dock-sector--${side}`)?.classList.add('selected');
      // Use the final layout: moving an existing sibling first expands its
      // former partner, so half of the old pane would be a false preview.
      paintLayoutRect(hint, layoutRects(dockLayout(tree, drag.name, target, side), rect).get(drag.name));
      hint.hidden = false;
      return {target, side};
    }
    return null;
  }

  function bindTab(tab, name) {
    const opener = tab.querySelector('.tab-open');
    opener.draggable = false;
    opener.classList.add('app-dock-handle');
    opener.setAttribute('aria-keyshortcuts', 'Alt+Shift+ArrowLeft Alt+Shift+ArrowRight Alt+Shift+ArrowUp Alt+Shift+ArrowDown Alt+Shift+Enter');
    opener.addEventListener('dragstart', event => event.preventDefault());
    opener.addEventListener('pointerdown', event => {
      if (disposed || compact() || drag || splitters.active || !eligible(name) || event.button !== 0 || event.isPrimary === false || !Number.isInteger(event.pointerId)) return;
      suppressClick = false;
      drag = {name, opener, pointerId: event.pointerId, x: event.clientX, y: event.clientY, started: false};
      try { opener.setPointerCapture(event.pointerId); } catch { drag = null; }
    });
    opener.addEventListener('pointermove', event => {
      if (!drag || drag.opener !== opener || drag.pointerId !== event.pointerId) return;
      if (!(event.buttons & 1) || !eligible(name)) { cancel(); return; }
      if (!drag.started) {
        if (Math.hypot(event.clientX - drag.x, event.clientY - drag.y) < 5) return;
        const pending = drag;
        onDragStart?.();
        if (drag !== pending || disposed || !eligible(name)) return;
        drag.started = true; suppressClick = true; showTargets();
      }
      event.preventDefault(); previewAt(event.clientX, event.clientY);
    });
    opener.addEventListener('pointerup', event => {
      if (!drag || drag.opener !== opener || drag.pointerId !== event.pointerId) return;
      if (!drag.started) { finish(true); return; }
      event.preventDefault();
      if (event.button !== 0 || !eligible(name)) { cancel(); return; }
      // Tear-off is a desktop-native operation and requires a trusted completed
      // mouse gesture outside the whole shell viewport, not just its app pane.
      if (onDetach && event.isTrusted && event.pointerType === 'mouse' &&
          (event.clientX < 0 || event.clientY < 0 || event.clientX >= win.innerWidth || event.clientY >= win.innerHeight)) {
        finish(); onDetach(name); return;
      }
      if (inside(event.clientX, event.clientY, bar.getBoundingClientRect())) { undock(name); return; }
      const destination = previewAt(event.clientX, event.clientY);
      if (!destination || !dock(name, destination.target, destination.side)) cancel();
    });
    for (const type of ['pointercancel', 'lostpointercapture']) opener.addEventListener(type, event => {
      if (drag?.opener === opener && drag.pointerId === event.pointerId) cancel();
    });
    opener.addEventListener('keydown', event => {
      if (disposed || compact() || drag || splitters.active || !event.altKey || !event.shiftKey) return;
      const side = {ArrowLeft: 'left', ArrowRight: 'right', ArrowUp: 'top', ArrowDown: 'bottom'}[event.key];
      if (event.key === 'Enter') { event.preventDefault(); undock(name); }
      else if (side && dock(name, focused, side)) event.preventDefault();
    });
  }

  // Pointer capture stays on the shell button even across sandboxed iframes;
  // HTML drag-and-drop cannot reliably cross that boundary in native WebViews.
  // Consume the click synthesized after a completed drag, including when the
  // tab bar was repainted at drop. A new press or keyboard click is unaffected.
  document.addEventListener('pointerdown', () => { if (!drag) suppressClick = false; }, {capture: true, signal: listeners.signal});
  document.addEventListener('click', event => {
    if (suppressClick && event.detail > 0) { suppressClick = false; event.preventDefault(); event.stopImmediatePropagation(); }
  }, {capture: true, signal: listeners.signal});
  document.addEventListener('keydown', event => { if (event.key === 'Escape' && (drag || splitters.active)) { event.preventDefault(); cancel(); } }, {signal: listeners.signal});
  document.addEventListener('mdx:section-changed', () => { cancel(); refreshFocusWatcher(); }, {signal: listeners.signal});
  document.addEventListener('mdx:layout-mode-changed', () => {
    cancel();
    if (compact()) desktopFocus = focused;
    else {
      // Opening another mobile tab does not replace a desktop split pane.
      // A deliberate close still removes that pane and chooses a live sibling.
      if (!tree && eligible(focused)) ({tree, kept} = showInWorkspace({tree, kept}, focused));
      const names = layoutNames(tree);
      const next = names.includes(desktopFocus) ? desktopFocus : names.includes(focused) ? focused : names[0];
      if (next && next !== focused && eligible(next)) { focused = next; onSelect(next); }
      desktopFocus = null;
    }
    render();
  }, {signal: listeners.signal});
  document.addEventListener('visibilitychange', () => { if (document.hidden) cancel(); refreshFocusWatcher(); }, {signal: listeners.signal});
  document.addEventListener('focusin', syncFrameFocus, {signal: listeners.signal});
  win.addEventListener('resize', cancel, {signal: listeners.signal});
  win.addEventListener('blur', () => win.setTimeout(() => {
    if (!document.hasFocus()) cancel();
    refreshFocusWatcher(); syncFrameFocus();
  }, 0), {signal: listeners.signal});
  win.addEventListener('focus', () => { refreshFocusWatcher(); syncFrameFocus(); }, {signal: listeners.signal});
  return {select, remove, render, dock, undock, bindTab, cancel,
    snapshot: () => JSON.parse(JSON.stringify({tree, kept, focused})),
    restore(snapshot) {
      if (!snapshot || disposed) return;
      const names = [snapshot.tree, ...snapshot.kept].flatMap(layoutNames);
      if (!names.every(eligible)) return;
      cancel();
      ({tree, kept, focused} = structuredClone(snapshot)); render(); onChange?.();
    },
    // Whether a pane of this name is in the visible layout or a set-aside split.
    holds: name => [tree, ...kept].some(node => layoutNames(node).includes(name)),
    get dragging() { return !!drag; }, get focused() { return focused; },
    get names() { return layoutNames(tree); }, get layout() { return tree; },
    destroy() { disposed = true; cancel(); observer.disconnect(); splitters.paint(new Map()); win.clearTimeout(repaintTimer); win.clearInterval(focusTimer); focusTimer = 0; listeners.abort(); },
  };
}
