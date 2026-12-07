// A themed, select-only combobox. The original select remains the form/value
// authority; discovery and saved routes still use its options and change event.
export function createSelectPicker(select, {label = ''} = {}) {
  if (!select) return {sync() {}, close() {}, dispose() {}};
  const doc = select.ownerDocument || document, view = doc.defaultView || globalThis;
  const element = doc.createElement('span'); element.className = 'mdx-select-picker';
  const button = doc.createElement('button'); button.type = 'button'; button.className = 'agent-provider-display mdx-select-display';
  button.id = `${select.id}Display`; button.setAttribute('role', 'combobox'); button.setAttribute('aria-haspopup', 'listbox');
  const caption = doc.createElement('span'); button.appendChild(caption);
  const caret = doc.createElement('span'); caret.className = 'agent-provider-caret mdx-select-caret'; caret.setAttribute('aria-hidden', 'true'); button.appendChild(caret);
  const list = doc.createElement('div'); list.id = `${select.id}List`; list.className = 'agent-provider-list mdx-select-list hidden'; list.setAttribute('role', 'listbox');
  button.setAttribute('aria-controls', list.id); button.setAttribute('aria-expanded', 'false');
  select.parentNode?.insertBefore(element, select); element.appendChild(select); element.appendChild(button); element.appendChild(list);
  const original = {tabindex: select.getAttribute('tabindex'), ariaHidden: select.getAttribute('aria-hidden')};
  select.classList.add('mdx-select-native'); select.setAttribute('tabindex', '-1'); select.setAttribute('aria-hidden', 'true');
  let disposed = false, opened = false, markup = '', options = [], rows = [], active = -1, prefix = '', typedAt = 0;
  let ancestors = null;
  const removers = [];
  const listen = (node, event, handler) => { node.addEventListener(event, handler); removers.push(() => node.removeEventListener(event, handler)); };
  const available = () => {
    if (disposed || button.disabled || select.isConnected === false) return false;
    for (let node = element; node; node = node.parentNode) if (node.hidden || node.classList?.contains('hidden')) return false;
    return !button.getClientRects || button.getClientRects().length > 0;
  };
  function position() {
    if (!opened) return;
    if (!available()) { close(); return; }
    const rect = button.getBoundingClientRect(), width = view.innerWidth || doc.documentElement.clientWidth, height = view.innerHeight || doc.documentElement.clientHeight;
    const below = height - rect.bottom - 8, above = rect.top - 8, up = below < Math.min(320, list.scrollHeight) && above > below;
    const space = Math.max(40, up ? above : below);
    list.style.left = `${Math.max(4, Math.min(rect.left, width - Math.min(rect.width, width - 8) - 4))}px`;
    list.style.width = `${Math.min(rect.width, width - 8)}px`;
    list.style.maxHeight = `${Math.min(320, space)}px`;
    list.style.top = up ? 'auto' : `${rect.bottom + 4}px`;
    list.style.bottom = up ? `${height - rect.top + 4}px` : 'auto';
  }
  function highlight(index, scroll = false) {
    active = index;
    rows.forEach((row, i) => row.classList.toggle('mdx-select-active', i === active));
    if (opened && rows[active]) {
      button.setAttribute('aria-activedescendant', rows[active].id);
      if (scroll) rows[active].scrollIntoView?.({block: 'nearest'});
    } else button.removeAttribute('aria-activedescendant');
  }
  const enabled = () => options.map((option, index) => option.disabled ? -1 : index).filter(index => index >= 0);
  function sync() {
    if (disposed) return;
    const items = [];
    for (const child of select.children) {
      const grouped = child.tagName.toLowerCase() === 'optgroup';
      for (const option of grouped ? child.children : [child]) {
        if (option.tagName.toLowerCase() !== 'option' || option.hidden || option.classList.contains('hidden') || grouped && child.hidden) continue;
        items.push({value: option.value, label: option.label || option.textContent, title: option.title || '', group: grouped ? child.label : '', disabled: !!(option.disabled || grouped && child.disabled)});
      }
    }
    const nextMarkup = JSON.stringify(items), previous = options[active]?.value;
    options = items;
    if (nextMarkup !== markup) {
      markup = nextMarkup; list.innerHTML = ''; rows = []; let group = '';
      options.forEach((option, index) => {
        if (option.group && option.group !== group) {
          const heading = doc.createElement('div'); heading.className = 'agent-provider-list-group'; heading.textContent = option.group; heading.setAttribute('role', 'presentation'); list.appendChild(heading);
        }
        group = option.group;
        const row = doc.createElement('div'); row.id = `${list.id}Option${index}`; row.className = 'agent-provider-list-row'; row.setAttribute('role', 'option');
        row.textContent = option.label; row.title = option.title || option.label; row.setAttribute('aria-disabled', String(option.disabled));
        row.addEventListener('pointermove', () => { if (!option.disabled) highlight(index); });
        row.addEventListener('click', () => commit(index)); list.appendChild(row); rows.push(row);
      });
    }
    const selected = options.findIndex(option => option.value === select.value);
    // Focus can refresh discovery between pointer-down and pointer-up. Keep
    // unchanged text nodes intact so WebKit can deliver the pending click.
    const selectedLabel = options[selected]?.label || '';
    if (caption.textContent !== selectedLabel) caption.textContent = selectedLabel;
    button.title = select.title || label;
    const accessibleLabel = select.getAttribute('aria-label') || select.title || label || select.name || '';
    button.setAttribute('aria-label', accessibleLabel); list.setAttribute('aria-label', accessibleLabel);
    for (const attribute of ['aria-busy', 'aria-invalid', 'aria-describedby']) {
      const value = select.getAttribute(attribute);
      if (value === null) button.removeAttribute(attribute); else button.setAttribute(attribute, value);
    }
    button.disabled = select.disabled || !enabled().length;
    element.classList.toggle('hidden', !!select.hidden || select.classList.contains('hidden'));
    rows.forEach((row, index) => row.setAttribute('aria-selected', String(index === selected)));
    const previousIndex = opened ? options.findIndex(option => !option.disabled && option.value === previous) : -1;
    highlight(previousIndex >= 0 ? previousIndex : selected >= 0 && !options[selected].disabled ? selected : enabled()[0] ?? -1);
    if (!available()) close(); else position();
  }
  function close(focus = false) {
    if (!opened) return;
    opened = false; prefix = ''; element.classList.remove('open'); list.classList.add('hidden'); button.setAttribute('aria-expanded', 'false'); button.removeAttribute('aria-activedescendant');
    doc.removeEventListener('pointerdown', outside, true); doc.removeEventListener('click', outside, true); doc.removeEventListener('focusin', outside, true);
    view.removeEventListener?.('resize', position); doc.removeEventListener('scroll', scrolled, true);
    ancestors?.disconnect(); ancestors = null;
    element.appendChild(list);
    if (focus && available()) button.focus();
  }
  function outside(event) { if (!element.contains(event.target) && !list.contains(event.target)) close(); }
  function scrolled(event) { if (!list.contains(event.target)) position(); }
  function open() {
    sync(); if (!available() || opened) return;
    opened = true; prefix = ''; element.classList.add('open'); list.classList.remove('hidden'); button.setAttribute('aria-expanded', 'true');
    doc.body.appendChild(list); position(); highlight(active, true);
    doc.addEventListener('pointerdown', outside, true); doc.addEventListener('click', outside, true); doc.addEventListener('focusin', outside, true);
    view.addEventListener?.('resize', position); doc.addEventListener('scroll', scrolled, true);
    if (typeof MutationObserver === 'function') {
      ancestors = new MutationObserver(() => { if (!available()) close(); else position(); });
      for (let node = element.parentNode; node && node !== doc; node = node.parentNode) ancestors.observe(node, {attributes: true, attributeFilter: ['class', 'style', 'hidden']});
    }
  }
  function commit(index) {
    if (!opened || !available() || !options[index] || options[index].disabled) return;
    const value = options[index].value, changed = select.value !== value;
    select.value = value; close(); sync();
    if (changed) { select.dispatchEvent(new Event('input', {bubbles: true})); select.dispatchEvent(new Event('change', {bubbles: true})); }
    if (available()) button.focus();
  }
  function keydown(event) {
    if (!available() || event.ctrlKey || event.metaKey) return;
    const key = event.key;
    if (key === 'Tab') { close(); return; }
    if (key === 'Escape' || event.altKey && key === 'ArrowUp') { if (opened) { event.preventDefault(); event.stopPropagation(); close(true); } return; }
    if (key === 'Enter' || key === ' ' && !prefix) { event.preventDefault(); if (opened) commit(active); else open(); return; }
    if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(key)) {
      event.preventDefault(); prefix = ''; const wasOpen = opened; open(); const choices = enabled(), index = choices.indexOf(active);
      const next = key === 'Home' ? choices[0] : key === 'End' ? choices.at(-1) : !wasOpen ? active : choices[Math.max(0, Math.min(choices.length - 1, index + (key === 'ArrowDown' ? 1 : -1)))];
      highlight(next ?? -1, true); return;
    }
    if (key.length === 1 && !event.altKey) {
      event.preventDefault(); open(); const now = Date.now(); prefix = now - typedAt > 700 ? key : prefix + key; typedAt = now;
      const query = [...prefix].every(char => char.toLowerCase() === key.toLowerCase()) ? key : prefix;
      const choices = enabled(), start = choices.indexOf(active), ordered = choices.slice(start + (query.length === 1 ? 1 : 0)).concat(choices.slice(0, start + 1));
      const match = ordered.find(index => options[index].label.trim().toLowerCase().startsWith(query.toLowerCase()));
      if (match !== undefined) highlight(match, true);
    }
  }
  listen(button, 'click', () => { if (opened) close(); else open(); });
  listen(button, 'keydown', keydown);
  listen(button, 'focus', () => { if (available()) select.dispatchEvent(new Event('focus')); });
  listen(list, 'mousedown', event => event.preventDefault());
  listen(select, 'change', sync);
  const observer = typeof MutationObserver === 'function' ? new MutationObserver(sync) : null;
  observer?.observe(select, {subtree: true, childList: true, characterData: true, attributes: true});
  sync();
  return {element, button, list, sync, close,
    dispose() {
      if (disposed) return; close(); disposed = true; observer?.disconnect(); removers.forEach(remove => remove());
      select.classList.remove('mdx-select-native');
      for (const [key, value] of [['tabindex', original.tabindex], ['aria-hidden', original.ariaHidden]]) {
        if (value === null) select.removeAttribute(key); else select.setAttribute(key, value);
      }
      element.parentNode?.insertBefore(select, element); element.remove();
    },
  };
}
