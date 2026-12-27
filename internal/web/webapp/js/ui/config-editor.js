import { api } from '../api.js';
import { showToast } from '../components/toast.js';
import { bindText, t } from '../i18n.js';
import { esc, formatName } from '../util.js';
import { getModuleMetadata, moduleDisplayName } from './module-metadata.js';
import {createModuleExecution} from './module-execution.js';

let currentModuleName = null;
let editorGeneration = 0;
let metadataGeneration = 0;
let executionChoice = null;

export function initConfigEditor() {
  document.getElementById('configEditorClose')?.addEventListener('click', closeEditor);
  document.getElementById('configEditorCancel')?.addEventListener('click', closeEditor);
  document.getElementById('configEditorSave')?.addEventListener('click', saveConfig);
  document.getElementById('configEditorModal')?.addEventListener('click', (e) => {
    if (e.target.id === 'configEditorModal') closeEditor();
  });
  document.addEventListener('mdx:module-metadata-changed', event => {
    if (!event.detail?.names?.includes(currentModuleName)) return;
    metadataGeneration += 1;
    refreshEditorMetadata();
  });
  document.addEventListener('mdx:lang-changed', refreshEditorMetadata);
}

export async function openConfigEditor(moduleName) {
  executionChoice?.dispose(); executionChoice = null;
  const generation = ++editorGeneration, metadataBeforeLoad = metadataGeneration;
  currentModuleName = moduleName;
  refreshEditorMetadata();

  const body = document.getElementById('configEditorBody');
  if (!body) return;
  body.innerHTML = `<div style="color:var(--muted);text-align:center;padding:20px">${t('home.loading', 'Loading...')}</div>`;
  document.getElementById('configEditorModal')?.classList.remove('hidden');

  try {
    // Only an installed package has frames; other modules have no window policy.
    const [cfg, windows] = await Promise.all([
      api('GET', `/api/v1/modules/${encodeURIComponent(moduleName)}/config`),
      api('GET', `/api/v1/modules/${encodeURIComponent(moduleName)}/windows`).catch(() => null),
    ]);
    if (generation !== editorGeneration || currentModuleName !== moduleName) return;
    body.innerHTML = '';
    body.appendChild(buildConfigForm(cfg, windows));
    executionChoice = createModuleExecution(moduleName, () => generation === editorGeneration && currentModuleName === moduleName);
    body.appendChild(executionChoice.root); void executionChoice.load();
    // A status accepted while the form was loading is newer than that read.
    if (metadataBeforeLoad !== metadataGeneration) refreshEditorMetadata();
  } catch (e) {
    if (generation !== editorGeneration || currentModuleName !== moduleName) return;
    body.innerHTML = `<div style="color:var(--danger);padding:12px">${t('cfg.error', 'Error:')} ${esc(e.message)}</div>`;
  }
}

function refreshEditorMetadata() {
  if (!currentModuleName) return;
  const title = document.getElementById('configEditorTitle');
  const label = `${moduleDisplayName(currentModuleName)} — ${t('cfg.title', 'Config')}`;
  if (title && title.textContent !== label) title.textContent = label;
  const metadata = getModuleMetadata(currentModuleName);
  if (!metadata) return;
  // Do not rebuild the form: launch settings, secret drafts and focus belong
  // to the user until saved. Only these two fields are host-owned metadata.
  for (const [id, value] of [['cfg-type', moduleTypeTitle(metadata.type)], ['cfg-version', metadata.version]]) {
    const field = document.getElementById(id);
    if (field?.readOnly && field.value !== value) field.value = value;
  }
}

function closeEditor() {
  executionChoice?.dispose(); executionChoice = null;
  editorGeneration += 1;
  document.getElementById('configEditorModal')?.classList.add('hidden');
  currentModuleName = null;
}

async function saveConfig() {
  if (!currentModuleName) return;
  const body = document.getElementById('configEditorBody');
  if (!body) return;
  const moduleName = currentModuleName, generation = editorGeneration;

  try {
    const cfg = collectConfig(body);
    const groupId = body.querySelector('#cfg-group')?.value || '';
    await api('PUT', `/api/v1/modules/${encodeURIComponent(moduleName)}/config`, cfg);
    await api('PUT', `/api/v1/modules/${encodeURIComponent(moduleName)}/group`, { group_id: groupId });
    const windows = body.querySelector('#cfg-multiple-windows');
    if (windows && windows.checked !== (windows.dataset.initial === 'true')) {
      await api('PUT', `/api/v1/modules/${encodeURIComponent(moduleName)}/windows`, { allow_multiple: windows.checked });
    }
    showToast(t('cfg.saved', 'Config saved — restart the module to apply launch changes'), 'success');
    if (generation === editorGeneration && currentModuleName === moduleName) closeEditor();
  } catch (e) {
    showToast(`${t('cfg.save_failed', 'Save failed:')} ${e.message}`, 'error');
  }
}

function buildConfigForm(cfg, windows = null) {
  const form = document.createElement('div');
  form.className = 'cfg-form';
  form._deletedSecretKeys = new Set();

  const notice = document.createElement('div');
  notice.className = 'cfg-launch-notice';
  notice.textContent = t('cfg.notice', 'Launch arguments and environment apply only to this app alias after its next restart.');
  form.appendChild(notice);

  const typeField = buildField('type', t('cfg.type', 'Type'), moduleTypeTitle(cfg.type), 'text', '');
  typeField.querySelector('input').readOnly = true;
  form.appendChild(typeField);

  form.appendChild(buildGroupField(cfg.groups || [], cfg.group_id));

  const versionField = buildField('version', t('cfg.version', 'Version'), cfg.version || '', 'text', t('cfg.version_ph', 'Package version'));
  versionField.querySelector('input').readOnly = true;
  form.appendChild(versionField);

  form.appendChild(buildField('command', t('cfg.command', 'Command'), cfg.command || '', 'text', t('cfg.command_ph', 'Startup command')));

  form.appendChild(buildField('workdir', t('cfg.workdir', 'Working Directory'), cfg.workdir || '', 'text', t('cfg.workdir_ph', 'Working directory path')));

  form.appendChild(buildLaunchSection(
    t('cfg.args', 'Launch arguments'),
    t('cfg.args_desc', 'One exact process argument per row. Quotes are not needed; use separate rows for a flag and its value.'),
    buildArgsEditor(Array.isArray(cfg.args) ? cfg.args : []),
  ));

  if (cfg.managed === true) {
    for (const input of form.querySelectorAll('#cfg-command, #cfg-workdir, .cfg-argument-value')) input.readOnly = true;
    for (const button of form.querySelectorAll('.cfg-args-editor button')) button.disabled = true;
  }

  form.appendChild(buildLaunchSection(
    t('cfg.env', 'Environment'),
    t('cfg.env_desc', 'Visible variables passed only to this app. PORT is reserved and supplied by Dexus.'),
    buildEnvironmentEditor(cfg.env || {}),
  ));

  form.appendChild(buildLaunchSection(
    t('cfg.secrets', 'Secret environment'),
    t('cfg.secrets_desc', 'Values are write-only and stored outside dexus.yml. Leave a stored value blank to keep it.'),
    buildSecretEnvironmentEditor(Array.isArray(cfg.secret_env_keys) ? cfg.secret_env_keys : [], form),
  ));

  form.appendChild(buildToggle('autostart', t('cfg.autostart', 'Autostart'), cfg.autostart, t('cfg.autostart_desc', 'Launch on engine start')));

  form.appendChild(buildToggle('frontend', t('cfg.frontend', 'Frontend'), cfg.frontend, t('cfg.frontend_desc', 'Has web UI (shows in Apps)')));

  if (windows) form.appendChild(buildWindowsToggle(windows.allow_multiple === true));

  const paramsSection = document.createElement('div');
  paramsSection.className = 'cfg-params-section';

  const paramsHeader = document.createElement('div');
  paramsHeader.className = 'cfg-params-header';
  paramsHeader.innerHTML = `<span class="cfg-section-label">${t('cfg.parameters', 'Parameters')}</span>`;
  paramsSection.appendChild(paramsHeader);

  const paramsBody = document.createElement('div');
  paramsBody.id = 'cfg-params-root';
  paramsBody.appendChild(buildObjectNode(cfg.parameters || {}, true));
  paramsSection.appendChild(paramsBody);

  form.appendChild(paramsSection);
  return form;
}

function buildGroupField(groups, selected) {
  const row = document.createElement('div');
  row.className = 'cfg-field';
  const label = document.createElement('label');
  label.className = 'cfg-field-label';
  label.htmlFor = 'cfg-group';
  label.textContent = t('cfg.group', 'Group');
  const select = document.createElement('select');
  select.className = 'cfg-input';
  select.id = 'cfg-group';
  groups.forEach(group => {
    const option = document.createElement('option');
    option.value = group.id;
    option.textContent = moduleGroupTitle(group);
    option.selected = group.id === selected;
    select.appendChild(option);
  });
  const description = document.createElement('span');
  description.className = 'cfg-field-desc';
  description.textContent = t('cfg.group_desc', 'Presentation group. It does not change the semantic type stored in the package.');
  row.append(label, select, description);
  return row;
}

function moduleGroupTitle(group) {
  if (group.system && ['apps', 'tools', 'skills'].includes(group.id)) {
    return t(`groups.${group.id}`, group.title);
  }
  return group.title || formatName(group.id);
}

function moduleTypeTitle(type) {
  const normalized = ['app', 'tool', 'skill'].includes(type) ? type : 'app';
  return t(`types.${normalized}`, normalized[0].toUpperCase() + normalized.slice(1));
}

function buildField(id, label, value, type, placeholder) {
  const row = document.createElement('div');
  row.className = 'cfg-field';
  row.innerHTML = `
    <label class="cfg-field-label" for="cfg-${id}">${label}</label>
    <input type="${type}" class="cfg-input" id="cfg-${id}" value="${esc(String(value))}" placeholder="${placeholder}">
  `;
  return row;
}

function buildToggle(id, label, checked, desc) {
  const row = document.createElement('div');
  row.className = 'cfg-toggle-row';
  row.innerHTML = `
    <div class="cfg-toggle-info">
      <span class="cfg-field-label">${label}</span>
      <span class="cfg-field-desc">${desc}</span>
    </div>
    <input type="checkbox" id="cfg-${id}" ${checked ? 'checked' : ''}>
  `;
  return row;
}

// Several windows may then hold the module's frames at once, each with its own
// authenticated session; only the single-owner rule is lifted.
function buildWindowsToggle(checked) {
  const row = document.createElement('div');
  row.className = 'cfg-toggle-row';
  const info = document.createElement('div');
  info.className = 'cfg-toggle-info';
  const label = document.createElement('label');
  label.className = 'cfg-field-label';
  label.htmlFor = 'cfg-multiple-windows';
  bindText(label, tr => tr('cfg.multiple_windows', 'Allow multiple windows'));
  const description = document.createElement('span');
  description.className = 'cfg-field-desc';
  description.id = 'cfg-multiple-windows-desc';
  bindText(description, tr => tr('cfg.multiple_windows_desc',
    'Several windows can run this module at the same time. When off, the window that opened it last takes control and the others freeze.'));
  info.append(label, description);
  const input = document.createElement('input');
  input.type = 'checkbox';
  input.id = 'cfg-multiple-windows';
  input.checked = checked;
  input.dataset.initial = String(checked);
  input.setAttribute('aria-describedby', description.id);
  row.append(info, input);
  return row;
}

function buildLaunchSection(label, description, content) {
  const section = document.createElement('div');
  section.className = 'cfg-launch-section';

  const header = document.createElement('div');
  header.className = 'cfg-launch-header';
  const title = document.createElement('span');
  title.className = 'cfg-section-label';
  title.textContent = label;
  const hint = document.createElement('span');
  hint.className = 'cfg-field-desc';
  hint.textContent = description;
  header.append(title, hint);
  section.append(header, content);
  return section;
}

function buildArgsEditor(args) {
  const editor = document.createElement('div');
  editor.className = 'cfg-launch-editor cfg-args-editor';
  const rows = document.createElement('div');
  rows.className = 'cfg-launch-rows';
  args.forEach(arg => rows.appendChild(buildArgumentRow(arg)));
  editor.append(rows, buildLaunchAddButton(t('cfg.add_argument', 'Add argument'), () => rows.appendChild(buildArgumentRow(''))));
  return editor;
}

function buildArgumentRow(value) {
  const row = document.createElement('div');
  row.className = 'cfg-launch-row cfg-argument-row';
  const input = document.createElement('input');
  input.type = 'text';
  input.className = 'cfg-input cfg-argument-value';
  input.value = String(value ?? '');
  input.placeholder = t('cfg.argument_ph', 'argument');
  row.append(input, buildLaunchRemoveButton(() => row.remove()));
  return row;
}

function buildEnvironmentEditor(values) {
  const editor = document.createElement('div');
  editor.className = 'cfg-launch-editor cfg-env-editor';
  const rows = document.createElement('div');
  rows.className = 'cfg-launch-rows';
  Object.entries(values).sort(([a], [b]) => a.localeCompare(b)).forEach(([key, value]) => {
    rows.appendChild(buildEnvironmentRow(key, value));
  });
  editor.append(rows, buildLaunchAddButton(t('cfg.add_variable', 'Add variable'), () => rows.appendChild(buildEnvironmentRow('', ''))));
  return editor;
}

function buildEnvironmentRow(key, value) {
  const row = document.createElement('div');
  row.className = 'cfg-launch-row cfg-environment-row';
  const keyInput = document.createElement('input');
  keyInput.type = 'text';
  keyInput.className = 'cfg-input cfg-environment-key';
  keyInput.value = String(key ?? '');
  keyInput.placeholder = 'VARIABLE_NAME';
  const valueInput = document.createElement('input');
  valueInput.type = 'text';
  valueInput.className = 'cfg-input cfg-environment-value';
  valueInput.value = String(value ?? '');
  valueInput.placeholder = t('cfg.value_ph', 'value');
  row.append(keyInput, valueInput, buildLaunchRemoveButton(() => row.remove()));
  return row;
}

function buildSecretEnvironmentEditor(keys, form) {
  const editor = document.createElement('div');
  editor.className = 'cfg-launch-editor cfg-secret-editor';
  const rows = document.createElement('div');
  rows.className = 'cfg-launch-rows';
  [...keys].sort().forEach(key => rows.appendChild(buildSecretEnvironmentRow(key, true, form)));
  editor.append(rows, buildLaunchAddButton(t('cfg.add_secret', 'Add secret'), () => rows.appendChild(buildSecretEnvironmentRow('', false, form))));
  return editor;
}

function buildSecretEnvironmentRow(key, existing, form) {
  const row = document.createElement('div');
  row.className = 'cfg-launch-row cfg-secret-row';
  row.dataset.existingKey = existing ? key : '';

  const keyInput = document.createElement('input');
  keyInput.type = 'text';
  keyInput.className = 'cfg-input cfg-secret-key';
  keyInput.value = key;
  keyInput.placeholder = 'SECRET_NAME';
  keyInput.readOnly = existing;

  const valueInput = document.createElement('input');
  valueInput.type = 'password';
  valueInput.className = 'cfg-input cfg-secret-value';
  valueInput.autocomplete = 'new-password';
  valueInput.placeholder = existing ? t('cfg.secret_stored_ph', 'Stored — enter to replace') : t('cfg.secret_value_ph', 'secret value');

  row.append(keyInput, valueInput, buildLaunchRemoveButton(() => {
    if (existing) form._deletedSecretKeys.add(key);
    row.remove();
  }));
  return row;
}

function buildLaunchAddButton(label, onClick) {
  const wrap = document.createElement('div');
  wrap.className = 'cfg-add-row';
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'btn btn--sm cfg-btn-add';
  button.textContent = label;
  button.addEventListener('click', onClick);
  wrap.appendChild(button);
  return wrap;
}

function buildLaunchRemoveButton(onClick) {
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'btn btn--sm btn--danger cfg-btn-tiny cfg-launch-remove';
  button.title = t('cfg.remove', 'Remove');
  button.innerHTML = '&times;';
  button.addEventListener('click', onClick);
  return button;
}

function buildObjectNode(obj, isRoot) {
  const wrap = document.createElement('div');
  wrap.className = isRoot ? 'cfg-node-root cfg-object' : 'cfg-object';
  wrap.dataset.type = 'object';

  for (const [key, val] of Object.entries(obj)) {
    wrap.appendChild(buildEntry(key, val));
  }

  const addRow = document.createElement('div');
  addRow.className = 'cfg-add-row';
  addRow.innerHTML = `<button class="btn btn--sm cfg-btn-add" title="${t('cfg.add_field', 'Add field')}">
    <svg viewBox="0 0 24 24" fill="currentColor" width="12" height="12"><path d="M19 13h-6v6h-2v-6H5v-2h6V5h2v6h6v2z"/></svg>
    ${t('cfg.add_field', 'Add field')}
  </button>`;
  addRow.querySelector('.cfg-btn-add').addEventListener('click', () => {
    const key = promptKey(wrap);
    if (key === null) return;
    wrap.insertBefore(buildEntry(key, ''), addRow);
  });
  wrap.appendChild(addRow);
  return wrap;
}

function buildArrayNode(arr) {
  const wrap = document.createElement('div');
  wrap.className = 'cfg-array';
  wrap.dataset.type = 'array';

  arr.forEach((item, idx) => {
    wrap.appendChild(buildArrayItem(item, idx));
  });

  const addRow = document.createElement('div');
  addRow.className = 'cfg-add-row';
  addRow.innerHTML = `<button class="btn btn--sm cfg-btn-add" title="${t('cfg.add_item', 'Add item')}">
    <svg viewBox="0 0 24 24" fill="currentColor" width="12" height="12"><path d="M19 13h-6v6h-2v-6H5v-2h6V5h2v6h6v2z"/></svg>
    ${t('cfg.add_item', 'Add item')}
  </button>`;
  addRow.querySelector('.cfg-btn-add').addEventListener('click', () => {
    const items = wrap.querySelectorAll(':scope > .cfg-array-item');
    wrap.insertBefore(buildArrayItem('', items.length), addRow);
  });
  wrap.appendChild(addRow);
  return wrap;
}

function buildEntry(key, value) {
  const row = document.createElement('div');
  row.className = 'cfg-entry';
  row.dataset.key = key;

  const header = document.createElement('div');
  header.className = 'cfg-entry-header';

  const keyEl = document.createElement('span');
  keyEl.className = 'cfg-key';
  keyEl.textContent = key;
  header.appendChild(keyEl);

  const typeBadge = document.createElement('span');
  typeBadge.className = 'cfg-type-badge';
  typeBadge.textContent = getValueType(value);
  header.appendChild(typeBadge);

  const actions = document.createElement('div');
  actions.className = 'cfg-entry-actions';

  if (!isComplex(value)) {
    addConvertButtons(actions, row, typeBadge);
  }

  const removeBtn = document.createElement('button');
  removeBtn.className = 'btn btn--sm btn--danger cfg-btn-tiny';
  removeBtn.title = t('cfg.remove', 'Remove');
  removeBtn.innerHTML = '&times;';
  removeBtn.addEventListener('click', () => row.remove());
  actions.appendChild(removeBtn);

  header.appendChild(actions);
  row.appendChild(header);
  row.appendChild(buildValueNode(value));
  return row;
}

function buildArrayItem(value, idx) {
  const row = document.createElement('div');
  row.className = 'cfg-array-item';

  const header = document.createElement('div');
  header.className = 'cfg-entry-header';

  const idxEl = document.createElement('span');
  idxEl.className = 'cfg-key cfg-key--index';
  idxEl.textContent = `[${idx}]`;
  header.appendChild(idxEl);

  const typeBadge = document.createElement('span');
  typeBadge.className = 'cfg-type-badge';
  typeBadge.textContent = getValueType(value);
  header.appendChild(typeBadge);

  const actions = document.createElement('div');
  actions.className = 'cfg-entry-actions';

  if (!isComplex(value)) {
    addConvertButtons(actions, row, typeBadge);
  }

  const removeBtn = document.createElement('button');
  removeBtn.className = 'btn btn--sm btn--danger cfg-btn-tiny';
  removeBtn.title = t('cfg.remove', 'Remove');
  removeBtn.innerHTML = '&times;';
  removeBtn.addEventListener('click', () => row.remove());
  actions.appendChild(removeBtn);

  header.appendChild(actions);
  row.appendChild(header);
  row.appendChild(buildValueNode(value));
  return row;
}

function buildValueNode(value) {
  if (Array.isArray(value)) return buildArrayNode(value);
  if (typeof value === 'object' && value !== null) return buildObjectNode(value, false);

  const wrap = document.createElement('div');
  wrap.className = 'cfg-value-wrap';
  const input = document.createElement('input');
  input.type = 'text';
  input.className = 'cfg-input';
  const initialText = value === null || value === undefined ? '' : String(value);
  input.value = initialText;
  input._cfgOriginalValue = value;
  input._cfgOriginalText = initialText;
  input._cfgOriginalType = value === null || value === undefined ? 'null' : typeof value;
  input.placeholder = t('cfg.value_ph', 'value');
  wrap.appendChild(input);
  return wrap;
}

function addConvertButtons(container, row, typeBadge) {
  const toObjBtn = document.createElement('button');
  toObjBtn.className = 'btn btn--sm cfg-btn-tiny';
  toObjBtn.title = t('cfg.to_object', 'Convert to object (sub-items)');
  toObjBtn.textContent = '{ }';
  toObjBtn.addEventListener('click', () => {
    row.querySelector('.cfg-value-wrap')?.remove();
    row.querySelector('.cfg-object')?.remove();
    row.querySelector('.cfg-array')?.remove();
    typeBadge.textContent = 'object';
    row.appendChild(buildObjectNode({}, false));
  });
  container.appendChild(toObjBtn);

  const toArrBtn = document.createElement('button');
  toArrBtn.className = 'btn btn--sm cfg-btn-tiny';
  toArrBtn.title = t('cfg.to_array', 'Convert to array');
  toArrBtn.textContent = '[ ]';
  toArrBtn.addEventListener('click', () => {
    row.querySelector('.cfg-value-wrap')?.remove();
    row.querySelector('.cfg-object')?.remove();
    row.querySelector('.cfg-array')?.remove();
    typeBadge.textContent = 'array';
    row.appendChild(buildArrayNode([]));
  });
  container.appendChild(toArrBtn);
}

function collectConfig(container) {
  const command   = container.querySelector('#cfg-command')?.value || '';
  const workdir   = container.querySelector('#cfg-workdir')?.value || '';
  const version   = container.querySelector('#cfg-version')?.value || '';
  const autostart = container.querySelector('#cfg-autostart')?.checked || false;
  const frontend  = container.querySelector('#cfg-frontend')?.checked || false;
  const args      = collectArguments(container);
  const env       = collectEnvironment(container);
  const secretEnv = collectSecretEnvironment(container);

  const paramsRoot = container.querySelector('#cfg-params-root .cfg-node-root');
  const parameters = paramsRoot ? collectObject(paramsRoot) : {};

  const config = { command, args, env, workdir, version, autostart, frontend, parameters };
  if (Object.keys(secretEnv).length > 0) config.secret_env = secretEnv;
  return config;
}

function collectArguments(container) {
  return [...container.querySelectorAll('.cfg-argument-row .cfg-argument-value')]
    .map(input => input.value);
}

function collectEnvironment(container) {
  const result = {};
  const names = new Set();
  container.querySelectorAll('.cfg-environment-row').forEach(row => {
    const key = row.querySelector('.cfg-environment-key')?.value.trim() || '';
    if (!key) return;
    const canonical = key.toUpperCase();
    if (canonical === 'PORT') throw new Error(t('cfg.err_port', 'PORT is managed by Dexus'));
    if (names.has(canonical)) throw new Error(`${t('cfg.err_duplicated', 'Duplicated variable:')} "${key}"`);
    names.add(canonical);
    result[key] = row.querySelector('.cfg-environment-value')?.value || '';
  });
  return result;
}

function collectSecretEnvironment(container) {
  const form = container.querySelector('.cfg-form');
  const result = {};
  const names = new Set();
  for (const key of form?._deletedSecretKeys || []) result[key] = null;

  container.querySelectorAll('.cfg-secret-row').forEach(row => {
    const key = row.querySelector('.cfg-secret-key')?.value.trim() || '';
    const value = row.querySelector('.cfg-secret-value')?.value || '';
    const existingKey = row.dataset.existingKey || '';
    if (!key) return;
    const canonical = key.toUpperCase();
    if (canonical === 'PORT') throw new Error(t('cfg.err_port', 'PORT is managed by Dexus'));
    if (names.has(canonical)) throw new Error(`${t('cfg.err_duplicated', 'Duplicated variable:')} "${key}"`);
    names.add(canonical);
    if (existingKey) {
      if (value !== '') result[key] = value;
      return;
    }
    if (value === '') throw new Error(`${t('cfg.err_secret_value', 'Enter a value for new secret')} "${key}"`);
    result[key] = value;
  });

  const visibleNames = new Set(Object.keys(collectEnvironment(container)).map(key => key.toUpperCase()));
  for (const row of container.querySelectorAll('.cfg-secret-row')) {
    const key = row.querySelector('.cfg-secret-key')?.value.trim() || '';
    if (key && visibleNames.has(key.toUpperCase())) {
      throw new Error(`"${key}" — ${t('cfg.err_both', 'a variable cannot be both visible and secret')}`);
    }
  }
  return result;
}

function collectObject(el) {
  const result = {};
  el.querySelectorAll(':scope > .cfg-entry').forEach(entry => {
    const key = entry.dataset.key;
    if (!key) return;
    result[key] = collectValue(entry);
  });
  return result;
}

function collectArray(el) {
  const result = [];
  el.querySelectorAll(':scope > .cfg-array-item').forEach(item => {
    result.push(collectValue(item));
  });
  return result;
}

function collectValue(el) {
  const obj = el.querySelector(':scope > .cfg-object');
  if (obj) return collectObject(obj);
  const arr = el.querySelector(':scope > .cfg-array');
  if (arr) return collectArray(arr);
  const input = el.querySelector(':scope > .cfg-value-wrap > .cfg-input');
  if (input) {
    if (Object.hasOwn(input, '_cfgOriginalType')) {
      if (input.value === input._cfgOriginalText) return input._cfgOriginalValue;
      if (input._cfgOriginalType === 'string') return input.value;
      if (input._cfgOriginalType === 'number') {
        const num = Number(input.value);
        return input.value.trim() !== '' && Number.isFinite(num) ? num : input.value;
      }
      if (input._cfgOriginalType === 'boolean') {
        if (input.value === 'true') return true;
        if (input.value === 'false') return false;
      }
    }
    return parseScalar(input.value);
  }
  return null;
}

function parseScalar(str) {
  if (str === '') return '';
  if (str === 'true') return true;
  if (str === 'false') return false;
  if (str === 'null') return null;
  const num = Number(str);
  if (!isNaN(num) && str.trim() !== '') return num;
  return str;
}

function promptKey(container) {
  const existing = new Set();
  container.querySelectorAll(':scope > .cfg-entry').forEach(e => existing.add(e.dataset.key));
  let key = prompt(t('cfg.field_name', 'Field name:'));
  if (key === null || key.trim() === '') return null;
  key = key.trim();
  if (existing.has(key)) {
    showToast(`${t('cfg.field_exists', 'Field already exists:')} "${key}"`, 'warning');
    return null;
  }
  return key;
}

function isComplex(val) {
  return val !== null && typeof val === 'object';
}

function getValueType(val) {
  if (val === null || val === undefined) return 'null';
  if (Array.isArray(val)) return 'array';
  return typeof val;
}
