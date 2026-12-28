import {layoutNames} from './app-layout.js';

// A captured separator must survive every paint, including motion over an
// opaque iframe. Keep one handle per split for as long as it is visible.
export function createSplitters(container, render, canStart, onDragStart) {
  const handles = new Map();
  let active = null;

  function finish(rollback = false) {
    if (!active) return;
    const {handle, node, pointerId, original} = active;
    active = null;
    delete container.dataset.resizing;
    handle.classList.remove('resizing');
    if (handle.hasPointerCapture(pointerId)) handle.releasePointerCapture(pointerId);
    if (rollback) {
      if (original === undefined) delete node.ratio;
      else node.ratio = original;
      render();
    }
  }

  function create(node) {
    const handle = container.ownerDocument.createElement('div');
    const columns = node.axis === 'x', coord = columns ? 'clientX' : 'clientY';
    handle.className = 'app-splitter';
    handle.tabIndex = 0;
    handle.setAttribute('role', 'separator');
    handle.setAttribute('aria-orientation', columns ? 'vertical' : 'horizontal');
    handle.setAttribute('aria-label', [node.first, node.second].map(child => layoutNames(child).join(', ')).join(' / '));
    const item = {handle};
    const matches = event => active?.handle === handle && active.pointerId === event.pointerId;
    function adjust(value) {
      const {min, max, ratio} = item.geometry;
      const next = Math.max(min, Math.min(max, value));
      if (next !== ratio) { node.ratio = next; render(); }
    }
    handle.addEventListener('pointerdown', event => {
      const {ratio, span, min, max} = item.geometry;
      if (!canStart() || active || event.button !== 0 || !event.isPrimary || !span || min === max) return;
      try { handle.setPointerCapture(event.pointerId); } catch { return; }
      event.preventDefault();
      handle.focus({preventScroll: true});
      active = {node, handle, pointerId: event.pointerId, start: event[coord], span, ratio, original: node.ratio};
      container.dataset.resizing = node.axis;
      handle.classList.add('resizing');
      onDragStart?.();
    });
    function move(event) {
      if (matches(event)) adjust(active.ratio + (event[coord] - active.start) / active.span);
    }
    handle.addEventListener('pointermove', event => {
      if (matches(event) && !(event.buttons & 1)) finish(true);
      else move(event);
    });
    handle.addEventListener('pointerup', event => {
      if (matches(event)) { move(event); finish(); }
    });
    for (const type of ['pointercancel', 'lostpointercapture']) {
      handle.addEventListener(type, event => { if (matches(event)) finish(true); });
    }
    handle.addEventListener('dblclick', () => { if (canStart() && !active) adjust(.5); });
    handle.addEventListener('keydown', event => {
      if (!canStart() || active || event.altKey || event.ctrlKey || event.metaKey) return;
      const {ratio, min, max} = item.geometry;
      const keys = {Home: min, End: max, Enter: .5,
        [columns ? 'ArrowLeft' : 'ArrowUp']: ratio - .05,
        [columns ? 'ArrowRight' : 'ArrowDown']: ratio + .05};
      if (!Object.hasOwn(keys, event.key)) return;
      event.preventDefault();
      adjust(keys[event.key]);
    });
    container.append(handle);
    return item;
  }

  function paint(splits) {
    for (const [node, {handle}] of handles) {
      if (!splits.has(node)) { handle.remove(); handles.delete(node); }
    }
    for (const [node, geometry] of splits) {
      if (!handles.has(node)) handles.set(node, create(node));
      const item = handles.get(node), {handle} = item;
      item.geometry = geometry;
      const {box, edge, ratio, min, max} = geometry;
      const columns = node.axis === 'x';
      handle.style.left = (columns ? edge : box.x) * 100 + '%';
      handle.style.top = (columns ? box.y : edge) * 100 + '%';
      handle.style[columns ? 'height' : 'width'] = (columns ? box.height : box.width) * 100 + '%';
      for (const [key, value] of Object.entries({min, max, now: ratio})) {
        handle.setAttribute('aria-value' + key, String(Math.round(value * 100)));
      }
    }
  }
  return {paint, cancel: () => finish(true), get active() { return !!active; }};
}
