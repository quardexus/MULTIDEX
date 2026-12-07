// Shared DOM/string helpers. The null-safe variants are a strict superset of
// the per-module copies they replaced (same escape set, same formatting).

export function esc(value) {
  return String(value ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
}

export function formatName(name) {
  return String(name || '').split('-').map(w => w ? w[0].toUpperCase() + w.slice(1) : w).join(' ');
}

export function setEl(id, val) {
  const el = document.getElementById(id);
  if (el) el.textContent = val;
}
