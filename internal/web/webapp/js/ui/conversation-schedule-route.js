import { conversationModelChoices, conversationProviderGroups } from './conversation-providers.js';
import { conversationModelDetailsURL, createEffortSelect } from './conversation-effort.js';
import { createSelectPicker } from './select-picker.js';

// Schedule overrides are an independent draft. Discovery has no native load,
// generation, composer preference or localStorage side effects.
export function createScheduleRoute({parent, api, t, inherit = () => ({}), idPrefix = 'agentSchedule', allowInheritance = true, onError = () => {}, onChange = () => {}}) {
  const controls = {}, labels = {}, pickers = {};
  for (const field of ['provider', 'model']) {
    const label = document.createElement('label'); label.className = 'agent-schedule-field';
    const caption = document.createElement('span'); labels[field] = caption;
    const select = document.createElement('select'); select.id = `${idPrefix}_${field}`; select.name = field; controls[field] = select;
    label.appendChild(caption); label.appendChild(select); parent.appendChild(label);
    pickers[field] = createSelectPicker(select); label.htmlFor = pickers[field].button.id;
  }
  let route = {provider: '', model: '', effort: ''}, inherited = {}, state = null, catalog = null;
  let disposed = false, disabled = false, active = false, revision = 0, stateRequest = null, searchTimer = 0;
  let providerMarkup = '', modelMarkup = '';
  const removers = [];
  const effort = createEffortSelect({parent, id: `${idPrefix}_effort`, t, labelKey: allowInheritance ? 'agent.schedule_effort' : 'agent.effort', defaultKey: 'agent.schedule_inherit_effort',
    onChange(value) { route.effort = value; notify(); }});
  const getSelection = () => ({...route});
  // Match the host scheduler: changing provider clears inherited model/effort;
  // changing model clears inherited effort. Empty overrides stay empty in PUT.
  const effective = () => {
    const provider = route.provider || (allowInheritance ? inherited.provider || '' : '');
    const sameProvider = allowInheritance && !!provider && provider === inherited.provider;
    const model = route.model || (sameProvider ? inherited.model || '' : '');
    return {provider, model, inheritModel: sameProvider,
      inheritEffort: sameProvider && model === (inherited.model || '')};
  };
  const readInheritance = () => {
    if (!allowInheritance) return {};
    const value = inherit() || {};
    return {provider: String(value.provider || ''), model: String(value.model || ''), effort: String(value.effort || '')};
  };
  const notify = () => { if (!disposed) onChange(getSelection()); };
  const option = (parent, value, text) => {
    const node = document.createElement('option'); node.value = value; node.textContent = text; parent.appendChild(node); return node;
  };
  const add = (node, event, handler) => { node.addEventListener(event, handler); removers.push(() => node.removeEventListener(event, handler)); };
  function render() {
    if (disposed) return;
    const resolved = effective();
    labels.provider.textContent = t(allowInheritance ? 'agent.schedule_provider' : 'agent.provider', 'Provider');
    labels.model.textContent = t(allowInheritance ? 'agent.schedule_model' : 'agent.model', 'Model');
    for (const field of ['provider', 'model']) controls[field].setAttribute('aria-label', labels[field].textContent);
    const groups = conversationProviderGroups(state, t);
    const entries = groups.flatMap(group => group.entries);
    for (const group of groups) group.entries = group.entries.filter(entry => !entry.hidden || entry.id === route.provider);
    const unavailable = route.provider && !entries.some(entry => entry.id === route.provider) ? route.provider : '';
    const inheritProvider = allowInheritance ? t('agent.schedule_inherit_provider', 'Same as agent') : t('agent.schedule_choose_provider', 'Choose a provider');
    const providerKey = JSON.stringify([inheritProvider, unavailable, groups.map(group => [group.label, group.entries.map(entry => [entry.id, entry.shortLabel || entry.label, entry.unavailable])])]);
    if (providerKey !== providerMarkup) {
      providerMarkup = providerKey; controls.provider.innerHTML = ''; option(controls.provider, '', inheritProvider);
      for (const group of groups.filter(group => group.entries.length)) {
        const node = document.createElement('optgroup'); node.label = group.label;
        for (const entry of group.entries) option(node, entry.id, entry.shortLabel || entry.label).disabled = !!entry.unavailable && entry.id !== route.provider;
        controls.provider.appendChild(node);
      }
      if (unavailable) {
        const node = document.createElement('optgroup'); node.label = t('agent.providers_unavailable', 'Providers unavailable');
        option(node, unavailable, unavailable).disabled = true; controls.provider.appendChild(node);
      }
    }
    controls.provider.value = route.provider; controls.provider.disabled = disabled;
    controls.provider.setAttribute('aria-required', String(!allowInheritance));
    const models = conversationModelChoices(resolved.provider, catalog, route.model, t);
    const inheritModel = resolved.inheritModel ? inheritProvider : t('agent.schedule_inherit_model', 'default');
    const modelKey = JSON.stringify([inheritModel, models]);
    if (modelKey !== modelMarkup) {
      modelMarkup = modelKey; controls.model.innerHTML = ''; option(controls.model, '', inheritModel);
      for (const model of models) option(controls.model, model.value, model.label);
    }
    controls.model.value = route.model; controls.model.disabled = disabled || !resolved.provider && !route.model;
    const effortProvider = entries.find(entry => entry.id === resolved.provider);
    effort.update({catalog, model: resolved.model, value: route.effort, disabled, allowDefault: !!effortProvider?.models,
      defaultKey: resolved.inheritEffort ? 'agent.schedule_inherit_provider' : allowInheritance ? 'agent.schedule_inherit_effort' : 'agent.schedule_inherit_model'});
    for (const picker of Object.values(pickers)) picker.sync();
  }
  // The host may still be looking for agents and local servers, or checking those it knows.
  function followSearch() {
    clearTimeout(searchTimer);
    if (!state?.scanning && !state?.checking) return;
    searchTimer = setTimeout(async () => {
      const known = state;
      const next = await api('GET', '/api/v1/agent/providers').catch(() => known);
      if (disposed || state !== known) return;
      const found = value => JSON.stringify([value.local, value.cli, !!value.scanning]);
      state = {...next}; followSearch();
      if (state.scanning) render(); else if (found(state) !== found(known)) void discover();
    }, 1000);
  }
  async function discover() {
    const epoch = ++revision;
    const resolved = effective();
    catalog = null; render();
    try {
      if (!state) {
        if (!stateRequest) {
          const request = api('GET', '/api/v1/agent/providers').finally(() => { if (stateRequest === request) stateRequest = null; });
          stateRequest = request;
        }
        const next = await stateRequest;
        if (disposed || epoch !== revision) return getSelection();
        state = next; render(); followSearch();
      }
      if (resolved.provider) {
        const entry = conversationProviderGroups(state, t).flatMap(group => group.entries).find(entry => entry.id === resolved.provider);
        if (entry?.builtin) catalog = {models: [], selected_model: resolved.model, effort: {source: 'unsupported', options: []}};
        else if (entry?.models) {
          const response = await api('GET', conversationModelDetailsURL(resolved.provider, resolved.model));
          if (disposed || epoch !== revision) return getSelection();
          catalog = response;
        }
      }
    } catch (error) { if (!disposed && epoch === revision) onError(error instanceof Error ? error : new Error(String(error))); }
    if (!disposed && epoch === revision) render();
    return getSelection();
  }
  add(controls.provider, 'change', () => {
    if (disabled || disposed || controls.provider.disabled) return;
    route = {provider: controls.provider.value, model: '', effort: ''}; notify(); void discover();
  });
  add(controls.model, 'change', () => {
    if (disabled || disposed || controls.model.disabled) return;
    route.model = controls.model.value; route.effort = ''; notify(); void discover();
  });
  const refreshLabels = () => { render(); effort.refreshLabels(); };
  add(document, 'mdx:lang-changed', refreshLabels);
  render();
  return {
    getSelection,
    setSelection(value = {}) {
      if (disposed) return Promise.resolve(getSelection());
      active = true; inherited = readInheritance();
      route = {provider: String(value.provider || ''), model: String(value.model || ''), effort: String(value.effort || '')};
      return discover();
    },
    setDisabled(value) {
      if (disabled === !!value || disposed) return;
      disabled = !!value; controls.provider.disabled = disabled; controls.model.disabled = disabled || !effective().provider && !route.model;
      effort.update({disabled});
      for (const picker of Object.values(pickers)) picker.sync();
    },
    refreshInheritance() {
      if (!allowInheritance || !active || disposed) return Promise.resolve(getSelection());
      const next = readInheritance();
      if (next.provider === inherited.provider && next.model === inherited.model && next.effort === inherited.effort) return Promise.resolve(getSelection());
      const before = effective(); inherited = next; const after = effective();
      if (before.provider !== after.provider || before.model !== after.model) return discover();
      render(); return Promise.resolve(getSelection());
    },
    reset() { ++revision; stateRequest = null; state = null; clearTimeout(searchTimer); active = false; inherited = {}; route = {provider: '', model: '', effort: ''}; catalog = null; for (const picker of Object.values(pickers)) picker.close(); effort.close(); render(); },
    refreshLabels,
    dispose() { disposed = true; ++revision; stateRequest = null; clearTimeout(searchTimer); removers.forEach(remove => remove()); effort.dispose(); for (const picker of Object.values(pickers)) picker.dispose(); },
  };
}
