const SVG_NS = 'http://www.w3.org/2000/svg';
const SHAPE_ATTRIBUTES = {
  g: ['transform'], path: ['d'], circle: ['cx', 'cy', 'r'],
  ellipse: ['cx', 'cy', 'rx', 'ry'], rect: ['x', 'y', 'width', 'height', 'rx', 'ry'],
  line: ['x1', 'y1', 'x2', 'y2'], polyline: ['points'], polygon: ['points'],
};
const DRAW_ATTRIBUTES = ['fill', 'stroke', 'stroke-width', 'stroke-linecap', 'stroke-linejoin', 'fill-rule', 'clip-rule'];

export function defaultAppNavIcon() {
  const icon = document.createElementNS(SVG_NS, 'svg');
  icon.setAttribute('viewBox', '0 0 24 24');
  icon.setAttribute('width', '16'); icon.setAttribute('height', '16');
  icon.setAttribute('fill', 'currentColor'); icon.setAttribute('aria-hidden', 'true');
  icon.setAttribute('focusable', 'false');
  const path = document.createElementNS(SVG_NS, 'path');
  path.setAttribute('d', 'M4 6h16v2H4zm0 5h16v2H4zm0 5h16v2H4z');
  icon.appendChild(path);
  return icon;
}

// Rebuild geometry only. App SVG markup never becomes host HTML, and icons
// inherit the same currentColor and 16px geometry as the main navigation.
export function sanitizeAppNavIcon(raw) {
  if (typeof raw !== 'string' || raw.length > 8192 || !globalThis.DOMParser || /<!DOCTYPE|<!ENTITY/i.test(raw)) return null;
  const parsed = new DOMParser().parseFromString(raw, 'image/svg+xml');
  const source = parsed.documentElement;
  if (source?.localName !== 'svg' || parsed.querySelector('parsererror') || source.querySelectorAll('*').length > 64) return null;
  const icon = defaultAppNavIcon();
  icon.replaceChildren();
  const box = (source.getAttribute('viewBox') || '0 0 24 24').trim().split(/[\s,]+/).map(Number);
  if (box.length !== 4 || !box.every(Number.isFinite) || box[2] <= 0 || box[3] <= 0 || box.some(n => Math.abs(n) > 10000)) return null;
  icon.setAttribute('viewBox', box.join(' '));
  copyDrawAttributes(source, icon);
  function copyChildren(from, to, depth) {
    if (depth > 8) return;
    for (const child of from.children) {
      const attributes = Object.prototype.hasOwnProperty.call(SHAPE_ATTRIBUTES, child.localName) && SHAPE_ATTRIBUTES[child.localName];
      if (!attributes || (child.namespaceURI && child.namespaceURI !== SVG_NS)) continue;
      const node = document.createElementNS(SVG_NS, child.localName);
      for (const name of attributes) {
        const value = child.getAttribute(name);
        if (value !== null) node.setAttribute(name, value);
      }
      copyDrawAttributes(child, node);
      if (child.localName === 'g') copyChildren(child, node, depth + 1);
      to.appendChild(node);
    }
  }
  copyChildren(source, icon, 0);
  return icon.querySelector('path,circle,ellipse,rect,line,polyline,polygon') ? icon : null;
}

function copyDrawAttributes(source, target) {
  for (const name of DRAW_ATTRIBUTES) {
    const value = source.getAttribute(name);
    if (value === null) continue;
    if (name === 'fill' || name === 'stroke') target.setAttribute(name, value.trim() === 'none' ? 'none' : 'currentColor');
    else if (name === 'stroke-width') {
      const width = Number(value);
      if (Number.isFinite(width) && width >= 0 && width <= 32) target.setAttribute(name, String(width));
    } else if (/^(butt|round|square|miter|bevel|evenodd|nonzero)$/.test(value)) target.setAttribute(name, value);
  }
}
