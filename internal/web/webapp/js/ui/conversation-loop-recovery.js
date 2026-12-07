// Each marker records a discarded model attempt, not a tool to replay.
// Keep its exact place and DOM identity when subsequent text is streamed.
export function createConversationLoopRecovery({t}) {
  const rows = new Map();
  let ordered = [];
  function update(turn) {
    const records = (turn.loop_recoveries || []).filter(record => record.id &&
      Number.isSafeInteger(record.level) && record.level > 0 &&
      Number.isFinite(record.temperature) && record.temperature >= 0);
    const keep = new Set(records.map(record => record.id));
    for (const [id, row] of rows) if (!keep.has(id)) { row.node.remove(); rows.delete(id); }
    ordered = records.map(record => {
      let row = rows.get(record.id);
      if (!row) {
        const node = document.createElement('div'); node.style.display = 'contents';
        const host = document.createElement('div'); host.className = 'agent-msg agent-mode-tag';
        host.dataset.loopRecovery = record.id; node.appendChild(host);
        const chip = document.createElement('span'); chip.className = 'agent-mode-chip agent-mode-chip--loop'; host.appendChild(chip);
        row = {node, host, chip}; rows.set(record.id, row);
      }
      const text = `${t('agent.loop_chip')} ${record.temperature}`;
      if (row.chip.textContent !== text) row.chip.textContent = text;
      row.after = Math.min((turn.steps || []).length, Math.max(0, Number(record.after_step) || 0));
      row.at = record.created_at; row.key = 'loop:' + record.id;
      row.completion = record.call_id;
      return row;
    });
  }
  return {
    update,
    itemsAfter(step) { return ordered.filter(row => row.after === step); },
    reasoningTargets() { return new Map(ordered.filter(row => row.completion).map(row => [row.completion, {group: row.node, host: row.host}])); },
    dispose() { for (const row of rows.values()) row.node.remove(); rows.clear(); ordered = []; },
  };
}
