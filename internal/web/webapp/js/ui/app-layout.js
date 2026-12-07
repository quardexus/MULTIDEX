// A layout contains names, never DOM nodes: rearranging a live iframe in the
// DOM reloads its document on several WebViews. Paint rectangles in place.
export const dockSides = ['left', 'top', 'right', 'bottom'];

export function layoutNames(node) {
  return !node ? [] : typeof node === 'string' ? [node] : [...layoutNames(node.first), ...layoutNames(node.second)];
}

export function removeLayoutName(node, name) {
  if (!node || typeof node === 'string') return node === name ? null : node;
  const first = removeLayoutName(node.first, name), second = removeLayoutName(node.second, name);
  return first && second ? {...node, first, second} : first || second;
}

export function replaceLayoutName(node, name, replacement) {
  if (!node || typeof node === 'string') return node === name ? replacement : node;
  return {...node, first: replaceLayoutName(node.first, name, replacement), second: replaceLayoutName(node.second, name, replacement)};
}

export function dockLayout(node, source, target, side) {
  if (!source || source === target || !dockSides.includes(side) || !layoutNames(node).includes(target)) return node;
  const remaining = removeLayoutName(node, source);
  const leading = side === 'left' || side === 'top';
  return replaceLayoutName(remaining, target, {
    axis: side === 'left' || side === 'right' ? 'x' : 'y',
    first: leading ? source : target, second: leading ? target : source,
  });
}

// A workspace is the visible layout plus the splits set aside while another
// tab is shown. A name belongs to at most one layout. Removing a pane from a
// split (docked elsewhere, dragged out or closed) collapses its parent, so its
// neighbour takes the whole freed area, in the visible split and in a split
// set aside alike. A single pane is an ordinary tab and is never set aside.
const isSplit = node => !!node && typeof node !== 'string';

function setAside(kept, node) {
  return isSplit(node) ? [...kept, node] : kept;
}

function keptWithout(kept, name) {
  return kept.map(node => layoutNames(node).includes(name) ? removeLayoutName(node, name) : node).filter(isSplit);
}

// Showing a tab of a set-aside split brings back that whole split and sets
// the visible split aside. Any other tab goes into the focused pane of the
// visible layout; the tab it replaces becomes an ordinary tab. A stale focus
// falls back to the first pane.
export function showInWorkspace(workspace, name, focused = null) {
  const {tree = null, kept = []} = workspace;
  if (!name || layoutNames(tree).includes(name)) return workspace;
  const split = kept.find(node => layoutNames(node).includes(name));
  if (split) return {tree: split, kept: setAside(kept.filter(node => node !== split), tree)};
  const names = layoutNames(tree);
  return {tree: tree ? replaceLayoutName(tree, names.includes(focused) ? focused : names[0], name) : name, kept};
}

// Dragging a tab out gives it its own full view; the rest of its split stays.
export function undockInWorkspace(workspace, name) {
  const {tree = null, kept = []} = workspace;
  if (!name) return workspace;
  return {tree: name, kept: setAside(keptWithout(kept, name), removeLayoutName(tree, name))};
}

export function dockInWorkspace(workspace, source, target, side) {
  const {tree = null, kept = []} = workspace;
  const next = dockLayout(tree, source, target, side);
  return next === tree ? workspace : {tree: next, kept: keptWithout(kept, source)};
}

export function removeFromWorkspace(workspace, name) {
  const {tree = null, kept = []} = workspace;
  return {tree: removeLayoutName(tree, name), kept: keptWithout(kept, name)};
}

export function layoutRects(node, box = {x: 0, y: 0, width: 1, height: 1}, result = new Map()) {
  if (!node) return result;
  if (typeof node === 'string') { result.set(node, box); return result; }
  const horizontal = node.axis === 'x';
  const half = {...box, [horizontal ? 'width' : 'height']: box[horizontal ? 'width' : 'height'] / 2};
  layoutRects(node.first, half, result);
  layoutRects(node.second, {...half, [horizontal ? 'x' : 'y']: box[horizontal ? 'x' : 'y'] + half[horizontal ? 'width' : 'height']}, result);
  return result;
}

// The four triangles meet on the diagonals, irrespective of aspect ratio.
export function dockSideAt(x, y, rect) {
  if (!rect || rect.width <= 0 || rect.height <= 0 || !Number.isFinite(x) || !Number.isFinite(y)) return null;
  const u = (x - rect.left) / rect.width, v = (y - rect.top) / rect.height;
  if (u < 0 || v < 0 || u > 1 || v > 1) return null;
  return v < u ? (v < 1 - u ? 'top' : 'right') : (v < 1 - u ? 'left' : 'bottom');
}

export function paintLayoutRect(element, box) {
  if (!element) return;
  for (const [property, value] of Object.entries({left: box.x, top: box.y, width: box.width, height: box.height})) {
    element.style[property] = `${value * 100}%`;
  }
}
