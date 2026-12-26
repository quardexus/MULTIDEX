// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Preserved visual Markdown subset; no agent protocol or executable markup.
function mdInline(target, s, inlineCode = true) {
  const re = /(`([^`]+)`)|(\*\*([^*]+)\*\*)|((?<![\w*])\*([^*\s][^*]*?)\*(?![\w*]))|((?<![\w])_([^_\s][^_]*?)_(?![\w]))|(\[([^\[\]]{1,500})\]\((https?:\/\/[^\s)]{1,2000})\))/g;
  let last = 0;
  let m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) target.appendChild(document.createTextNode(s.slice(last, m.index)));
    let el;
    if (m[1] && !inlineCode) el = document.createTextNode(m[0]);
    else if (m[1]) { el = document.createElement('code'); el.textContent = m[2]; }
    else if (m[3]) { el = document.createElement('strong'); el.textContent = m[4]; }
    else if (m[5]) { el = document.createElement('em'); el.textContent = m[6]; }
    else if (m[7]) { el = document.createElement('em'); el.textContent = m[8]; }
    else {
      el = document.createElement('a');
      el.textContent = m[10];
      el.href = m[11];
      el.target = '_blank';
      el.rel = 'noreferrer noopener';
    }
    target.appendChild(el);
    last = re.lastIndex;
  }
  if (last < s.length) target.appendChild(document.createTextNode(s.slice(last)));
}

const markdownState = new WeakMap();
const tablePendingLimit = 2048, tableColumnLimit = 64, tablePendingMS = 1500;

// A pipe is structural only outside an escaped character or a complete code
// span. Matching backtick runs also cover code containing a single backtick.
function codeSpans(text) {
  const runs = [], spans = new Map(), next = new Map();
  for (let start = text.indexOf('`'); start !== -1;) {
    let end = start;
    while (text[end] === '`') end++;
    runs.push({start, end}); start = text.indexOf('`', end);
  }
  // Index once instead of rescanning a long suffix for each unmatched run.
  for (let i = runs.length - 1; i >= 0; i--) {
    const run = runs[i], size = run.end - run.start, close = next.get(size);
    spans.set(run.start, {end: close ? close.end : run.end, contentStart: run.end, contentEnd: close?.start, matched: !!close});
    next.set(size, run);
  }
  return spans;
}

function tableRow(line) {
  if (!line.includes('|')) return {cells: [line.trim()], pipes: 0};
  const cells = [], separators = [];
  const spans = codeSpans(line);
  let cell = '';
  for (let i = 0; i < line.length; i++) {
    if (line[i] === '\\' && i + 1 < line.length) { cell += line[i] + line[++i]; continue; }
    if (line[i] === '`') {
      const code = spans.get(i);
      if (code) { cell += line.slice(i, code.end); i = code.end - 1; continue; }
    }
    if (line[i] === '|') { separators.push(i); cells.push(cell.trim()); cell = ''; }
    else cell += line[i];
  }
  cells.push(cell.trim());
  if (separators.length && line.slice(0, separators[0]).trim() === '') cells.shift();
  if (separators.length && line.slice(separators.at(-1) + 1).trim() === '') cells.pop();
  return {cells, pipes: separators.length};
}

function tableInline(target, source) {
  // Unescape table delimiters without making any of this text executable HTML.
  const text = source.replace(/(\\+)\|/g, (value, slashes) => slashes.length % 2 ? slashes.slice(0, -1) + '|' : value);
  const spans = codeSpans(text);
  let start = 0;
  for (let i = 0; i < text.length; i++) {
    if (text[i] === '\\') { i++; continue; }
    if (text[i] !== '`') continue;
    const code = spans.get(i);
    if (!code?.matched) { if (code) i = code.end - 1; continue; }
    mdInline(target, text.slice(start, i), false);
    const node = document.createElement('code'); node.textContent = text.slice(code.contentStart, code.contentEnd);
    target.appendChild(node);
    start = code.end; i = code.end - 1;
  }
  mdInline(target, text.slice(start), false);
}

// Keep the text node (and selections in its unchanged prefix) alive. A final
// answer can also replace/truncate a draft, so append-only is an optimization,
// never an assumption about the provider's protocol.
function patchText(node, value) {
  const before = node.data;
  if (before === value) return;
  if (value.startsWith(before)) { node.appendData(value.slice(before.length)); return; }
  let start = 0, end = 0;
  while (start < before.length && start < value.length && before[start] === value[start]) start++;
  while (end < before.length - start && end < value.length - start && before[before.length - end - 1] === value[value.length - end - 1]) end++;
  node.replaceData(start, before.length - start - end, value.slice(start, value.length - end));
}

export function renderPlainTextInto(root, text) {
  clearTimeout(markdownState.get(root)?.timer);
  markdownState.delete(root);
  root.classList.remove('agent-md');
  const value = String(text);
  if (root.childNodes.length === 1 && root.firstChild.nodeType === 3) patchText(root.firstChild, value);
  else if (value || root.childNodes.length) root.replaceChildren(document.createTextNode(value));
}

function reconcileNode(current, desired) {
  if (current.nodeType !== desired.nodeType || current.nodeName !== desired.nodeName) {
    current.parentNode.replaceChild(desired, current);
    return desired;
  }
  if (current.nodeType === 3) { patchText(current, desired.data); return current; }
  for (const attr of [...current.attributes]) if (!desired.hasAttribute(attr.name)) current.removeAttribute(attr.name);
  for (const attr of desired.attributes) if (current.getAttribute(attr.name) !== attr.value) current.setAttribute(attr.name, attr.value);
  reconcileChildren(current, [...desired.childNodes]);
  return current;
}

function reconcileChildren(parent, desired, offset = 0) {
  const result = [];
  for (let i = 0; i < desired.length; i++) {
    const current = parent.childNodes[offset + i];
    if (current) result.push(reconcileNode(current, desired[i]));
    else { parent.appendChild(desired[i]); result.push(desired[i]); }
  }
  while (parent.childNodes.length > offset + desired.length) parent.lastChild.remove();
  return result;
}

// Only the last open block can change when text is appended. Parse that tail,
// reconcile its nodes, and leave every earlier block untouched. On a rewrite,
// reconcile the complete answer so Markdown structure can change correctly.
export function renderMarkdownInto(root, text, {streaming = false, onFlush = null} = {}) {
  renderMarkdown(root, text, !!streaming, false, onFlush);
}

function renderMarkdown(root, text, streaming, force = false, onFlush = null) {
  const source = String(text).replace(/\r\n?/g, '\n');
  const old = markdownState.get(root);
  const expiredPending = old?.candidate && (old.candidate.expired || Date.now() >= old.candidate.deadline) &&
    old.blocks.at(-1)?.node.classList?.contains('md-table-pending');
  if (!force && !expiredPending && old?.source === source && old.streaming === streaming) {
    if (old) old.onFlush = onFlush || old.onFlush || null;
    return;
  }
  clearTimeout(old?.timer);
  const append = old && source.startsWith(old.source) && old.blocks.length;
  // An incomplete list marker initially forms a paragraph after a list. Once
  // its space arrives it joins that preceding list, so reopen that boundary too.
  // A held table line that is no table after all rejoins the paragraph or the
  // list item before it.
  const reopen = append && (old.blocks.at(-1).node.nodeName === 'P' &&
    ['UL', 'OL'].includes(old.blocks.at(-2)?.node.nodeName) ||
    old.blocks.at(-1).node.classList?.contains('md-table-pending') && ['P', 'UL', 'OL'].includes(old.blocks.at(-2)?.node.nodeName)) ? 2 : 1;
  const keep = append ? old.blocks.slice(0, -reopen) : [];
  const start = append ? old.blocks.at(-reopen).start : 0;
  let candidate = null;
  const hold = at => {
    candidate = append && old.candidate?.start === at ? old.candidate : {start: at, deadline: Date.now() + tablePendingMS};
    return !candidate.expired && Date.now() < candidate.deadline;
  };
  const tail = parseBlocks(source.slice(start), start, streaming, hold);
  const nodes = reconcileChildren(root, tail.map(block => block.node), keep.length);
  tail.forEach((block, index) => { block.node = nodes[index]; });
  const state = {source, streaming, blocks: [...keep, ...tail], candidate, timer: null, onFlush: onFlush || old?.onFlush || null};
  markdownState.set(root, state);
  if (candidate && !candidate.expired && Date.now() < candidate.deadline) {
    state.timer = setTimeout(() => {
      if (markdownState.get(root) !== state) return;
      candidate.expired = true; state.timer = null;
      // A removed chat must not be resurrected by its presentation timer.
      if (root.isConnected) {
        renderMarkdown(root, source, streaming, true, state.onFlush);
        state.onFlush?.();
      }
    }, Math.max(0, candidate.deadline - Date.now()));
  }
  root.classList.add('agent-md');
}

function parseBlocks(text, offset, streaming, hold) {
  const root = document.createElement('div'), blocks = [];
  const lines = text.split('\n'), starts = [];
  let position = offset;
  for (const line of lines) { starts.push(position); position += line.length + 1; }
  const block = (node, line) => { blocks.push({ node, start: starts[line] }); root.appendChild(node); };
  const fence = l => l.match(/^ {0,3}(`{3,}|~{3,})(.*)$/);
  const isFence = l => !!fence(l);
  const isHead  = (l) => /^#{1,4}\s+/.test(l);
  const isBullet = (l) => /^\s*[-*•]\s+/.test(l);
  const isNumbered = (l) => /^\s*\d+[.)]\s+/.test(l);
  const spaces = l => /^ */.exec(l)[0].length;
  // A fence runs from its opening line to a closing fence or the end of the
  // text. Inside a list item it was written at the item's indentation, so that
  // much is removed from each line and any deeper indentation stays
  // (CommonMark); a top-level fence (indent 0) keeps its lines as they are.
  const readFence = (from, indent) => {
    const dedent = l => { let n = 0; while (n < indent && l[n] === ' ') n++; return l.slice(n); };
    const opening = fence(dedent(lines[from]))[1];
    const closes = value => { const match = fence(dedent(value)); return match && match[1][0] === opening[0] && match[1].length >= opening.length && !match[2].trim(); };
    const pre = document.createElement('pre');
    const code = document.createElement('code');
    const buf = [];
    let next = from + 1;
    while (next < lines.length && !closes(lines[next])) { buf.push(dedent(lines[next])); next++; }
    code.textContent = buf.join('\n');
    pre.appendChild(code);
    return {pre, next: next + 1}; // past the closing fence (or EOF)
  };
  const tableAt = index => {
    if (!lines[index].includes('|') || isHead(lines[index]) || isBullet(lines[index]) || isNumbered(lines[index])) return null;
    const header = tableRow(lines[index]);
    const separator = index + 1 < lines.length ? tableRow(lines[index + 1]) : null;
    if (header.pipes && header.cells.length >= 2 && header.cells.length <= tableColumnLimit &&
        separator?.cells.length === header.cells.length && separator.cells.every(cell => /^:?-{3,}:?$/.test(cell))) {
      return {header: header.cells, align: separator.cells.map(cell => cell.startsWith(':') ? (cell.endsWith(':') ? 'center' : 'left') : cell.endsWith(':') ? 'right' : '')};
    }
    const remaining = text.length - (starts[index] - offset);
    if (streaming && remaining <= tablePendingLimit && header.cells.length <= tableColumnLimit &&
        header.pipes > 0 && /^\s*\|(?!\|)/.test(lines[index]) &&
        (index === lines.length - 1 || index === lines.length - 2 && /^\s*[:|\-\s]*$/.test(lines[index + 1])) && hold(starts[index])) {
      return {pending: true};
    }
    return null;
  };
  let i = 0;
  let list = null;
  let listTag = '';
  // List items stay flat, as before. `open` holds the content columns of the
  // items that a following line can still belong to, outermost first; a line
  // indented that far goes on in the last item, which renders after parsing.
  // `listKind` is the bullet or the delimiter of the list's own level, and
  // `loose` marks that a blank line came before the next item.
  let open = [], item = null, listKind = '', loose = false;
  const items = [];
  const closeList = () => { list = null; listTag = ''; listKind = ''; open = []; item = null; loose = false; };
  const continues = l => item !== null && spaces(l) >= open[0];
  const markerAt = l => l.match(/^(\s*)([-*•]|\d+[.)])(\s+)(.*)$/);
  const kindOf = marker => /\d/.test(marker) ? marker.slice(-1) : marker;
  // A marker goes on in the open list when the list is of its element type
  // and, at the list's own level, of its bullet or delimiter too: another one
  // starts a new list (CommonMark). Deeper items stay in the flat list.
  const joins = (lead, marker) => list !== null && listTag === (/\d/.test(marker) ? 'ol' : 'ul') &&
    (open[0] <= lead.length || kindOf(marker) === listKind);
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim() === '') {
      // A blank line ends the list unless its item goes on below it, or the
      // next item belongs to the same list: a loose list (CommonMark).
      let next = i + 1;
      if (item) while (next < lines.length && lines[next].trim() === '') next++;
      const marked = item && next < lines.length ? markerAt(lines[next]) : null;
      if (marked ? joins(marked[1], marked[2]) : item && next < lines.length && continues(lines[next])) {
        if (marked) loose = true; else item.gap = true;
        i = next; continue;
      }
      closeList(); i++; continue;
    }
    if (continues(line) && isFence(line.slice(spaces(line)))) {
      const fenced = readFence(i, spaces(line));
      item.parts.push({code: fenced.pre}); item.gap = false;
      i = fenced.next;
      continue;
    }
    if (isFence(line)) {
      closeList();
      const start = i, fenced = readFence(i, 0);
      block(fenced.pre, start);
      i = fenced.next;
      continue;
    }
    const table = tableAt(i);
    if (table) {
      closeList();
      if (table.pending) {
        const pending = document.createElement('span'); pending.className = 'md-table-pending'; pending.setAttribute('hidden', '');
        block(pending, i); break;
      }
      const start = i, wrap = document.createElement('div'), grid = document.createElement('table');
      wrap.className = 'md-table-scroll'; wrap.setAttribute('tabindex', '0');
      grid.className = 'md-table';
      const head = document.createElement('thead'), body = document.createElement('tbody');
      const row = (values, tag) => {
        const tr = document.createElement('tr');
        table.header.forEach((_, column) => {
          const cell = document.createElement(tag);
          if (tag === 'th') cell.setAttribute('scope', 'col');
          if (table.align[column]) cell.setAttribute('align', table.align[column]);
          tableInline(cell, values[column] || ''); tr.appendChild(cell);
        });
        return tr;
      };
      head.appendChild(row(table.header, 'th')); grid.appendChild(head); grid.appendChild(body); wrap.appendChild(grid);
      i += 2;
      while (i < lines.length && lines[i].trim() && !isFence(lines[i]) && !isHead(lines[i]) && !isBullet(lines[i]) && !isNumbered(lines[i])) {
        const data = tableRow(lines[i]);
        if ((!data.pipes && !(streaming && i === lines.length - 1)) || data.cells.length > table.header.length) break;
        body.appendChild(row(data.cells, 'td')); i++;
      }
      block(wrap, start); continue;
    }
    const h = line.match(/^(#{1,4})\s+(.*)$/);
    if (h) {
      closeList();
      const el = document.createElement('div');
      el.className = 'md-h md-h' + h[1].length;
      mdInline(el, h[2]);
      block(el, i);
      i++;
      continue;
    }
    const marked = markerAt(line);
    if (marked) {
      const [, lead, marker, gap, content] = marked;
      if (!joins(lead, marker)) {
        const ordered = /\d/.test(marker);
        list = document.createElement(ordered ? 'ol' : 'ul');
        listTag = ordered ? 'ol' : 'ul'; listKind = kindOf(marker);
        open = []; loose = false;
        // An ordered list keeps the number its first item starts at.
        const number = ordered ? Number(marker.slice(0, -1)) : 1;
        if (number !== 1 && Number.isSafeInteger(number)) list.setAttribute('start', String(number));
        block(list, i);
      }
      const li = document.createElement('li');
      // A blank line above the item keeps the gap it had as a separate list.
      if (loose) li.className = 'md-loose';
      loose = false;
      list.appendChild(li);
      // CommonMark content column: the marker and the 1–4 spaces after it.
      while (open.length && open.at(-1) > lead.length) open.pop();
      open.push(lead.length + marker.length + (content && gap.length <= 4 ? gap.length : 1));
      item = {li, parts: content ? [{text: [content]}] : [], gap: false};
      items.push(item);
      i++;
      continue;
    }
    if (continues(line)) {
      const last = item.parts.at(-1);
      if (last?.text && !item.gap) last.text.push(line.trimStart());
      else item.parts.push({text: [line.trimStart()]});
      item.gap = false;
      i++;
      continue;
    }
    // Paragraph: consecutive plain lines, single newlines become <br>.
    closeList();
    const p = document.createElement('p');
    const start = i;
    let first = true;
    while (i < lines.length) {
      const l = lines[i];
      if (l.trim() === '' || isFence(l) || isHead(l) || isBullet(l) || isNumbered(l)) break;
      if (i !== start && tableAt(i)) break;
      if (!first) p.appendChild(document.createElement('br'));
      mdInline(p, l);
      first = false;
      i++;
    }
    if (!first) block(p, start);
  }
  // An item of one paragraph stays inline in its <li>, exactly as before. An
  // item with a code block or several paragraphs holds them as <p> and <pre>,
  // as CommonMark renders it.
  for (const {li, parts} of items) {
    const inline = parts.length === 1 && !!parts[0].text;
    for (const part of parts) {
      if (part.code) { li.appendChild(part.code); continue; }
      const target = inline ? li : li.appendChild(document.createElement('p'));
      part.text.forEach((value, index) => { if (index) target.appendChild(document.createElement('br')); mdInline(target, value); });
    }
  }
  return blocks;
}
