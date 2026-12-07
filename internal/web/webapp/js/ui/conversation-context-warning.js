// Only a tokenizer check of the prepared request produces these markers.
// Reported usage after a server truncates history is not a fit check.
export function contextWindowWarning(error, t) {
  const reserve = /context_reserve_exhausted: input=(\d+) window=(\d+) reserve=(\d+);/.exec(String(error || ''));
  if (reserve) return t('agent.context_reserve_exhausted')
    .replace('{input}', reserve[1]).replace('{window}', reserve[2]).replace('{reserve}', reserve[3]);
  const match = /context_window_exceeded: input=(\d+) window=(\d+);/.exec(String(error || ''));
  if (!match) return '';
  return t('agent.context_window_exceeded')
    .replace('{input}', match[1]).replace('{window}', match[2]);
}
