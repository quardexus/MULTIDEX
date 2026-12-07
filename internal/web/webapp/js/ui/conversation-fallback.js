// One durable switch per scheduled occurrence. Keep the marker and the failed
// primary call's reasoning in their original place while fallback output grows.
export function createConversationFallback({t}) {
  let row = null;
  function clear() { row?.node.remove(); row = null; }
  return {
    update(turn) {
      const record = turn.fallback_switch;
      if (!record?.to?.provider) { clear(); return; }
      if (!row) {
        const node = document.createElement('div'); node.style.display = 'contents';
        const host = document.createElement('div'); host.className = 'agent-msg agent-mode-tag'; node.appendChild(host);
        const chip = document.createElement('span'); chip.className = 'agent-mode-chip agent-mode-chip--fallback'; host.appendChild(chip);
        row = {node, host, chip, key: 'fallback'};
      }
      const route = [record.to.provider, record.to.model, record.to.effort].filter(Boolean).join(' · ');
      const text = t('agent.schedule_fallback_using', 'Using fallback model: {model}').replace('{model}', () => route);
      if (row.chip.textContent !== text) row.chip.textContent = text;
      row.chip.title = record.error || record.cause || '';
      row.after = Math.min((turn.steps || []).length, Math.max(0, Number(record.after_step) || 0));
      row.at = record.created_at; row.completion = record.call_id;
    },
    itemsAfter(step) { return row && row.after === step ? [row] : []; },
    reasoningTargets() { return new Map(row?.completion ? [[row.completion, {group: row.node, host: row.host}]] : []); },
    dispose: clear,
  };
}
