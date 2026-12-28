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

// Selecting a different module preserves the visible split as a group.
// Only an explicit docking gesture can add a tab to another layout.
export function showInWorkspace(workspace, name) {
  const {tree = null, kept = []} = workspace;
  if (!name || layoutNames(tree).includes(name)) return workspace;
  const split = kept.find(node => layoutNames(node).includes(name));
  return {tree: split || name, kept: setAside(split ? kept.filter(node => node !== split) : kept, tree)};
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

// The two children of a new split must each fit one module. When a window
// shrinks, reserve room for every nested pane before applying saved ratios.
export const paneMinimum = {width: 160, height: 120};

export function layoutRects(tree, size, onSplit) {
  const result = new Map(), minimum = new Map();
  function measure(node) {
    if (!isSplit(node)) return paneMinimum;
    const a = measure(node.first), b = measure(node.second);
    const bounds = node.axis === 'x'
      ? {width: a.width + b.width, height: Math.max(a.height, b.height)}
      : {width: Math.max(a.width, b.width), height: a.height + b.height};
    minimum.set(node, bounds);
    return bounds;
  }
  function place(node, box) {
    if (!node) return;
    if (!isSplit(node)) { result.set(node, box); return; }
    const axis = node.axis, dim = axis === 'x' ? 'width' : 'height';
    const span = size ? size[dim] * box[dim] : Infinity;
    const first = (minimum.get(node.first) || paneMinimum)[dim];
    const second = (minimum.get(node.second) || paneMinimum)[dim];
    // In a very small window share the shortage without losing the user's
    // preferred ratio. Widening it again restores the original proportions.
    const min = first / Math.max(span, first + second);
    const max = span <= first + second ? min : 1 - second / span;
    const saved = Number.isFinite(node.ratio) && node.ratio > 0 && node.ratio < 1 ? node.ratio : .5;
    const ratio = Math.max(min, Math.min(saved, max));
    const length = box[dim] * ratio, edge = box[axis] + length;
    onSplit?.(node, {box, edge, span, ratio, min, max});
    place(node.first, {...box, [dim]: length});
    place(node.second, {...box, [axis]: edge, [dim]: box[dim] - length});
  }
  measure(tree);
  place(tree, {x: 0, y: 0, width: 1, height: 1});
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
