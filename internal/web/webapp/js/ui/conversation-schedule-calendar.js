// The datetime-local input remains the value authority. Its native popup does
// not reliably follow the page theme, so this small editor owns only selection.
export function createScheduleCalendar({input, t}) {
  const doc = input.ownerDocument || document, view = doc.defaultView || globalThis;
  const node = (tag, cls, parent) => { const el = doc.createElement(tag); el.className = cls; parent?.appendChild(el); return el; };
  const wrapper = node('span', 'agent-calendar-field');
  input.parentNode.insertBefore(wrapper, input); wrapper.appendChild(input);
  const originalReadonly = input.readOnly;
  input.readOnly = true; input.classList.add('agent-calendar-input');
  const opener = node('button', 'agent-calendar-open', wrapper); opener.type = 'button';
  opener.innerHTML = '<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2.5" y="3.5" width="11" height="10" rx="1.5"/><path d="M5 2v3m6-3v3M3 7h10"/></svg>';
  const popup = node('section', 'agent-calendar-popup hidden');
  popup.id = `${input.id}Calendar`; popup.setAttribute('role', 'dialog');
  const title = node('span', 'agent-calendar-title', popup); title.id = `${popup.id}Title`;
  popup.setAttribute('aria-labelledby', title.id);
  const heading = node('div', 'agent-calendar-heading', popup);
  const action = (parent, cls, label, handler) => { const el = node('button', cls, parent); el.type = 'button'; el.textContent = label; el.addEventListener('click', handler); return el; };
  const previousYear = action(heading, 'agent-calendar-nav', '«', () => moveMonth(-12));
  const previousMonth = action(heading, 'agent-calendar-nav', '‹', () => moveMonth(-1));
  const month = node('strong', 'agent-calendar-month', heading); month.setAttribute('aria-live', 'polite');
  const nextMonth = action(heading, 'agent-calendar-nav', '›', () => moveMonth(1));
  const nextYear = action(heading, 'agent-calendar-nav', '»', () => moveMonth(12));
  const weekdays = node('div', 'agent-calendar-weekdays', popup); weekdays.setAttribute('aria-hidden', 'true');
  const grid = node('div', 'agent-calendar-days', popup); grid.setAttribute('role', 'group');
  const timeLabel = node('label', 'agent-calendar-time', popup), timeText = node('span', '', timeLabel), time = node('input', '', timeLabel);
  time.type = 'text'; time.inputMode = 'numeric'; time.maxLength = 8; time.autocomplete = 'off'; time.spellcheck = false;
  const error = node('small', 'agent-calendar-error hidden', popup); error.setAttribute('role', 'alert'); error.id = `${popup.id}Error`;
  time.setAttribute('aria-describedby', error.id);
  const actions = node('div', 'agent-calendar-actions', popup);
  const today = action(actions, 'btn btn--sm agent-calendar-today', '', () => choose(new Date()));
  const cancel = action(actions, 'btn btn--sm', '', () => close(true));
  const apply = action(actions, 'btn btn--sm', '', commit);
  const removers = [];
  const listen = (target, event, handler) => { target.addEventListener(event, handler); removers.push(() => target.removeEventListener(event, handler)); };
  let opened = false, disposed = false, observer = null, selected, cursor, focusedBefore, firstDay = 1, locale = 'en', days = [];
  const pad = value => String(value).padStart(2, '0');
  const stamp = date => `${String(date.getFullYear()).padStart(4, '0')}-${pad(date.getMonth()+1)}-${pad(date.getDate())}`;
  const dateAt = (year, month, day) => { const value = new Date(0); value.setFullYear(year, month, day); value.setHours(12, 0, 0, 0); return value; };
  const available = () => !disposed && !input.disabled && input.isConnected !== false &&
    (!input.getClientRects || input.getClientRects().length > 0);
  // Native datetime segments can force LTR even inside an RTL form.
  const isRTL = () => view.getComputedStyle?.(wrapper).direction === 'rtl';

  function position() {
    if (!opened) return;
    if (!available()) { close(); return; }
    const viewport = view.visualViewport, left = viewport?.offsetLeft || 0, top = viewport?.offsetTop || 0;
    const width = viewport?.width || view.innerWidth, height = viewport?.height || view.innerHeight;
    popup.style.maxWidth = `${Math.max(0, width - 16)}px`; popup.style.maxHeight = `${Math.max(0, height - 16)}px`;
    const rect = wrapper.getBoundingClientRect(), box = popup.getBoundingClientRect();
    const x = isRTL() ? rect.right - box.width : rect.left;
    const below = top + height - rect.bottom, above = rect.top - top;
    const y = below < box.height + 8 && above > below ? rect.top - box.height - 4 : rect.bottom + 4;
    popup.style.left = `${Math.max(left + 8, Math.min(x, left + width - box.width - 8))}px`;
    popup.style.top = `${Math.max(top + 8, Math.min(y, top + height - box.height - 8))}px`;
  }
  function focusDay() { days.find(day => day.dataset.date === stamp(cursor))?.focus(); }
  function renderDays() {
    const restoreFocus = grid.contains(doc.activeElement);
    locale = doc.documentElement.lang || 'en';
    try { const info = new Intl.Locale(locale); firstDay = (info.getWeekInfo?.() || info.weekInfo)?.firstDay % 7; } catch { firstDay = 1; }
    if (!Number.isInteger(firstDay)) firstDay = 1;
    const year = cursor.getFullYear(), index = cursor.getMonth();
    month.textContent = new Intl.DateTimeFormat(locale, {month: 'long', year: 'numeric', calendar: 'gregory'}).format(cursor);
    grid.setAttribute('aria-label', month.textContent);
    weekdays.textContent = ''; grid.textContent = ''; days = [];
    const weekday = new Intl.DateTimeFormat(locale, {weekday: 'short'}), number = new Intl.NumberFormat(locale, {useGrouping: false});
    for (let day = 0; day < 7; day++) {
      const label = node('span', '', weekdays); label.textContent = label.title = weekday.format(dateAt(2023, 0, 1 + (firstDay + day) % 7));
    }
    const start = dateAt(year, index, 1), offset = (start.getDay() - firstDay + 7) % 7;
    for (let day = 0; day < 42; day++) {
      const value = dateAt(year, index, day - offset + 1), key = stamp(value);
      const cell = action(grid, 'agent-calendar-day', number.format(value.getDate()), () => choose(value));
      cell.dataset.date = key; cell.tabIndex = key === stamp(cursor) ? 0 : -1;
      cell.classList.toggle('agent-calendar-day--outside', value.getMonth() !== index);
      cell.setAttribute('aria-pressed', String(key === stamp(selected)));
      cell.setAttribute('aria-label', new Intl.DateTimeFormat(locale, {dateStyle: 'full', calendar: 'gregory'}).format(value));
      if (key === stamp(new Date())) cell.setAttribute('aria-current', 'date');
      cell.disabled = value.getFullYear() < 1 || value.getFullYear() > 9999;
      days.push(cell);
    }
    previousYear.disabled = year <= 1; nextYear.disabled = year >= 9999;
    previousMonth.disabled = year === 1 && index === 0; nextMonth.disabled = year === 9999 && index === 11;
    position(); if (restoreFocus) focusDay();
  }
  function choose(value) { selected = cursor = dateAt(value.getFullYear(), value.getMonth(), value.getDate()); renderDays(); focusDay(); }
  function moveMonth(delta, focus = false) {
    const first = dateAt(cursor.getFullYear(), cursor.getMonth() + delta, 1);
    if (first.getFullYear() < 1 || first.getFullYear() > 9999) return;
    cursor = dateAt(first.getFullYear(), first.getMonth(), Math.min(cursor.getDate(), dateAt(first.getFullYear(), first.getMonth() + 1, 0).getDate()));
    renderDays(); if (focus) focusDay();
  }
  function sync() {
    if (disposed) return;
    opener.disabled = input.disabled;
    opener.title = t('agent.schedule_calendar', 'Calendar'); opener.setAttribute('aria-label', opener.title);
    for (const target of [input, opener]) {
      target.setAttribute('aria-haspopup', 'dialog'); target.setAttribute('aria-controls', popup.id); target.setAttribute('aria-expanded', String(opened));
    }
    title.textContent = t('agent.schedule_start_at', 'Date and time');
    timeText.textContent = t('agent.calendar_time', 'Time');
    today.textContent = t('agent.calendar_today', 'Today'); cancel.textContent = t('modal.cancel', 'Cancel'); apply.textContent = t('agent.calendar_apply', 'Apply');
    for (const [button, key, fallback] of [[previousYear, 'previous_year', 'Previous year'], [previousMonth, 'previous_month', 'Previous month'], [nextMonth, 'next_month', 'Next month'], [nextYear, 'next_year', 'Next year']]) {
      button.title = t('agent.calendar_' + key, fallback); button.setAttribute('aria-label', button.title);
    }
    error.textContent = t('agent.schedule_invalid_date', 'Choose a valid date and time.');
    if (opened) { if (!available()) close(); else renderDays(); }
  }
  function outside(event) { if (!wrapper.contains(event.target) && !popup.contains(event.target)) close(); }
  function scrolled(event) { if (!popup.contains(event.target)) position(); }
  function open() {
    if (opened || !available()) return;
    const value = /^(\d{4,})-(\d{2})-(\d{2})T(\d{2}:\d{2})(:\d{2})?/.exec(input.value), now = new Date();
    selected = cursor = value ? dateAt(Number(value[1]), Number(value[2])-1, Number(value[3])) : dateAt(now.getFullYear(), now.getMonth(), now.getDate());
    time.value = value ? value[4] + (value[5] || '') : `${pad(now.getHours())}:${pad(now.getMinutes())}`;
    time.placeholder = value?.[5] ? 'HH:MM:SS' : 'HH:MM'; time.removeAttribute('aria-invalid'); error.classList.add('hidden');
    focusedBefore = doc.activeElement; opened = true; doc.body.appendChild(popup); popup.classList.remove('hidden'); sync(); focusDay();
    doc.addEventListener('pointerdown', outside, true); doc.addEventListener('focusin', outside, true); doc.addEventListener('scroll', scrolled, true);
    view.addEventListener?.('resize', position); view.visualViewport?.addEventListener('resize', position); view.visualViewport?.addEventListener('scroll', position);
    if (typeof MutationObserver === 'function') {
      observer = new MutationObserver(() => { if (!available()) close(); else position(); });
      for (let parent = input; parent && parent !== doc; parent = parent.parentNode) observer.observe(parent, {attributes: true, attributeFilter: ['class', 'style', 'hidden', 'disabled', 'dir']});
    }
  }
  function close(focus = false) {
    if (!opened) return;
    opened = false; popup.classList.add('hidden'); popup.remove(); observer?.disconnect(); observer = null;
    for (const target of [input, opener]) target.setAttribute('aria-expanded', 'false');
    doc.removeEventListener('pointerdown', outside, true); doc.removeEventListener('focusin', outside, true); doc.removeEventListener('scroll', scrolled, true);
    view.removeEventListener?.('resize', position); view.visualViewport?.removeEventListener('resize', position); view.visualViewport?.removeEventListener('scroll', position);
    if (focus && available()) (focusedBefore === input ? input : opener).focus({preventScroll: true});
  }
  function commit() {
    if (!opened || !available()) return;
    const match = /^([01]\d|2[0-3]):([0-5]\d)(?::([0-5]\d))?$/.exec(time.value.trim());
    const next = match ? `${stamp(selected)}T${match[0]}` : '', parsed = new Date(next);
    // Preserve the existing scheduler's rejection of local DST gaps.
    if (!match || !Number.isFinite(parsed.getTime()) || stamp(parsed) !== stamp(selected) || parsed.getHours() !== Number(match[1]) || parsed.getMinutes() !== Number(match[2])) {
      time.setAttribute('aria-invalid', 'true'); error.classList.remove('hidden'); position(); time.focus(); return;
    }
    const before = input.value; input.value = next; close(true);
    if (input.value !== before) {
      input.dispatchEvent(new Event('input', {bubbles: true})); input.dispatchEvent(new Event('change', {bubbles: true}));
    }
  }
  function keydown(event) {
    if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(true); return; }
    if (event.key === 'Tab') {
      const stops = [...popup.querySelectorAll('button:not(:disabled), input:not(:disabled)')].filter(el => el.tabIndex >= 0);
      if (event.shiftKey && doc.activeElement === stops[0]) { event.preventDefault(); stops.at(-1)?.focus(); }
      else if (!event.shiftKey && doc.activeElement === stops.at(-1)) { event.preventDefault(); stops[0]?.focus(); }
      return;
    }
    if (event.target === time && event.key === 'Enter') { event.preventDefault(); commit(); return; }
    if (!grid.contains(event.target) || event.ctrlKey || event.metaKey || event.altKey) return;
    if (event.key === 'PageUp' || event.key === 'PageDown') { event.preventDefault(); moveMonth((event.key === 'PageUp' ? -1 : 1) * (event.shiftKey ? 12 : 1), true); return; }
    const offset = (cursor.getDay() - firstDay + 7) % 7;
    const delta = {ArrowLeft: isRTL() ? 1 : -1, ArrowRight: isRTL() ? -1 : 1, ArrowUp: -7, ArrowDown: 7, Home: -offset, End: 6-offset}[event.key];
    if (delta !== undefined) {
      event.preventDefault(); const next = dateAt(cursor.getFullYear(), cursor.getMonth(), cursor.getDate() + delta);
      if (next.getFullYear() < 1 || next.getFullYear() > 9999) return;
      cursor = next; renderDays(); focusDay();
    }
  }
  listen(opener, 'click', () => opened ? close(true) : open());
  listen(input, 'click', open);
  listen(input, 'keydown', event => {
    if (['Enter', ' ', 'ArrowDown'].includes(event.key)) { event.preventDefault(); open(); }
    else if (event.key === 'Escape' && opened) { event.preventDefault(); close(true); }
  });
  listen(popup, 'keydown', keydown);
  sync();
  return {sync, close, dispose() {
    if (disposed) return; close(); disposed = true; removers.forEach(remove => remove());
    input.readOnly = originalReadonly; input.classList.remove('agent-calendar-input');
    for (const attribute of ['aria-haspopup', 'aria-controls', 'aria-expanded']) input.removeAttribute(attribute);
    wrapper.parentNode?.insertBefore(input, wrapper); wrapper.remove();
  }};
}
