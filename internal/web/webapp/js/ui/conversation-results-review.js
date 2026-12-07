// Global host preference, independent of Smart Memory and conversation routes.
// Mounting settings only reads it; no agent is created or activated here.
export function createResultsReviewSettings({api, t}) {
  const endpoint = '/api/v1/agent/result-review';
  let nodes = null, enabled = false, known = false, loading = false, pending = false, disposed = false;
  let error = '', epoch = 0;
  const make = (tag, cls = '') => { const node = document.createElement(tag); node.className = cls; return node; };
  function render() {
    if (!nodes || disposed) return;
    nodes.title.textContent = t('agent.results_review_title');
    nodes.description.textContent = t('agent.results_review_desc');
    nodes.toggle.checked = enabled;
    nodes.toggle.disabled = loading || pending || !known;
    const status = pending ? 'agent.memory_saving' : loading ? 'home.loading' : !known ? 'agent.memory_unavailable' : '';
    nodes.state.textContent = status ? t(status) : '';
    nodes.state.classList.toggle('hidden', !status);
    nodes.error.textContent = error; nodes.error.classList.toggle('hidden', !error);
    nodes.retry.textContent = t('modal.retry'); nodes.retry.disabled = loading || pending;
    nodes.retry.classList.toggle('hidden', !error);
    nodes.section.setAttribute('aria-busy', String(loading || pending));
  }
  function valueOf(result) {
    if (typeof result?.enabled !== 'boolean') throw new Error(t('agent.memory_unavailable'));
    return result.enabled;
  }
  async function refresh() {
    if (disposed || loading || pending) return;
    const token = ++epoch; loading = true; error = ''; render();
    try {
      const result = await api('GET', endpoint);
      if (disposed || token !== epoch) return;
      enabled = valueOf(result); known = true;
    } catch (failure) {
      if (!disposed && token === epoch) error = failure.message || String(failure);
    } finally { if (!disposed && token === epoch) { loading = false; render(); } }
  }
  async function save(desired) {
    if (disposed || loading || pending || !known) { render(); return; }
    pending = true; error = ''; const token = ++epoch; render();
    try {
      let result;
      try { result = await api('PUT', endpoint, {enabled: desired}); valueOf(result); }
      catch (failure) {
        // A lost acknowledgement may follow a committed save. Read once;
        // never repeat the write or overwrite an unrelated host preference.
        try {
          result = await api('GET', endpoint);
          if (!disposed && token === epoch) { enabled = valueOf(result); known = true; }
        } catch {
          result = null;
          // The PUT may have committed. The old value is no longer proof of
          // current state: lock this control until an explicit read succeeds.
          if (!disposed && token === epoch) known = false;
        }
        if (result?.enabled !== desired) throw failure;
      }
      if (disposed || token !== epoch) return;
      const confirmed = valueOf(result);
      enabled = confirmed; known = true;
      if (confirmed !== desired) throw new Error(t('settings.save_failed'));
    } catch (failure) {
      if (!disposed && token === epoch) error = `${t('settings.save_failed')}: ${failure.message || String(failure)}`;
    } finally { if (!disposed && token === epoch) { pending = false; render(); } }
  }
  return {
    mount(parent) {
      if (disposed) return;
      const section = make('section', 'agent-results-review-settings');
      const label = make('label', 'agent-memory-setting-heading'), title = make('span', 'agent-memory-title'), toggle = make('input');
      toggle.type = 'checkbox'; toggle.id = 'agentResultsReviewEnabled'; toggle.disabled = true;
      const description = make('p', 'settings-desc'), state = make('div', 'agent-results-review-state');
      description.id = 'agentResultsReviewDescription'; toggle.setAttribute('aria-describedby', description.id);
      const failure = make('div', 'agent-results-review-error hidden'), retry = make('button', 'btn btn--sm hidden');
      state.setAttribute('role', 'status'); failure.setAttribute('role', 'alert'); retry.type = 'button';
      label.append(title, toggle); section.append(label, state, description, failure, retry); parent.append(section);
      nodes = {section, title, toggle, description, state, error: failure, retry};
      toggle.addEventListener('change', () => void save(toggle.checked));
      retry.addEventListener('click', () => void refresh());
      render(); void refresh();
    },
    relabel: render,
    dispose() { disposed = true; epoch++; nodes = null; }
  };
}
