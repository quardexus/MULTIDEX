import {developmentTarget} from './development-targets.js';
// STK project choices are host-owned, revisioned data. A saved tool receipt is
// presentation evidence, never permission to launch a build or infer an answer.
const projectCardTools = new Set(['projects.plan', 'projects.configure', 'projects.status']);
const projectChoiceKeys = {profile_id: 'stack', targets: 'targets', environment_id: 'environment'};
const desktopTargets = ['darwin-amd64', 'darwin-arm64', 'linux-amd64', 'linux-arm64', 'windows-amd64', 'windows-arm64'];
const isProjectPlan = value => value && ['input_required', 'ready'].includes(value.state) && typeof value.plan_ref === 'string' && /^plan-[a-f0-9]{64}$/.test(value.plan_ref) && Number.isSafeInteger(value.revision) && value.revision > 0 && value.spec?.id === value.plan_ref && value.spec.revision === value.revision && Array.isArray(value.choices) && value.choices.every(choice => typeof choice.id === 'string' && Array.isArray(choice.options) && choice.options.every(option => typeof option.id === 'string' && typeof option.title === 'string'));

function collectSmartProfiles(value) {
  const seen = new Set();
  const list = [];
  const push = opt => {
    if (!opt || typeof opt.id !== 'string' || !opt.id || seen.has(opt.id)) return;
    seen.add(opt.id);
    list.push(opt);
  };
  const profileChoice = value.choices?.find(c => c.id === 'profile_id');
  if (profileChoice) for (const opt of profileChoice.options) push(opt);
  if (value.primary_option) push(value.primary_option);
  if (Array.isArray(value.alternative_profiles)) for (const opt of value.alternative_profiles) push(opt);
  return list;
}

function isSmartRecommendation(value) {
  return value && ['input_required', 'ready'].includes(value.state) && value.recommendation && typeof value.recommendation.mode === 'string' && collectSmartProfiles(value).length > 0;
}

function profileProviderID(opt) {
  if (typeof opt?.provider_id === 'string' && opt.provider_id) return opt.provider_id;
  if (typeof opt?.id === 'string' && opt.id.includes('/')) return opt.id.split('/')[0];
  return opt?.id || '';
}

function profileProviderName(opt) {
  if (typeof opt?.provider_name === 'string' && opt.provider_name.trim()) return opt.provider_name.trim();
  return String(opt?.title || opt?.id || '').trim();
}

function profileVariantLabel(opt, providerName) {
  if (typeof opt?.variant === 'string' && opt.variant.trim()) return opt.variant.trim();
  const title = String(opt?.title || '').trim();
  const pName = String(providerName || '').trim();
  if (pName && title.startsWith(pName)) {
    const trimmed = title.slice(pName.length).replace(/^[\s·\-—:/]+/, '').trim();
    if (trimmed) return trimmed;
  }
  if (title && title !== pName) return title;
  if (typeof opt?.id === 'string' && opt.id.includes('/')) return opt.id.split('/').slice(1).join('/');
  return title || opt?.id || '';
}

function formatProfileDisplayTitle(opt) {
  if (!opt) return '';
  const pName = profileProviderName(opt);
  const variant = typeof opt.variant === 'string' ? opt.variant.trim() : '';
  if (variant && pName && !pName.includes(variant)) return `${pName} · ${variant}`;
  return opt.title || pName || opt.id || '';
}

function groupProfileOptions(profiles, primaryID = '') {
  const byProvider = new Map();
  const groups = [];
  for (const opt of profiles) {
    const providerID = profileProviderID(opt);
    let group = byProvider.get(providerID);
    if (!group) {
      group = {
        providerID,
        providerName: profileProviderName(opt),
        profiles: [],
        recommended: false,
        anyReady: false,
        appsCount: 0,
        usageCount: 0,
      };
      byProvider.set(providerID, group);
      groups.push(group);
    }
    if (!group.providerName && opt.provider_name) group.providerName = String(opt.provider_name).trim();
    group.profiles.push(opt);
    if (opt.recommended || (primaryID && opt.id === primaryID)) group.recommended = true;
    if (opt.ready !== false) group.anyReady = true;
    group.appsCount = Math.max(group.appsCount, Number(opt.apps_count) || 0);
    group.usageCount += Number(opt.usage_count) || 0;
  }
  for (const group of groups) {
    group.multi = group.profiles.length > 1;
    if (group.multi && !group.profiles[0].provider_name) {
      const firstTitle = String(group.profiles[0].title || '');
      const sep = firstTitle.indexOf(' · ');
      if (sep > 0) {
        const prefix = firstTitle.slice(0, sep);
        if (group.profiles.every(p => p.title === prefix || String(p.title || '').startsWith(`${prefix} · `))) {
          group.providerName = prefix;
        }
      }
    }
    group.primary =
      group.profiles.find(p => (p.recommended || (primaryID && p.id === primaryID)) && p.ready !== false) ||
      group.profiles.find(p => primaryID && p.id === primaryID) ||
      group.profiles.find(p => p.recommended) ||
      group.profiles.find(p => p.ready !== false) ||
      group.profiles[0];
    group.statusOption =
      (group.anyReady && group.primary?.ready === false
        ? group.profiles.find(p => p.ready !== false)
        : null) || group.primary;
  }
  return groups;
}

function hasNativeTargets(targets) {
  return targets.some(id => typeof id === 'string' && !id.startsWith('docker-'));
}

function nativeTargetsOf(opt) {
  return (Array.isArray(opt?.targets) ? opt.targets : []).filter(id => typeof id === 'string' && !id.startsWith('docker-'));
}

function dockerTargetsOf(opt) {
  return (Array.isArray(opt?.targets) ? opt.targets : []).filter(id => typeof id === 'string' && id.startsWith('docker-'));
}

function isPortableOption(opt) {
  return opt?.portable === true && nativeTargetsOf(opt).length > 1;
}

// A plan saved before this choice existed keeps what its package has.
function savedInterfaces(spec) {
  return Array.isArray(spec?.interfaces) && spec.interfaces.length ? spec.interfaces : ['gui'];
}

// A page needs no program; a console client needs one that can run in a terminal.
function canHaveConsole(opt, targets) {
  return opt?.backend !== false && opt?.cli !== false && (!targets.length || hasNativeTargets(targets));
}

const interfaceNames = list => list.map(id => id.toUpperCase()).join(', ');

function hasAllDesktopTargets(targets) {
  return desktopTargets.every(id => targets.includes(id));
}

function formatTargetSummary(targets, opt, text, compact = false) {
  const native = targets.filter(id => typeof id === 'string' && !id.startsWith('docker-'));
  const docker = targets.filter(id => typeof id === 'string' && id.startsWith('docker-'));
  if (native.length > 0 && (isPortableOption(opt) || hasAllDesktopTargets(native))) {
    const parts = [text(
      compact ? 'platforms_cross_platform' : 'platforms_cross_platform_arch',
      compact ? 'Cross-platform · Windows, Linux, macOS' : 'Cross-platform · Windows, Linux, macOS (x64, ARM64)',
    )];
    for (const id of docker) parts.push(developmentTarget(id, text).label);
    return parts.join(', ');
  }
  return targets.map(id => developmentTarget(id, text).label).join(', ');
}

export function createConversationProjectCards(host, {api, t, current, preserveLayout, onContinue}) {
  let saved = null, plan = null, root = null, form = null, status = null, apply = null, resume = null, refresh = null, source = null, reason = null, interfaces = null, disposed = false, busy = false, uncertain = false, needsRefresh = false, smartError = '', serial = 0, awaiting = false;
  let smart = null;
  let smartAccept = null, smartOther = null, smartParams = null, plainInterfaces = null;
  const fields = new Map(), bindings = [];
  let statusTranslation = null;
  const text = (key, fallback) => t(`development.${key}`, fallback);
  const fmt = (key, fallback, vars = {}) => {
    let out = text(key, fallback);
    for (const [k, v] of Object.entries(vars)) out = out.replace(`{${k}}`, String(v));
    return out;
  };
  const node = (tag, className, parent) => { const element = document.createElement(tag); element.className = className; parent?.appendChild(element); return element; };
  const bind = (element, key, fallback) => { bindings.push(() => { element.textContent = text(key, fallback); }); return element; };
  const bindFn = (element, fn) => { bindings.push(() => { element.textContent = fn(); }); return element; };
  const valid = record => !disposed && saved === record && current(record);
  const route = () => `/api/v1/development/projects/plans/${encodeURIComponent(plan.plan_ref)}`;
  const remember = () => { try { sessionStorage.setItem(`mdx-project-uncertain:${plan.plan_ref}`, uncertain ? '1' : '0'); } catch {} };
  const continuationKey = () => `mdx-project-continued:${saved.session}:${plan.plan_ref}:${plan.revision}`;
  const continued = () => { try { return sessionStorage.getItem(continuationKey()) === '1'; } catch { return false; } };
  // A ready receipt needs no answer: the agent goes on by itself, so its card
  // only records the choices. A receipt that asked for input leaves the agent
  // waiting for this card, also after the choices are saved here.
  const recordOnly = () => plan?.state === 'ready' && !awaiting;
  function syncStatusVisibility() {
    if (!status) return;
    status.hidden = !status.textContent.trim();
  }
  function reset() { serial++; root?.remove(); root = form = interfaces = null; smartAccept = smartOther = smartParams = null; fields.clear(); bindings.length = 0; plan = null; smart = null; busy = uncertain = needsRefresh = awaiting = false; smartError = ''; }
  function relabel() {
    for (const binding of bindings) binding();
    root?.setAttribute('aria-label', text(isSmartRecommendation(plan) && !recordOnly() ? (smart?.expanded || smart?.editing ? 'choose_stack' : 'recommended_stack') : 'build_plan', 'Build choices'));
    reason?.setAttribute('aria-label', text('omit_reason', 'Reason for omitting sources'));
    if (statusTranslation && status) status.textContent = text(...statusTranslation);
    syncStatusVisibility();
  }
  function initSmartState(value) {
    const profiles = collectSmartProfiles(value);
    const prev = smart && smart.planRef === value.plan_ref ? smart : null;
    const expanded = prev ? prev.expanded : value.recommendation.mode !== 'single';
    const editing = prev ? prev.editing : value.state !== 'ready';
    const selectedTargets = prev ? prev.selectedTargets : new Map();
    const selectedEnvID = prev ? prev.selectedEnvID : new Map();
    for (const opt of profiles) {
      const allowedTargets = Array.isArray(opt.targets) ? opt.targets : [];
      if (value.spec.profile_id === opt.id && Array.isArray(value.spec.targets) && value.spec.targets.length && (!prev || prev.planRevision !== value.revision)) {
        selectedTargets.set(opt.id, new Set(value.spec.targets));
      } else if (!selectedTargets.has(opt.id) || selectedTargets.get(opt.id).size === 0) {
        if (isPortableOption(opt)) {
          selectedTargets.set(opt.id, new Set(nativeTargetsOf(opt)));
        } else {
          const defTarget = opt.suggested_target && allowedTargets.includes(opt.suggested_target) ? opt.suggested_target : allowedTargets[0];
          selectedTargets.set(opt.id, new Set(defTarget ? [defTarget] : []));
        }
      }
      const envs = Array.isArray(opt.environments) ? opt.environments : [];
      const currentEnv = value.spec.profile_id === opt.id && value.spec.environment_id && (!prev || prev.planRevision !== value.revision)
        ? value.spec.environment_id
        : selectedEnvID.get(opt.id);
      if (!currentEnv || (envs.length && !envs.some(e => e.id === currentEnv))) {
        selectedEnvID.set(opt.id, opt.environment_id || envs[0]?.id || '');
      } else {
        selectedEnvID.set(opt.id, currentEnv);
      }
    }
    let selectedProfileID = prev && prev.planRevision === value.revision && profiles.some(p => p.id === prev.selectedProfileID) ? prev.selectedProfileID : '';
    if (!selectedProfileID && value.spec.profile_id && profiles.some(p => p.id === value.spec.profile_id)) {
      selectedProfileID = value.spec.profile_id;
    }
    if (!selectedProfileID) {
      const recReady = profiles.find(p => (p.recommended || p.id === value.recommendation.primary_id) && p.ready !== false);
      const primary = profiles.find(p => p.id === value.recommendation.primary_id);
      const firstReady = profiles.find(p => p.ready !== false);
      selectedProfileID = (recReady || primary || firstReady || profiles[0]).id;
    }
    const selectedVariantByProvider = prev?.selectedVariantByProvider instanceof Map ? prev.selectedVariantByProvider : new Map();
    const groups = groupProfileOptions(profiles, value.recommendation.primary_id);
    for (const group of groups) {
      if (!group.multi) continue;
      const savedChoice = selectedVariantByProvider.get(group.providerID);
      if (!savedChoice || !group.profiles.some(p => p.id === savedChoice)) {
        selectedVariantByProvider.set(group.providerID, group.primary.id);
      }
    }
    const activeOpt = profiles.find(p => p.id === selectedProfileID);
    if (activeOpt) {
      const activeGroup = groups.find(g => g.providerID === profileProviderID(activeOpt));
      if (activeGroup?.multi) selectedVariantByProvider.set(activeGroup.providerID, activeOpt.id);
    }
    smart = {
      planRef: value.plan_ref,
      planRevision: value.revision,
      expanded,
      editing,
      selectedProfileID,
      selectedVariantByProvider,
      selectedTargets,
      selectedEnvID,
      interfaces: new Set((!prev || prev.planRevision !== value.revision) ? savedInterfaces(value.spec) : prev.interfaces),
      includeSources: (!prev || prev.planRevision !== value.revision) ? value.spec.source?.policy !== 'omit' : prev.includeSources,
      omitReason: (!prev || prev.planRevision !== value.revision) ? (value.spec.source?.reason || '') : prev.omitReason,
      paramsOpen: prev ? prev.paramsOpen : false,
      othersOpen: prev ? prev.othersOpen : false,
    };
  }
  function selectedSmartOption() {
    if (!plan || !smart) return null;
    const profiles = collectSmartProfiles(plan);
    return profiles.find(p => p.id === smart.selectedProfileID) || profiles[0] || null;
  }
  function chosenInterfaces(opt) {
    if (!canHaveConsole(opt, [...(smart.selectedTargets.get(opt.id) || [])])) return ['gui'];
    return ['gui', 'cli'].filter(id => smart.interfaces.has(id));
  }
  // Returns a repaint for the moment when another stack or target is chosen.
  function renderInterfaces(container, available, chosen, onChange) {
    interfaces = node('fieldset', 'agent-project-targets', container);
    interfaces.name = 'interfaces';
    bind(node('legend', '', interfaces), 'interface', 'Interface');
    const boxes = [['gui', 'interface_gui', 'GUI · a page in Multidex'], ['cli', 'interface_cli', 'CLI · its own terminal interface']].map(([id, key, fallback]) => {
      const row = node('label', '', interfaces), input = node('input', '', row);
      input.type = 'checkbox'; input.value = id;
      input.addEventListener('change', () => {
        if (input.checked) chosen.add(id); else chosen.delete(id);
        repaint(); onChange();
      });
      bind(node('span', '', row), key, fallback);
      return input;
    });
    const hint = bind(node('p', 'development-message', interfaces), 'interface_cli_unavailable', 'The selected stack or platform cannot run a terminal interface.');
    const repaint = () => {
      const possible = available();
      for (const input of boxes) {
        input.checked = possible ? chosen.has(input.value) : input.value === 'gui';
        input.disabled = !possible || input.checked && chosen.size === 1; // a module needs at least one
      }
      hint.hidden = possible;
    };
    repaint();
    return repaint;
  }
  function smartReadyForSubmit(opt) {
    if (!opt || !smart) return false;
    const targets = [...(smart.selectedTargets.get(opt.id) || [])];
    if (!targets.length) return false;
    if (opt.backend !== false && hasNativeTargets(targets)) {
      const envID = smart.selectedEnvID.get(opt.id);
      if (!envID) return false;
    }
    return true;
  }
  function controls() {
    if (refresh) refresh.disabled = busy;
    if (!form) { if (refresh) root.setAttribute('aria-busy', String(busy)); return; }
    for (const field of fields.values()) field.disabled = busy || uncertain || field.dataset.empty === 'true';
    if (source) source.disabled = busy || uncertain;
    if (interfaces) interfaces.disabled = busy || uncertain;
    if (reason) {
      reason.disabled = busy || uncertain;
      reason.hidden = source ? source.checked : true;
    }
    if (apply) {
      apply.disabled = busy || uncertain;
      apply.classList.toggle('is-busy', busy);
    }
    if (resume) {
      const smartBlock = isSmartRecommendation(plan) && (plan.state !== 'ready' || smart?.editing) && !smartReadyForSubmit(selectedSmartOption());
      resume.disabled = busy || uncertain || !onContinue || continued() || smartBlock;
      resume.classList.toggle('is-busy', busy);
    }
    if (smartAccept) {
      const smartBlock = (plan.state !== 'ready' || smart?.editing) && !smartReadyForSubmit(selectedSmartOption());
      smartAccept.disabled = busy || uncertain || !onContinue || continued() || smartBlock;
      smartAccept.classList.toggle('is-busy', busy);
    }
    if (smartOther) smartOther.disabled = busy || (plan.state === 'ready' && continued());
    form.setAttribute('aria-busy', String(busy));
  }
  // The record ends with the source choice, in the words of the form's
  // checkbox. Refresh and its own text appear only while an earlier write has
  // an unknown outcome: reading it back is still useful.
  function recordSources(summary) {
    const omitted = plan.spec.source?.policy === 'omit';
    bind(node('dt', '', summary), 'include_sources', 'Include project sources in the package');
    bind(node('dd', '', summary), omitted ? 'no' : 'yes', omitted ? 'No' : 'Yes');
    if (omitted && plan.spec.source?.reason) {
      bind(node('dt', '', summary), 'omit_reason', 'Reason for omitting sources');
      node('dd', '', summary).textContent = plan.spec.source.reason;
    }
  }
  function recordRecovery() {
    status = null; statusTranslation = null;
    if (!uncertain && !needsRefresh) return;
    const actions = node('div', 'development-actions', root);
    refresh = bind(node('button', 'btn btn--sm', actions), 'refresh', 'Refresh');
    refresh.type = 'button';
    refresh.addEventListener('click', read);
    status = node('p', 'development-message', root); status.setAttribute('role', 'status');
    if (uncertain) translatedMessage('unknown_outcome', 'Outcome unknown. Refresh to check the original request.');
    else message(smartError);
  }
  function message(value) { statusTranslation = null; if (status) status.textContent = value || ''; syncStatusVisibility(); }
  function translatedMessage(key, fallback) { statusTranslation = [key, fallback]; if (status) status.textContent = text(key, fallback); syncStatusVisibility(); }
  function accept(value) {
    if (!isProjectPlan(value) || value.plan_ref !== plan.plan_ref || value.revision < plan.revision) throw new Error(text('plan_changed', 'The build plan changed. Refresh before saving.'));
    plan = value; uncertain = false; needsRefresh = false; smartError = ''; remember();
    if (isSmartRecommendation(plan)) {
      if (smart) smart.editing = plan.state !== 'ready';
      initSmartState(plan);
    }
    paint();
  }
  async function read() {
    if (busy || !valid(saved)) return;
    const record = saved, attempt = ++serial; busy = true; controls();
    try { const value = await api('GET', route()); if (valid(record) && attempt === serial) accept(value); }
    catch (error) { if (valid(record) && attempt === serial) message(error.message); }
    finally { if (valid(record) && attempt === serial) { busy = false; controls(); } }
  }
  async function continuePlan(record) {
    if (!valid(record) || plan.state !== 'ready' || continued()) return;
    try {
      const receipt = await onContinue(record, plan);
      if (!receipt || !valid(record)) return;
      try { sessionStorage.setItem(continuationKey(), '1'); } catch {}
      message('');
      controls();
    } catch (error) { if (valid(record)) message(error.message || text('continue_unavailable', 'Could not continue this conversation.'));
    }
  }
  async function submitSmart(event, shouldContinue = false) {
    event.preventDefault(); if (busy || uncertain || !valid(saved) || !smart) return;
    if (plan.state === 'ready' && !smart.editing && shouldContinue) {
      const record = saved, attempt = ++serial; busy = true; message(''); controls();
      try {
        await continuePlan(record);
      } finally { if (valid(record) && attempt === serial) { busy = false; controls(); } }
      return;
    }
    const opt = selectedSmartOption();
    if (!opt) { translatedMessage('choose_first', 'Choose an option before saving.'); return; }
    const targets = [...(smart.selectedTargets.get(opt.id) || [])];
    if (!targets.length) { translatedMessage('choose_first', 'Choose an option before saving.'); return; }
    const envID = opt.backend !== false && hasNativeTargets(targets) ? (smart.selectedEnvID.get(opt.id) || '') : '';
    if (opt.backend !== false && hasNativeTargets(targets) && !envID) {
      translatedMessage('environment_needed', 'Prepare an environment, then refresh this plan.');
      return;
    }
    const omission = !smart.includeSources;
    if (omission && !smart.omitReason.trim()) {
      if (smartParams) { smartParams.open = true; smart.paramsOpen = true; }
      reason?.focus();
      translatedMessage('omit_reason_required', 'Explain why sources should be omitted from this project.');
      return;
    }
    const answers = {};
    if (plan.spec.profile_id !== opt.id) answers.profile_id = opt.id;
    const targetString = targets.join(',');
    const prevTargets = Array.isArray(plan.spec.targets) ? plan.spec.targets.join(',') : '';
    if (plan.state !== 'ready' || targetString !== prevTargets || answers.profile_id) answers.targets = targetString;
    if (envID && (plan.state !== 'ready' || plan.spec.environment_id !== envID || answers.profile_id)) answers.environment_id = envID;
    const chosen = chosenInterfaces(opt).join(',');
    if (chosen !== savedInterfaces(plan.spec).join(',')) answers.interfaces = chosen;
    const body = {expected_revision: plan.revision, answers};
    if (omission !== (plan.spec.source?.policy === 'omit') || omission && smart.omitReason.trim() !== plan.spec.source?.reason) {
      body.source_choice = omission ? {policy: 'omit', reason: smart.omitReason.trim()} : {policy: 'include'};
    }
    const changed = Object.keys(answers).length || body.source_choice;
    if (!changed && plan.state === 'ready') {
      smart.editing = false;
      paintSmart();
      if (shouldContinue) await continuePlan(saved);
      return;
    }
    const record = saved, attempt = ++serial; busy = true; smartError = ''; message(''); controls();
    try {
      const value = await api('PUT', route(), body);
      if (valid(record) && attempt === serial) {
        accept(value);
        if (shouldContinue) await continuePlan(record);
      }
    } catch (error) {
      if (!valid(record) || attempt !== serial) return;
      uncertain = !error.status || error.status >= 500; needsRefresh = true; remember();
      smartError = `${error.message || ''}${uncertain ? ` ${text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')}` : ''}`.trim();
      paintSmart();
    } finally { if (valid(record) && attempt === serial) { busy = false; controls(); } }
  }
  async function configure(event, shouldContinue = false) {
    event.preventDefault(); if (busy || uncertain || !valid(saved)) return;
    const answers = {};
    for (const [id, field] of fields) {
      const value = field.dataset.multiple === 'true' ? [...field.querySelectorAll('input:checked')].map(input => input.value).join(',') : field.value;
      if (value) answers[id] = value;
    }
    if (plainInterfaces() !== savedInterfaces(plan.spec).join(',')) answers.interfaces = plainInterfaces();
    const omission = !source.checked;
    if (omission && !reason.value.trim()) { reason.focus(); translatedMessage('omit_reason_required', 'Explain why sources should be omitted from this project.'); return; }
    const body = {expected_revision: plan.revision, answers};
    if (omission !== (plan.spec.source?.policy === 'omit') || omission && reason.value.trim() !== plan.spec.source?.reason) body.source_choice = omission ? {policy: 'omit', reason: reason.value.trim()} : {policy: 'include'};
    const changed = Object.keys(answers).length || body.source_choice;
    if (!changed && !(shouldContinue && plan.state === 'ready')) { translatedMessage('choose_first', 'Choose an option before saving.'); return; }
    const record = saved, attempt = ++serial; busy = true; message(''); controls();
    try {
      const value = await api(changed ? 'PUT' : 'GET', route(), changed ? body : undefined);
      if (valid(record) && attempt === serial) {
        accept(value);
        if (shouldContinue) await continuePlan(record);
      }
    }
    catch (error) {
      if (!valid(record) || attempt !== serial) return;
      // Read recovery is explicit; no automatic second write with a fresh key.
      uncertain = !error.status || error.status >= 500; remember();
      message(`${error.message || ''}${uncertain ? ` ${text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')}` : ''}`);
    } finally { if (valid(record) && attempt === serial) { busy = false; controls(); } }
  }
  function renderStatusPills(container, opt, {variantCount = 0, omitStatus = false, appsCount = opt.apps_count, usageCount = opt.usage_count} = {}) {
    const pills = node('span', 'agent-project-pills', container);
    if (!omitStatus) {
      const statusPill = node('span', `agent-project-pill ${opt.ready === false ? 'is-missing' : 'is-ready'}`, pills);
      node('span', 'agent-project-pill-dot', statusPill);
      const statusLabel = node('span', 'agent-project-pill-text', statusPill);
      bindFn(statusLabel, () => {
        if (opt.ready === false) return text('stack_missing', 'Not installed');
        if (opt.environment === 'built-in' || opt.backend === false) return text('stack_builtin', 'Built-in');
        const env = opt.environment ? ` · ${opt.environment.split(' · ')[0]}` : '';
        return `${text('stack_ready', 'Ready')}${env}`;
      });
    }
    if (variantCount > 1) {
      const varPill = node('span', 'agent-project-pill is-variants', pills);
      bindFn(node('span', 'agent-project-pill-text', varPill), () => fmt('stack_variants_count', '{count} variants', {count: variantCount}));
    }
    if (appsCount > 0) {
      const appPill = node('span', 'agent-project-pill is-stat', pills);
      bindFn(node('span', 'agent-project-pill-text', appPill), () => fmt('stack_apps_count', '{count} apps', {count: appsCount}));
    } else if (usageCount > 0) {
      const buildPill = node('span', 'agent-project-pill is-stat', pills);
      bindFn(node('span', 'agent-project-pill-text', buildPill), () => fmt('stack_builds_count', '{count} builds', {count: usageCount}));
    }
    if (!pills.childElementCount) pills.remove();
  }
  function renderVariantSubgroup(container, group, {showReasons = true} = {}) {
    const box = node('div', 'agent-project-variants', container);
    box.setAttribute('role', 'radiogroup');
    box.dataset.providerId = group.providerID;
    const labelEl = bind(node('span', 'agent-project-variants-label', box), 'implementation', 'Implementation');
    bindings.push(() => { box.setAttribute('aria-label', `${group.providerName} — ${text('implementation', 'Implementation')}`); });
    for (const opt of group.profiles) {
      const selected = opt.id === smart.selectedProfileID;
      const row = node('label', `agent-project-variant-item ${selected ? 'is-selected' : ''}`, box);
      row.dataset.profileId = opt.id;
      const radio = node('input', 'agent-project-variant-radio', row);
      radio.type = 'radio'; radio.name = 'smart_profile_id'; radio.value = opt.id; radio.checked = selected;
      radio.addEventListener('change', () => {
        if (!radio.checked) return;
        smart.selectedProfileID = opt.id;
        smart.selectedVariantByProvider.set(group.providerID, opt.id);
        paintSmart();
      });
      const body = node('span', 'agent-project-variant-body', row);
      const head = node('span', 'agent-project-variant-head', body);
      node('span', 'agent-project-variant-title', head).textContent = profileVariantLabel(opt, group.providerName);
      renderStatusPills(head, opt, {appsCount: 0, usageCount: 0});
      if (showReasons && opt.reason) node('span', 'agent-project-reason', body).textContent = opt.reason;
    }
    return labelEl;
  }
  function renderSmartParamsContent(container, opt, onChange) {
    let repaintInterfaces;
    const onParamChange = () => { repaintInterfaces(); onChange(); };
    container.replaceChildren();
    fields.clear();
    const targets = Array.isArray(opt.targets) ? opt.targets : [];
    const nativeTargets = nativeTargetsOf(opt);
    const dockerTargets = dockerTargetsOf(opt);
    const portable = isPortableOption(opt);
    const chosenTargets = smart.selectedTargets.get(opt.id) || new Set();
    if (!targets.length) {
      const group = node('fieldset', 'agent-project-targets', container);
      group.name = 'targets'; group.dataset.multiple = 'true'; group.dataset.empty = 'true';
      fields.set('targets', group);
      bind(node('legend', '', group), 'delivery_targets', 'Delivery and architecture');
      bind(node('p', 'development-message', group), 'targets_unavailable', 'No compatible delivery targets. Refresh environment detection.');
    } else if (portable && dockerTargets.length === 0) {
      const fact = node('div', 'agent-project-fact', container);
      bind(node('span', 'agent-project-fact-label', fact), 'targets', 'Target platforms');
      bind(node('span', 'agent-project-fact-value', fact), 'platforms_cross_platform_arch', 'Cross-platform · Windows, Linux, macOS (x64, ARM64)');
    } else if (!portable && targets.length === 1) {
      const fact = node('div', 'agent-project-fact', container);
      bind(node('span', 'agent-project-fact-label', fact), 'targets', 'Target platforms');
      bindFn(node('span', 'agent-project-fact-value', fact), () => developmentTarget(targets[0], text).label);
    } else if (portable && dockerTargets.length > 0) {
      const group = node('fieldset', 'agent-project-targets', container);
      group.name = 'targets'; group.dataset.multiple = 'true'; group.dataset.empty = 'false';
      fields.set('targets', group);
      bind(node('legend', '', group), 'delivery_targets', 'Delivery and architecture');
      const portableRow = node('label', '', group);
      const portableInput = node('input', '', portableRow);
      portableInput.type = 'checkbox'; portableInput.value = 'portable';
      portableInput.checked = nativeTargets.some(id => chosenTargets.has(id));
      portableInput.addEventListener('change', () => {
        for (const id of nativeTargets) {
          if (portableInput.checked) chosenTargets.add(id); else chosenTargets.delete(id);
        }
        smart.selectedTargets.set(opt.id, chosenTargets);
        onParamChange();
      });
      bind(node('span', '', portableRow), 'platforms_cross_platform_app', 'Cross-platform application · Windows, Linux, macOS (x64, ARM64)');
      for (const targetID of dockerTargets) {
        const row = node('label', '', group);
        const input = node('input', '', row);
        input.type = 'checkbox'; input.value = targetID; input.checked = chosenTargets.has(targetID);
        input.addEventListener('change', () => {
          if (input.checked) chosenTargets.add(targetID); else chosenTargets.delete(targetID);
          smart.selectedTargets.set(opt.id, chosenTargets);
          onParamChange();
        });
        bindFn(node('span', '', row), () => developmentTarget(targetID, text).label);
      }
    } else {
      const group = node('fieldset', 'agent-project-targets', container);
      group.name = 'targets'; group.dataset.multiple = 'true'; group.dataset.empty = 'false';
      fields.set('targets', group);
      bind(node('legend', '', group), 'delivery_targets', 'Delivery and architecture');
      for (const targetID of targets) {
        const row = node('label', '', group);
        const input = node('input', '', row);
        input.type = 'checkbox'; input.value = targetID; input.checked = chosenTargets.has(targetID);
        input.addEventListener('change', () => {
          if (input.checked) chosenTargets.add(targetID); else chosenTargets.delete(targetID);
          smart.selectedTargets.set(opt.id, chosenTargets);
          onParamChange();
        });
        bindFn(node('span', '', row), () => developmentTarget(targetID, text).label);
      }
    }

    if (opt.backend !== false) {
      const envs = Array.isArray(opt.environments) ? opt.environments : [];
      const envLabel = node('label', '', container);
      bind(node('span', '', envLabel), 'environment', 'Development environment');
      const envSelect = node('select', '', envLabel);
      envSelect.name = 'environment_id'; envSelect.dataset.empty = String(!envs.length);
      fields.set('environment_id', envSelect);
      if (!envs.length) {
        const placeholder = node('option', '', envSelect); placeholder.value = ''; bind(placeholder, 'stack_missing', 'Not installed');
        bind(node('p', 'development-message', envLabel), 'environment_needed', 'Prepare an environment, then refresh this plan.');
        const manager = bind(node('button', 'btn btn--sm', envLabel), 'open_manager', 'Open environment manager');
        manager.type = 'button';
        manager.addEventListener('click', () => { if (valid(saved)) document.dispatchEvent(new Event('mdx:open-development-environments')); });
      } else {
        for (const env of envs) {
          const item = node('option', '', envSelect); item.value = env.id; item.textContent = env.title;
        }
        envSelect.value = smart.selectedEnvID.get(opt.id) || envs[0].id;
        smart.selectedEnvID.set(opt.id, envSelect.value);
        envSelect.addEventListener('change', () => { smart.selectedEnvID.set(opt.id, envSelect.value); onParamChange(); });
      }
    }

    repaintInterfaces = renderInterfaces(container, () => canHaveConsole(opt, [...(smart.selectedTargets.get(opt.id) || [])]), smart.interfaces, onChange);

    const sourceLabel = node('label', 'agent-project-source', container);
    source = node('input', '', sourceLabel); source.type = 'checkbox'; source.name = 'include_sources'; source.checked = smart.includeSources;
    bind(node('span', '', sourceLabel), 'include_sources', 'Include project sources in the package');
    reason = node('textarea', '', container); reason.name = 'source_reason'; reason.rows = 2; reason.maxLength = 2048;
    reason.value = smart.omitReason;
    reason.setAttribute('aria-label', text('omit_reason', 'Reason for omitting sources'));
    source.addEventListener('change', () => { smart.includeSources = source.checked; onParamChange(); });
    reason.addEventListener('input', () => { smart.omitReason = reason.value; });
  }
  function smartSummary(parent, profiles, selectedOpt) {
    const savedOpt = profiles.find(p => p.id === plan.spec.profile_id) || selectedOpt;
    const summary = node('dl', 'agent-project-summary', parent);
    const savedTargets = Array.isArray(plan.spec.targets) ? plan.spec.targets : [];
    const preservedTargets = Array.isArray(plan.spec.preserve_targets) ? plan.spec.preserve_targets : [];
    for (const [key, value] of [
      ['stack', formatProfileDisplayTitle(savedOpt) || plan.spec.profile_id],
      ['targets', savedTargets.length ? '__targets__' : ''],
      ['preserved_targets', preservedTargets.length ? '__preserved__' : ''],
      ['environment', plan.spec.environment_version],
      ['interface', interfaceNames(plan.spec.interfaces || [])],
    ]) {
      if (!value) continue;
      bind(node('dt', '', summary), key, key);
      const cell = node('dd', '', summary);
      if (key === 'targets') bindFn(cell, () => formatTargetSummary(savedTargets, savedOpt, text, false));
      else if (key === 'preserved_targets') bindFn(cell, () => preservedTargets.map(target => developmentTarget(target, text).label).join(', '));
      else cell.textContent = value;
    }
    return summary;
  }
  function paintSmart() {
    const restore = preserveLayout(root, true);
    root?.remove(); fields.clear(); bindings.length = 0; smartAccept = smartOther = smartParams = apply = resume = refresh = source = reason = interfaces = null;
    initSmartState(plan);
    const profiles = collectSmartProfiles(plan);
    const groups = groupProfileOptions(profiles, plan.recommendation.primary_id);
    const recommendedGroups = groups.filter(g => g.recommended);
    const topGroups = recommendedGroups.length ? recommendedGroups : groups.slice(0, 1);
    const topIDs = new Set(topGroups.map(g => g.providerID));
    const otherGroups = groups.filter(g => !topIDs.has(g.providerID));
    const record = recordOnly();
    const readySummary = record || plan.state === 'ready' && !smart.editing;
    const singleView = !readySummary && plan.recommendation.mode === 'single' && !smart.expanded;
    const selectedOpt = selectedSmartOption();
    const selectedGroup = groups.find(g => g.providerID === profileProviderID(selectedOpt)) || groups[0];

    root = node('section', `agent-project-plan agent-project-plan--smart ${readySummary ? 'is-ready' : singleView ? 'is-single' : 'is-ranked'}${record ? ' is-record' : ''}`, host);
    root.dataset.planRef = plan.plan_ref;
    const header = node('div', 'agent-project-header', root);
    bind(node('strong', '', header), readySummary ? 'build_plan' : singleView ? 'recommended_stack' : 'choose_stack', readySummary ? 'Build choices' : singleView ? 'Recommended stack' : 'Choose a stack');
    node('span', 'agent-project-alias', header).textContent = plan.spec.project;

    if (record) {
      form = null;
      recordSources(smartSummary(root, profiles, selectedOpt));
      recordRecovery();
      relabel(); controls();
      restore?.();
      return;
    }
    form = node('form', '', root);

    if (readySummary) {
      smartSummary(form, profiles, selectedOpt);
      const actions = node('div', 'development-actions', form);
      smartOther = bind(node('button', 'btn btn--sm', actions), 'choose_other_stack', 'Choose another stack');
      smartOther.type = 'button';
      smartOther.dataset.action = 'choose-other';
      smartOther.addEventListener('click', () => {
        smart.editing = true;
        smart.expanded = true;
        paintSmart();
      });
      smartAccept = bind(node('button', 'btn btn--sm', actions), 'accept_continue', 'Confirm');
      smartAccept.type = 'submit';
      smartAccept.dataset.action = 'accept-continue';
      if (uncertain || needsRefresh) {
        refresh = bind(node('button', 'btn btn--sm', actions), 'refresh', 'Refresh');
        refresh.type = 'button';
        refresh.addEventListener('click', read);
      }
      form.addEventListener('submit', event => submitSmart(event, true));
    } else if (singleView) {
      const hero = node('div', 'agent-project-hero', form);
      const head = node('div', 'agent-project-stack-head', hero);
      if (selectedGroup?.multi) {
        node('span', 'agent-project-stack-title', head).textContent = selectedGroup.providerName;
        renderStatusPills(head, selectedOpt, {
          variantCount: selectedGroup.profiles.length,
          omitStatus: true,
          appsCount: selectedGroup.appsCount,
          usageCount: selectedGroup.usageCount,
        });
        renderVariantSubgroup(hero, selectedGroup, {showReasons: false});
      } else {
        node('span', 'agent-project-stack-title', head).textContent = selectedOpt.title;
        renderStatusPills(head, selectedOpt);
      }
      const chosenTargets = [...(smart.selectedTargets.get(selectedOpt.id) || [])];
      if (chosenTargets.length) {
        const meta = node('div', 'agent-project-hero-meta', hero);
        bindFn(meta, () => formatTargetSummary(chosenTargets, selectedOpt, text, true));
      }
      const why = selectedOpt.reason || plan.recommendation.reason;
      if (why) node('p', 'agent-project-reason', hero).textContent = why;

      smartParams = node('details', 'agent-project-params', form);
      smartParams.open = smart.paramsOpen;
      smartParams.addEventListener('toggle', () => { smart.paramsOpen = smartParams.open; });
      const summary = node('summary', '', smartParams);
      bindFn(summary, () => fmt('parameters_summary', 'Parameters · {sources}', {
        sources: `${chosenInterfaces(selectedOpt).includes('cli') ? `${interfaceNames(chosenInterfaces(selectedOpt))} · ` : ''}${text(smart.includeSources ? 'sources_included_short' : 'sources_omitted_short', smart.includeSources ? 'with sources' : 'without sources')}`,
      }));
      const body = node('div', 'agent-project-params-body', smartParams);
      renderSmartParamsContent(body, selectedOpt, () => { relabel(); controls(); });

      const actions = node('div', 'development-actions', form);
      smartOther = bind(node('button', 'btn btn--sm', actions), 'choose_other_stack', 'Choose another stack');
      smartOther.type = 'button';
      smartOther.dataset.action = 'choose-other';
      smartOther.addEventListener('click', () => { smart.expanded = true; paintSmart(); });
      smartAccept = bind(node('button', 'btn btn--sm', actions), 'accept_continue', 'Confirm');
      smartAccept.type = 'submit';
      smartAccept.dataset.action = 'accept-continue';
      if (selectedOpt.ready === false) {
        const manager = bind(node('button', 'btn btn--sm', actions), 'open_manager', 'Open environment manager');
        manager.type = 'button';
        manager.addEventListener('click', () => { if (valid(saved)) document.dispatchEvent(new Event('mdx:open-development-environments')); });
      }
      if (selectedOpt.ready === false || uncertain || needsRefresh) {
        refresh = bind(node('button', 'btn btn--sm', actions), 'refresh', 'Refresh');
        refresh.type = 'button';
        refresh.addEventListener('click', read);
      }
      form.addEventListener('submit', event => submitSmart(event, true));
    } else {
      const renderStackGroup = (parent, group) => {
        const activeInGroup = group.profiles.find(p => p.id === smart.selectedProfileID) || null;
        const isSelected = Boolean(activeInGroup);
        const displayOpt = activeInGroup || group.primary;
        const item = node('div', `agent-project-stack-item ${isSelected ? 'is-selected' : ''}${group.multi ? ' is-multi' : ''}`, parent);
        item.dataset.providerId = group.providerID;
        item.dataset.profileId = displayOpt.id;
        const row = node('label', 'agent-project-stack-row', item);
        const radio = node('input', 'agent-project-stack-radio', row);
        radio.type = 'radio';
        if (group.multi) {
          radio.name = 'smart_stack_id';
          radio.value = group.providerID;
          radio.checked = isSelected;
          radio.addEventListener('change', () => {
            if (!radio.checked) return;
            const preferred = smart.selectedVariantByProvider.get(group.providerID);
            smart.selectedProfileID = group.profiles.some(p => p.id === preferred) ? preferred : group.primary.id;
            smart.selectedVariantByProvider.set(group.providerID, smart.selectedProfileID);
            paintSmart();
          });
        } else {
          radio.name = 'smart_profile_id';
          radio.value = displayOpt.id;
          radio.checked = isSelected;
          radio.addEventListener('change', () => {
            if (!radio.checked) return;
            smart.selectedProfileID = displayOpt.id;
            paintSmart();
          });
        }
        const content = node('span', 'agent-project-stack-body', row);
        const head = node('span', 'agent-project-stack-head', content);
        node('span', 'agent-project-stack-title', head).textContent = group.multi ? group.providerName : displayOpt.title;
        if (group.multi) {
          renderStatusPills(head, group.statusOption, {
            variantCount: group.profiles.length,
            omitStatus: isSelected,
            appsCount: group.appsCount,
            usageCount: group.usageCount,
          });
          if (!isSelected && displayOpt.reason) node('span', 'agent-project-reason', content).textContent = displayOpt.reason;
          if (isSelected) renderVariantSubgroup(item, group, {showReasons: true});
        } else {
          renderStatusPills(head, displayOpt);
          if (displayOpt.reason) node('span', 'agent-project-reason', content).textContent = displayOpt.reason;
        }
      };
      const list = node('div', 'agent-project-stack-list', form);
      for (const group of topGroups) renderStackGroup(list, group);
      if (otherGroups.length) {
        const others = node('details', 'agent-project-other', form);
        others.open = smart.othersOpen || otherGroups.some(g => g.profiles.some(p => p.id === smart.selectedProfileID));
        others.addEventListener('toggle', () => { smart.othersOpen = others.open; });
        bindFn(node('summary', '', others), () => fmt('other_stacks', 'Other stacks ({count})', {count: otherGroups.length}));
        const otherList = node('div', 'agent-project-stack-list', others);
        for (const group of otherGroups) renderStackGroup(otherList, group);
      }
      const paramsBox = node('div', 'agent-project-inline-params', form);
      renderSmartParamsContent(paramsBox, selectedOpt, () => { relabel(); controls(); });

      const actions = node('div', 'development-actions', form);
      apply = bind(node('button', 'btn btn--sm', actions), 'save_choices', 'Save choices');
      apply.type = 'submit';
      resume = bind(node('button', 'btn btn--sm', actions), 'start_build', 'Confirm');
      resume.type = 'button';
      resume.dataset.action = 'start-build';
      resume.addEventListener('click', event => submitSmart(event, true));
      if (selectedOpt.ready === false || uncertain || needsRefresh) {
        refresh = bind(node('button', 'btn btn--sm', actions), 'refresh', 'Refresh');
        refresh.type = 'button';
        refresh.addEventListener('click', read);
      }
      form.addEventListener('submit', event => submitSmart(event, false));
    }

    status = node('p', 'development-message', root); status.setAttribute('role', 'status');
    statusTranslation = null;
    if (uncertain) translatedMessage('unknown_outcome', 'Outcome unknown. Refresh to check the original request.');
    else if (smartError) message(smartError);
    else message('');
    relabel(); controls();
    restore?.();
  }
  function paint() {
    if (isSmartRecommendation(plan)) { paintSmart(); return; }
    const restore = preserveLayout(root, true);
    root?.remove(); fields.clear(); bindings.length = 0; smartAccept = smartOther = smartParams = null;
    form = apply = resume = refresh = source = reason = interfaces = status = null; statusTranslation = null;
    const record = recordOnly();
    root = node('section', `agent-project-plan${record ? ' is-record' : ''}`, host); root.setAttribute('aria-label', text('build_plan', 'Build choices')); root.dataset.planRef = plan.plan_ref;
    bind(node('strong', '', root), 'build_plan', 'Build choices');
    node('p', 'development-message', root).textContent = plan.spec.project;
    const summary = node('dl', 'agent-project-summary', root);
    const preservedTargets = Array.isArray(plan.spec.preserve_targets) ? plan.spec.preserve_targets : [];
    const preservedSet = new Set(preservedTargets);
    // Target labels follow the language like the rest of the card.
    const labels = targets => () => targets.map(target => developmentTarget(target, text).label).join(', ');
    for (const [key, value] of [['stack', plan.spec.profile_id], ['targets', labels(Array.isArray(plan.spec.targets) ? plan.spec.targets : [])], ['preserved_targets', labels(preservedTargets)], ['environment', plan.spec.environment_version], ['interface', interfaceNames(plan.spec.interfaces || [])]]) {
      if (!(typeof value === 'function' ? value() : value)) continue;
      bind(node('dt', '', summary), key, key);
      const cell = node('dd', '', summary);
      if (typeof value === 'function') bindFn(cell, value);
      else cell.textContent = value;
    }
    if (record) {
      recordSources(summary);
      recordRecovery();
      relabel(); controls();
      restore?.();
      return;
    }
    form = node('form', '', root);
    for (const choice of plan.choices) {
      if (choice.id === 'targets' && choice.multiple === true) {
        const group = node('fieldset', 'agent-project-targets', form); group.name = choice.id; group.dataset.multiple = 'true'; group.dataset.empty = String(!choice.options.length); fields.set(choice.id, group);
        bind(node('legend', '', group), 'delivery_targets', 'Delivery and architecture');
        for (const option of choice.options) {
          const row = node('label', '', group), input = node('input', '', row); input.type = 'checkbox'; input.value = option.id;
          if (preservedSet.has(option.id)) { input.checked = true; input.disabled = true; }
          const caption = node('span', '', row); bindings.push(() => { caption.textContent = developmentTarget(option.id, text).label; });
        }
        bind(node('p', 'development-message', group), 'targets_explicit', 'Select the platforms to deliver. A build does not mean the application was run and verified there.');
        if (!choice.options.length) bind(node('p', 'development-message', group), 'targets_unavailable', 'No compatible delivery targets are available. Refresh environment detection.');
        continue;
      }
      const label = node('label', '', form); bind(node('span', '', label), projectChoiceKeys[choice.id] || choice.id, choice.title);
      const select = node('select', '', label); select.name = choice.id; select.dataset.empty = String(!choice.options.length); fields.set(choice.id, select);
      const placeholder = node('option', '', select); placeholder.value = ''; bind(placeholder, 'choose', 'Choose…');
      if (choice.id === 'profile_id') {
        const groups = groupProfileOptions(choice.options);
        for (const group of groups) {
          if (group.multi) {
            const optgroup = document.createElement('optgroup');
            optgroup.label = group.providerName;
            select.appendChild(optgroup);
            for (const option of group.profiles) {
              const item = node('option', '', optgroup);
              item.value = option.id;
              item.textContent = profileVariantLabel(option, group.providerName);
            }
          } else {
            const option = group.primary;
            const item = node('option', '', select);
            item.value = option.id;
            item.textContent = option.title;
          }
        }
      } else {
        for (const option of choice.options) {
          const item = node('option', '', select); item.value = option.id;
          if (choice.id === 'targets' && option.id.includes(',')) bind(item, 'all_targets', 'All available build targets');
          else item.textContent = option.title;
        }
      }
      select.value = '';
      if (!choice.options.length) {
        bind(node('p', 'development-message', label), 'environment_needed', 'Prepare an environment, then refresh this plan.');
        const manager = bind(node('button', 'btn btn--sm', label), 'open_manager', 'Open environment manager'); manager.type = 'button';
        manager.addEventListener('click', () => { if (valid(saved)) document.dispatchEvent(new Event('mdx:open-development-environments')); });
      }
    }
    const chosen = new Set(savedInterfaces(plan.spec)), stack = plan.choices.find(choice => choice.id === 'profile_id');
    const possible = () => canHaveConsole({backend: plan.spec.backend, cli: stack?.options.find(option => option.id === fields.get('profile_id')?.value)?.cli}, plan.spec.targets || []);
    plainInterfaces = () => (possible() ? ['gui', 'cli'].filter(id => chosen.has(id)) : ['gui']).join(',');
    const repaintInterfaces = renderInterfaces(form, possible, chosen, controls);
    fields.get('profile_id')?.addEventListener('change', repaintInterfaces);
    const sourceLabel = node('label', 'agent-project-source', form);
    source = node('input', '', sourceLabel); source.type = 'checkbox'; source.name = 'include_sources'; source.checked = plan.spec.source?.policy !== 'omit';
    bind(node('span', '', sourceLabel), 'include_sources', 'Include project sources in the package');
    reason = node('textarea', '', form); reason.name = 'source_reason'; reason.rows = 2; reason.maxLength = 2048; reason.value = plan.spec.source?.reason || ''; reason.setAttribute('aria-label', text('omit_reason', 'Reason for omitting sources'));
    source.addEventListener('change', controls);
    const actions = node('div', 'development-actions', form);
    apply = bind(node('button', 'btn btn--sm', actions), 'save_choices', 'Save choices'); apply.type = 'submit';
    resume = bind(node('button', 'btn btn--sm', actions), 'save_continue', 'Save and continue'); resume.type = 'button'; resume.addEventListener('click', event => configure(event, true));
    refresh = bind(node('button', 'btn btn--sm', actions), 'refresh', 'Refresh'); refresh.type = 'button'; refresh.addEventListener('click', read);
    status = node('p', 'development-message', root); status.setAttribute('role', 'status');
    form.addEventListener('submit', configure); relabel(); controls();
    if (uncertain) translatedMessage('unknown_outcome', 'Outcome unknown. Refresh to check the original request.');
    // Ready here means this card saved the choices the agent still waits for.
    else if (plan.state === 'ready') translatedMessage('plan_ready', 'Choices saved. The agent can continue the build.');
    else message('');
    restore?.();
  }
  return {
    hasCard() { return !!root; },
    // waiting: the turn has stopped on this step. A plan the agent goes on with is not a question to the user.
    update(session, turn, step, durable, waiting = true) {
      const tool = step.request?.tool;
      const eligible = projectCardTools.has(tool) && step.state === 'completed' && step.receipt?.ok === true && !step.receipt.error && step.receipt.may_have_executed !== true && !step.result_truncated && Number.isSafeInteger(step.revision) && step.revision > 0 && step.revision <= durable && isProjectPlan(step.receipt.result) && (waiting || step.receipt.result.state === 'ready') && !(tool === 'projects.status' && step.receipt.result.state === 'ready');
      if (!eligible) { if (saved) { saved = null; reset(); } return; }
      const key = `${session}:${turn.id}:${step.id}:${step.revision}`;
      if (saved?.key !== key) {
        reset(); saved = {key, session, turn: turn.id, step: step.id}; plan = step.receipt.result; awaiting = plan.state !== 'ready';
        try { uncertain = sessionStorage.getItem(`mdx-project-uncertain:${plan.plan_ref}`) === '1'; } catch {}
        paint();
      } else relabel();
    },
    dispose() { disposed = true; saved = null; reset(); },
  };
}
