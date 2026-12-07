// Provider retries belong to the same pending call. One retained outcome row
// shows the wait; neither a new chat message nor a duplicate tool is created.
export function providerRetryMessage(turn, live, t) {
  const retry = live?.provider_retry;
  if (turn.state !== 'running' || live?.stopping || live?.phase !== 'provider_retry' || !retry ||
    !['eligibility_tls', 'eligibility_unavailable', 'service_unavailable'].includes(retry.reason) ||
    !Number.isSafeInteger(retry.attempt) || !Number.isSafeInteger(retry.limit) ||
    retry.attempt < 1 || retry.attempt > retry.limit || retry.limit > 10 ||
    !Number.isFinite(retry.delay_ms) || retry.delay_ms < 0 || retry.delay_ms > 60000) return '';
  return t('agent.provider_retry_wait', 'Service temporarily unavailable. Retry {attempt}/{limit} in {seconds} sec.')
    .replace('{attempt}', String(retry.attempt)).replace('{limit}', String(retry.limit))
    .replace('{seconds}', String(Math.ceil(retry.delay_ms / 1000)));
}

// A built-in model call refused or lost because the Multidex engine page was
// not connected. The server names the model in a fixed error head;
// the route is the fallback. The panel re-renders it on a language change.
export function builtinUnavailableMessage(turn, t) {
  if (turn?.cause !== 'builtin_unavailable') return '';
  const named = /^builtin_unavailable: model="([^"\\\r\n]{1,200})"/.exec(String(turn.error || ''));
  const model = named?.[1] || String(turn.provider || '').trim() || 'Bonsai';
  return t('agent.builtin_unavailable', 'The built-in model {model} is unavailable: its engine is not running. Nothing was sent to any other server. Start the engine, load the model and send the message again.')
    .replace('{model}', () => model);
}
