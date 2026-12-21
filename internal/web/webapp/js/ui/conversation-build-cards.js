// Typed build results reuse the pre-rebuild file/patch/install presentation.
// No model-text protocol parsing, source execution or implicit app opening.
const buildCardTools = new Set(['apps.stage', 'apps.dependencies', 'apps.build', 'apps.install']);
const buildCardObject = value => value && typeof value === 'object' && !Array.isArray(value);
const buildCardBytes = text => new TextEncoder().encode(text).length;
const buildCardSize = bytes => bytes < 1024 ? `${bytes} B` : `${(bytes / 1024).toFixed(1)} KB`;

export function createConversationBuildCards(host, chip, { api, t, current, preserveLayout, onError, onInstalled }) {
  let record = null, disposed = false, result = null, intent = null;
  let root = null, warning = null, openButton = null, files = null, details = null;
  let fileSource = null, chipText = null;
  const fileCards = new Map(), pending = new Map();
  const node = (tag, className, parent) => { const value = document.createElement(tag); value.className = className; parent?.appendChild(value); return value; };
  const valid = saved => !!saved && !disposed && record === saved && current(saved);
  // Content arriving for a spoiler the user just opened keeps its header in
  // place until the user scrolls the list.
  const updateLayout = (work, anchor = null) => { const restore = preserveLayout(anchor, true); work(); restore(); };
  // Repainted on every chat render: write only what changed, so a selection
  // in a settled card survives.
  const put = (element, value) => { if (element.textContent !== value) element.textContent = value; };
  function spoiler(title, parent, bodyTag = 'div') {
    const element = node('details', 'agent-file', parent);
    const summary = node('summary', '', element);
    const name = node('span', 'agent-file-name', summary);
    const size = node('span', 'agent-file-size', summary);
    const body = node(bodyTag, 'agent-file-body', element);
    name.textContent = title;
    let restore, owner;
    summary.addEventListener('click', () => { owner = record; if (valid(owner)) { restore = preserveLayout(summary); queueMicrotask(() => { if (valid(owner)) restore?.(); restore = null; }); } });
    element.addEventListener('toggle', () => { if (valid(owner)) restore?.(); restore = null; });
    return { element, summary, name, size, body };
  }
  function reset() {
    root?.remove(); warning?.remove(); openButton?.remove(); details?.element.remove();
    root = warning = openButton = files = details = null;
    fileSource = null; fileCards.clear(); pending.clear(); result = intent = null; chipText = null;
    chip.classList.remove('agent-chip--app');
  }
  // Full saved JSON is an internal transport. Never render it into the feed.
  async function readSaved(field, saved, isOpen) {
    const key = `${saved.key}:${field}`;
    if (pending.has(key)) return pending.get(key);
    const task = (async () => {
      const route = `/api/v1/agent/sessions/${encodeURIComponent(saved.session)}`;
      let offset = 0, total = null, text = '';
      while (valid(saved) && isOpen()) {
        const part = await api('GET', `${route}/turns/${encodeURIComponent(saved.turn)}/text?field=${encodeURIComponent(`step:${saved.step}:${field}`)}&offset=${offset}&limit=16384`);
        if (!valid(saved) || !isOpen()) return null;
        const count = typeof part.text === 'string' ? [...part.text].length : -1;
        if (typeof part.text !== 'string' || !Number.isSafeInteger(part.total) || part.total < 0 || part.offset !== offset || !Number.isSafeInteger(part.next_offset) || part.next_offset !== offset + count || part.next_offset > part.total || (total !== null && total !== part.total) || (count === 0 && offset < part.total)) throw new Error(t('chat.result_changed'));
        total = part.total; offset = part.next_offset; text += part.text;
        if (offset === total) break;
      }
      if (!valid(saved) || !isOpen()) return null;
      // Windows have no revision field; reconcile against the same saved step
      // after the complete read, including when opening an older history page.
      const snapshot = await api('GET', `${route}?before=${saved.number + 1}&limit=1`);
      if (!valid(saved) || !isOpen()) return null;
      const turn = [...(snapshot.turns || []), ...(snapshot.active ? [snapshot.active] : [])].find(item => item.id === saved.turn);
      const step = turn?.steps?.find(item => item.id === saved.step);
      if (step?.revision !== saved.revision || step.state !== 'completed' || !Number.isSafeInteger(snapshot.durable_revision) || snapshot.durable_revision < saved.revision) throw new Error(t('chat.result_changed'));
      const value = JSON.parse(text);
      if (!buildCardObject(value)) throw new Error(t('chat.result_read_error'));
      return value;
    })();
    pending.set(key, task);
    try { return await task; } finally { if (pending.get(key) === task) pending.delete(key); }
  }
  async function loadInto(view, field, apply) {
    const saved = record;
    if (!valid(saved) || !view.element.open) return;
    const anchor = () => view.element.open ? view.summary : null;
    updateLayout(() => { view.size.textContent = t('home.loading'); }, anchor());
    try {
      const value = await readSaved(field, saved, () => view.element.open);
      if (!value || !valid(saved)) return;
      updateLayout(() => { apply(value); paint(); }, anchor());
    } catch (error) {
      if (valid(saved)) updateLayout(() => { view.body.textContent = error.message || t('chat.result_read_error'); }, anchor());
    } finally { if (valid(saved)) updateLayout(() => { view.size.textContent = ''; }, anchor()); }
  }
  function patchSide(text, kind, sign, parent) {
    const side = node('div', `agent-patch-side agent-patch-side--${kind}`, parent);
    for (const line of text.split('\n')) {
      const row = node('div', 'agent-patch-line', side);
      node('span', 'agent-patch-mark', row).textContent = sign;
      node('span', 'agent-patch-code', row).textContent = line;
    }
  }
  function paintFiles(parent, changes) {
    if (fileSource !== changes) {
      // Details and known files share one wrapping strip. Populating the file
      // source must not detach that disclosure or lose its current selection.
      for (const child of [...parent.childNodes]) if (child !== details?.element) child.remove();
      fileCards.clear(); fileSource = changes;
      for (const change of changes) {
        if (!buildCardObject(change) || typeof change.path !== 'string' || !['write', 'replace', 'delete'].includes(change.op)) continue;
        if (change.op === 'delete') {
          const deletion = node('span', 'agent-chip', parent);
          deletion.textContent = `⌫ ${change.path}`;
          continue;
        }
        const patch = change.op === 'replace';
        const card = spoiler((patch ? '± ' : '') + change.path, parent, patch ? 'div' : 'pre');
        card.element.dataset.path = patch ? `patch:${change.path}` : change.path;
        if (patch) {
          card.element.classList.add('agent-file--patch'); card.body.classList.add('agent-patch-body');
          const edits = Array.isArray(change.edits) ? change.edits : [change];
          for (const edit of edits) {
            if (!buildCardObject(edit)) continue;
            const hunk = node('div', 'agent-patch-hunk', card.body);
            patchSide(typeof edit.search === 'string' ? edit.search : '', 'del', '−', hunk);
            patchSide(typeof edit.replacement === 'string' ? edit.replacement : '', 'add', '+', hunk);
          }
        } else {
          node('code', '', card.body).textContent = typeof change.content === 'string' ? change.content : '';
          const saved = record;
          let following = true;
          card.body.addEventListener('scroll', () => { following = card.body.scrollHeight - card.body.scrollTop - card.body.clientHeight <= 6; }, { passive: true });
          card.element.addEventListener('toggle', () => {
            if (valid(saved) && card.element.open && following) card.body.scrollTop = card.body.scrollHeight;
          });
        }
        fileCards.set(change.path, { ...card, change });
      }
    }
    for (const card of fileCards.values()) {
      if (card.change.op === 'replace') {
        const count = Array.isArray(card.change.edits) ? card.change.edits.length : 1;
        put(card.size, `${count} ${t(count === 1 ? 'agent.patch_change_one' : 'agent.patch_changes')}`);
      }
      else put(card.size, buildCardSize(card.bytes ??= buildCardBytes(card.change.content || '')));
    }
  }
  function paintDetails() {
    put(details.name, t('chat.result_details'));
    if (!details.element.open || !result) return;
    // Display known receipt fields and diagnostic prose, never serialized JSON.
    const rows = [];
    for (const key of ['app', 'version', 'draft_ref', 'candidate_ref', 'build_ref', 'ref', 'source_sha256', 'package_sha256']) if (typeof result[key] === 'string') rows.push(`${key}: ${result[key]}`);
    for (const path of Array.isArray(result.changed_lock_paths) ? result.changed_lock_paths : []) if (typeof path === 'string') rows.push(path);
    for (const diagnostic of Array.isArray(result.diagnostics) ? result.diagnostics : []) if (buildCardObject(diagnostic)) rows.push([diagnostic.path, diagnostic.line, diagnostic.column].filter(Boolean).join(':') + (diagnostic.message ? ` — ${diagnostic.message}` : ''));
    if (buildCardObject(result.warnings)) for (const [kind, message] of Object.entries(result.warnings)) if (typeof message === 'string') rows.push(`${kind}: ${message}`);
    const text = rows.join('\n');
    if (details.body.textContent !== text) details.body.textContent = text;
  }
  function paint() {
    if (!record) return;
    const app = typeof result?.app === 'string' ? result.app : record.app;
    const version = typeof result?.version === 'string' ? ` v${result.version}` : '';
    const installed = record.tool === 'apps.install' && result?.installed === true && typeof result.app === 'string' && /^[a-z0-9][a-z0-9-]{0,127}$/.test(app);
    chip.classList.toggle('agent-chip--app', installed);
    chipText = null;
    if (installed) chipText = `✓ ${app}${version} — ${t(result.archived === true ? 'agent.chip_updated' : 'agent.chip_installed')}`;
    else if (record.tool === 'apps.dependencies' && result?.dependencies_prepared === true && result?.staged === true) {
      chipText = `◉ ${app}${version} — ${t(result.unchanged === true ? 'chat.build_unchanged' : 'agent.dependencies_prepared')}`;
    }
    else if (record.tool === 'apps.stage' && result?.staged === true) {
      chipText = `◉ ${app}${version} — ${t(result.unchanged === true ? 'chat.build_unchanged' : 'agent.build_draft_saved')}`;
    } else if (record.tool === 'apps.build' && result) {
      const label = result.unchanged === true ? t('chat.build_unchanged') : result.built === true ? t('chat.build_ready') : t(result.candidate_ref ? 'agent.build_candidate_saved' : 'agent.build_failed');
      chipText = `${result.built === true ? '✓' : result.unchanged === true ? '◉' : '⚠'} ${app}${version} — ${label}`;
    }
    // The row writes the chip it does not own; the title stays the row's.
    if (chipText !== null) {
      put(chip, chipText);
      const label = `${chipText}: ${chip.title}`;
      if (chip.getAttribute('aria-label') !== label) chip.setAttribute('aria-label', label);
    }
    if (installed && valid(record)) onInstalled?.(record, result);
    if (installed && !openButton) {
      openButton = node('button', 'btn btn--sm agent-open-app'); openButton.type = 'button';
      host.appendChild(openButton);
      openButton.addEventListener('click', async () => {
        const saved = record;
        if (!valid(saved) || openButton.disabled) return;
        const button = openButton; button.disabled = true;
        try { await window.__APP__?.openApp?.(result.app); }
        catch (error) { if (valid(saved)) onError(error); }
        finally { if (valid(saved)) button.disabled = false; }
      });
    }
    if (openButton) { put(openButton, t('agent.open_app')); openButton.classList.toggle('hidden', !installed); }
    const warnings = buildCardObject(result?.warnings) ? Object.values(result.warnings).filter(value => typeof value === 'string') : [];
    put(warning, warnings.join('\n')); warning.classList.toggle('hidden', !warnings.length);
    const changes = intent?.args?.changes;
    if (Array.isArray(changes)) {
      if (files) { put(files.name, t('chat.files')); paintFiles(files.body, changes); }
      else paintFiles(root, changes);
    } else if (['apps.stage', 'apps.build'].includes(record.tool) && !files) {
      const saved = record, view = files = spoiler(t('chat.files'), root);
      view.element.addEventListener('toggle', () => { if (valid(saved) && view.element.open && !intent) void loadInto(view, 'intent', value => { intent = value; }); });
    } else if (files) put(files.name, t('chat.files'));
    paintDetails();
  }
  return {
    update(session, turn, step, durable) {
      const tool = step.request?.tool;
      const eligible = buildCardTools.has(tool) && step.state === 'completed' && step.receipt?.ok === true && step.receipt.may_have_executed !== true && Number.isSafeInteger(step.revision) && step.revision > 0 && step.revision <= durable;
      if (!eligible) { if (record) { record = null; reset(); } return; }
      const key = `${session}:${turn.id}:${step.id}:${step.revision}`;
      if (record?.key !== key) {
        reset(); record = { key, session, turn: turn.id, number: turn.number, step: step.id, revision: step.revision, tool, app: step.intent?.app || '' };
        result = buildCardObject(step.receipt.result) ? step.receipt.result : null;
        intent = buildCardObject(step.intent?.args) ? step.intent : null;
        root = node('div', 'agent-build-disclosures', host);
        warning = node('div', 'settings-desc hidden', host);
        const saved = record, view = details = spoiler(t('chat.result_details'), root, 'pre');
        view.element.addEventListener('toggle', () => {
          if (!valid(saved) || !view.element.open) return;
          if (!result) void loadInto(view, 'result', value => { result = value; });
          else paintDetails();
        });
      }
      paint();
    },
    ownsChip: () => !!record && chipText !== null,
    dispose() { disposed = true; record = null; reset(); },
  };
}
