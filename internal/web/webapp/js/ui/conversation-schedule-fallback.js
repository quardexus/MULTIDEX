import { createScheduleRoute } from './conversation-schedule-route.js';

// A fallback is an explicit, independent route. Disabling it invalidates pending
// discovery while retaining only this editor's draft for a deliberate re-enable.
export function createScheduleFallback({parent, api, t, onError = () => {}}) {
  const element = document.createElement('section'); element.className = 'agent-schedule-fallback';
  const label = document.createElement('label'); label.className = 'agent-schedule-fallback-toggle';
  const checkbox = document.createElement('input'); checkbox.type = 'checkbox'; checkbox.id = 'agentScheduleFallback_enabled';
  const caption = document.createElement('span'); label.appendChild(checkbox); label.appendChild(caption); element.appendChild(label);
  const body = document.createElement('div'); body.className = 'agent-schedule-fallback-fields hidden'; body.id = 'agentScheduleFallbackFields';
  const hint = document.createElement('small'); hint.className = 'muted agent-schedule-fallback-hint'; hint.id = 'agentScheduleFallbackHint';
  body.appendChild(hint); element.appendChild(body); parent.appendChild(element);
  checkbox.setAttribute('aria-controls', body.id); checkbox.setAttribute('aria-describedby', hint.id);
  const route = createScheduleRoute({parent: body, api, t, idPrefix: 'agentScheduleFallback', allowInheritance: false, onError});
  let enabled = false, disabled = false, disposed = false, draft = {};
  function render() {
    checkbox.checked = enabled; checkbox.disabled = disabled;
    checkbox.setAttribute('aria-expanded', String(enabled)); body.classList.toggle('hidden', !enabled);
    caption.textContent = t('agent.schedule_fallback', 'Use a fallback model');
    hint.textContent = t('agent.schedule_fallback_hint', 'Try once if the task fails. No retry after Stop, storage errors or uncertain results.');
    route.setDisabled(disabled || !enabled);
  }
  const changed = () => {
    if (disposed || disabled) { checkbox.checked = enabled; return; }
    enabled = checkbox.checked;
    if (enabled) { render(); void route.setSelection(draft); }
    else { draft = route.getSelection(); route.reset(); render(); }
  };
  const refreshLabels = () => { if (!disposed) render(); };
  checkbox.addEventListener('change', changed); document.addEventListener('mdx:lang-changed', refreshLabels); render();
  return {
    getSelection() {
      if (!enabled || disposed) return null;
      const value = route.getSelection();
      if (!value.provider) throw new Error(t('agent.schedule_fallback_required', 'Choose a fallback provider.'));
      return value;
    },
    setSelection(value) {
      if (disposed) return Promise.resolve();
      route.reset(); draft = value ? {...value} : {}; enabled = !!value; render();
      return enabled ? route.setSelection(draft) : Promise.resolve();
    },
    setDisabled(value) { if (!disposed && disabled !== !!value) { disabled = !!value; render(); } },
    reset() { if (!disposed) { route.reset(); draft = {}; enabled = false; render(); } },
    dispose() { disposed = true; checkbox.removeEventListener('change', changed); document.removeEventListener('mdx:lang-changed', refreshLabels); route.dispose(); },
  };
}
