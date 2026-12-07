import { createSelectPicker } from './select-picker.js';

// Both composers consume the same read-only capability contract. An adapter's
// HTTP enum alone is not evidence that the selected model supports effort.
const effortOptions = values => {
  const seen = new Set();
  return (Array.isArray(values) ? values : []).filter(value => {
    if (!value || typeof value.id !== 'string' || !/^[a-z][a-z0-9_-]{0,31}$/.test(value.id) || seen.has(value.id)) return false;
    seen.add(value.id); return true;
  }).map(value => ({id: value.id, description: String(value.description || '')}));
};

export function conversationModelDetailsURL(provider, model = '') {
  return `/api/v1/agent/providers/${encodeURIComponent(provider)}/models?details=1&model=${encodeURIComponent(model)}`;
}

export function resolveConversationEffort(catalog, model = '') {
  const unknown = {options: [], source: 'unknown', known: false, supported: false, error: ''};
  if (!catalog) return unknown;
  const details = Array.isArray(catalog.model_details) ? catalog.model_details : [];
  const defaults = model ? [] : details.filter(item => item?.default === true);
  const detail = details.find(item => item?.id === model) || (!model && defaults.length === 1 ? defaults[0] : null);
  if (detail?.supports_effort === false) return {...unknown, source: 'model', known: true};
  if (detail && Array.isArray(detail.supported_efforts)) {
    const options = effortOptions(detail.supported_efforts);
    return {...unknown, source: 'model', known: true, supported: options.length > 0, options};
  }
  const metadata = catalog.effort;
  if (!metadata) return unknown;
  // selected_model binds the exact requested alias (including a blank native
  // default); metadata.model may identify the resolved native model instead.
  // An agent-wide enum is not evidence for any individual model.
  const bound = metadata.model === model || catalog.selected_model === model;
  if (!bound) return unknown;
  const known = ['model', 'documented', 'unsupported'].includes(metadata.source);
  const options = known && metadata.source !== 'unsupported' ? effortOptions(metadata.options) : [];
  return {options, source: metadata.source || 'unknown', known, supported: options.length > 0, error: String(metadata.error || '')};
}

export function createEffortSelect({parent, id, name = 'effort', t, labelKey = 'agent.effort', defaultKey = 'agent.effort_default', onChange = () => {}}) {
  const element = document.createElement('label'); element.className = 'agent-effort-control';
  const caption = document.createElement('span'); caption.className = 'agent-effort-label';
  const select = document.createElement('select'); select.id = id; select.name = name;
  element.appendChild(caption); element.appendChild(select); parent?.appendChild(element);
  const picker = createSelectPicker(select);
  element.htmlFor = picker.button.id;
  let state = {catalog: null, model: '', value: '', disabled: false, allowDefault: true, defaultKey}, disposed = false, available = false;
  const option = (value, label, description = '', unavailable = false) => {
    const node = document.createElement('option'); node.value = value; node.textContent = label; node.title = description; node.disabled = unavailable; select.appendChild(node);
  };
  function render() {
    if (disposed) return;
    const capability = resolveConversationEffort(state.catalog, state.model);
    const choices = capability.error ? [] : capability.options;
    const invalid = !!state.value && !choices.some(item => item.id === state.value);
    available = choices.length > 0 || invalid || state.allowDefault && (!capability.known || !!capability.error);
    caption.textContent = t(labelKey, 'Effort'); select.setAttribute('aria-label', caption.textContent);
    const defaultLabel = t(state.defaultKey, 'default');
    select.innerHTML = ''; option('', ['agent.effort_default', 'agent.schedule_inherit_effort'].includes(state.defaultKey)
      ? defaultLabel.toLocaleLowerCase() : defaultLabel);
    for (const value of choices) option(value.id, value.id, value.description);
    if (invalid) option(state.value, state.value, '', true);
    select.value = state.value;
    // Unknown facts cannot authorize a non-default value. Keep the default
    // escape visible, especially for a saved value that admission will reject.
    // Reading capabilities alone must not rewrite an explicit saved choice.
    select.disabled = state.disabled || !available;
    element.classList.toggle('hidden', !available);
    element.dataset.source = capability.source;
    picker.sync();
  }
  const changed = () => {
    if (disposed) return;
    const value = select.value;
    const capability = resolveConversationEffort(state.catalog, state.model);
    if (select.disabled || value && (capability.error || !capability.options.some(item => item.id === value))) {
      select.value = state.value; picker.sync(); return;
    }
    if (value === state.value) return;
    state.value = value; render(); onChange(state.value);
  };
  select.addEventListener('change', changed); render();
  return {element, select, getValue: () => state.value,
    update(value) {
      const next = {...state, ...value}; next.value = String(next.value || '');
      const changed = next.catalog !== state.catalog || next.model !== state.model || next.value !== state.value || next.defaultKey !== state.defaultKey || next.allowDefault !== state.allowDefault;
      const disableChanged = next.disabled !== state.disabled; state = next;
      if (changed) render();
      else if (disableChanged && !disposed) { select.disabled = state.disabled || !available; picker.sync(); }
    },
    refreshLabels: render,
    close: picker.close,
    dispose() { disposed = true; select.removeEventListener('change', changed); picker.dispose(); },
  };
}
