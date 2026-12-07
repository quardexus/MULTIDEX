// Do not substitute total call/turn time: that includes prefill and tool work.
// Old archives have no reasoning clock and must not invent a duration.
export function reasoningLabel(t, finished, milliseconds) {
  if (!finished) return t('agent.thinking', 'Thinking…');
  if (!Number.isSafeInteger(milliseconds) || milliseconds < 0) return t('agent.thought', 'Thought');
  let seconds = Math.max(1, Math.round(milliseconds / 1000));
  const hours = Math.floor(seconds / 3600); seconds %= 3600;
  const minutes = Math.floor(seconds / 60); seconds %= 60;
  const parts = [];
  if (hours) parts.push(`${hours} ${t('agent.time_hours', 'h')}`);
  if (minutes) parts.push(`${minutes} ${t('agent.time_minutes', 'min')}`);
  if (seconds || !parts.length) parts.push(`${seconds} ${t('agent.time_seconds', 'sec')}`);
  return t('agent.thought_for', 'Thought for {duration}').replace('{duration}', parts.join(' '));
}
