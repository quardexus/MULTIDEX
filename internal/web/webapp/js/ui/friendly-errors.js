import { t } from '../i18n.js';

const STORAGE_EXHAUSTED_RE = /no space available|no space left on device|not enough space|quotaexceedederror|\benospc\b|disk full/i;
const BUILTIN_STORAGE_HINT_RE = /shard_download_failed|\.gguf\b|filesystemsyncaccesshandle/i;
const BUILTIN_DISCONNECTED_RE = /built-in engine (?:page disconnected|process exited)/i;
const SHARD_NETWORK_RE = /failed to fetch|networkerror|network error|err_internet_disconnected|err_network|err_name_not_resolved|err_connection_|err_timed_out|typeerror:\s*load failed/i;
const CONNECTION_REFUSED_RE = /connectex:\s*no connection could be made|actively refused it|\bconnection refused\b|\beconnrefused\b|\berr_connection_refused\b/i;
const HOST_NOT_FOUND_RE = /\bno such host\b|\benotfound\b|\berr_name_not_resolved\b/i;
const REQUEST_TIMEOUT_SECONDS_RE = /^request timed out after (\d+)\s*(?:s|sec|seconds?)$/i;
const REQUEST_TIMEOUT_RE = /\bcontext deadline exceeded\b|\bclient\.timeout exceeded\b|\bi\/o timeout\b|\betimedout\b|\berr_timed_out\b|^request timed out$/i;
const NETWORK_FAILURE_RE = /^\s*(?:typeerror:\s*)?(?:failed to fetch|load failed|networkerror\b.*)$|\berr_internet_disconnected\b|\berr_network_changed\b|\berr_connection_(?:reset|closed|aborted)\b|\bconnection reset by peer\b|\btls handshake timeout\b|\bdial tcp\b/i;
const HTTP_UNAUTHORIZED_RE = /^HTTP\s+(?:401|403)$/i;
const HTTP_RATE_LIMITED_RE = /^HTTP\s+429$/i;
const HTTP_UNAVAILABLE_RE = /^HTTP\s+(?:502|503|504)$/i;

function extractErrorMessage(error) {
  if (!error) return '';
  if (typeof error === 'string') return error.trim();
  if (typeof error.message === 'string') return error.message.trim();
  return String(error).trim();
}

export function formatBuiltinFailure(variant, rawError, translate = t) {
  const category = String(variant?.failure_category || '').trim();
  const requirement = String(variant?.failure_requirement || '').trim();
  const raw = extractErrorMessage(rawError);
  const withRequirement = text => requirement
    ? `${text} (${translate('agent.builtin_failure_requirement', 'Requirement')}: ${requirement})`
    : text;

  switch (category) {
    case 'storage_insufficient':
      return translate('agent.builtin_failure_storage', 'There is not enough storage for the model. Free space, then retry.');
    case 'download_network':
      return translate('agent.builtin_failure_download_network', 'Could not download the model. Check your internet connection, then retry.');
    case 'engine_process_exited':
      return translate('agent.builtin_failure_engine_disconnected', 'The built-in engine stopped unexpectedly. Press Retry to restart it.');
    case 'native_out_of_memory':
      return translate('agent.builtin_failure_native_oom', 'WaveCut confirmed that memory allocation failed while loading the model. Close GPU-heavy applications or select Q1, then retry.');
    case 'webgpu_device_lost':
      return translate('agent.builtin_failure_device_lost', 'The WebGPU device was lost while loading the model. Close GPU-heavy applications, restart or update the GPU driver, then retry.');
    case 'cache_unreadable':
      return translate('agent.builtin_failure_cache_unreadable', "One or more cached model files could not be read. Retry once; if it repeats, clear this model's cache and download it again.");
    case 'webgpu_api_missing':
      return translate('agent.builtin_failure_api', 'WebGPU is unavailable in this runtime. Use a build and system with WebGPU support, then retry.');
    case 'webgpu_adapter_unavailable':
    case 'webgpu_runtime_unsupported':
      return translate('agent.builtin_failure_runtime', 'This runtime cannot use WebGPU on the current system. Update the runtime or GPU driver, then retry.');
    case 'webgpu_feature_missing':
    case 'webgpu_attention_unsupported':
      return withRequirement(translate('agent.builtin_failure_feature', 'The GPU is missing a required WebGPU feature. Use compatible hardware or enable the feature, then retry.'));
    case 'webgpu_limit_insufficient':
      return withRequirement(translate('agent.builtin_failure_limit', 'A required WebGPU limit is too low. Use a compatible GPU or runtime, then retry.'));
    case 'model_gate_rejected':
      return translate('agent.builtin_failure_gate', 'The model did not pass the runtime requirements. Review the engine error, then retry.');
    case 'native_load_trap':
      return translate('agent.builtin_failure_native_trap', 'The native runtime stopped during model initialization. Memory exhaustion was not confirmed; the diagnostic below identifies the stage and precision mode.');
  }

  if (!raw) return '';
  if (STORAGE_EXHAUSTED_RE.test(raw)) {
    return translate('agent.builtin_failure_storage', 'There is not enough storage for the model. Free space, then retry.');
  }
  if (BUILTIN_DISCONNECTED_RE.test(raw)) {
    return translate('agent.builtin_failure_engine_disconnected', 'The built-in engine stopped unexpectedly. Press Retry to restart it.');
  }
  if (/shard_download_failed/i.test(raw) && SHARD_NETWORK_RE.test(raw)) {
    return translate('agent.builtin_failure_download_network', 'Could not download the model. Check your internet connection, then retry.');
  }
  return '';
}

export function formatFriendlyError(error, translate = t) {
  const raw = extractErrorMessage(error);
  if (!raw) return '';
  if (error?.name === 'QuotaExceededError' || STORAGE_EXHAUSTED_RE.test(raw)) {
    if (BUILTIN_STORAGE_HINT_RE.test(raw)) {
      return translate('agent.builtin_failure_storage', 'There is not enough storage for the model. Free space, then retry.');
    }
    return translate('errors.no_space', 'Not enough disk space. Free up space and try again.');
  }
  if (BUILTIN_DISCONNECTED_RE.test(raw)) {
    return translate('agent.builtin_failure_engine_disconnected', 'The built-in engine stopped unexpectedly. Press Retry to restart it.');
  }
  if (/shard_download_failed/i.test(raw) && SHARD_NETWORK_RE.test(raw)) {
    return translate('agent.builtin_failure_download_network', 'Could not download the model. Check your internet connection, then retry.');
  }
  if (CONNECTION_REFUSED_RE.test(raw)) {
    return translate('errors.connection_refused', 'Could not connect to the server. Check that the service is running and its address is reachable.');
  }
  if (HOST_NOT_FOUND_RE.test(raw)) {
    return translate('errors.host_not_found', 'Server address not found. Check the URL and your internet connection.');
  }
  const timedOutSeconds = REQUEST_TIMEOUT_SECONDS_RE.exec(raw);
  if (timedOutSeconds) {
    return translate('errors.request_timeout_seconds', 'The request timed out after {seconds}s. The service may still be busy — try again.')
      .replace('{seconds}', timedOutSeconds[1]);
  }
  if (REQUEST_TIMEOUT_RE.test(raw)) {
    return translate('errors.request_timeout', 'The request timed out. Check the connection or try again later.');
  }
  if (NETWORK_FAILURE_RE.test(raw)) {
    return translate('errors.network_unavailable', 'Network connection failed. Check your internet connection and try again.');
  }
  if (HTTP_UNAUTHORIZED_RE.test(raw)) {
    return translate('errors.http_unauthorized', 'Access denied. Check your API key or credentials.');
  }
  if (HTTP_RATE_LIMITED_RE.test(raw)) {
    return translate('errors.http_rate_limited', 'Too many requests. Wait a moment and try again.');
  }
  if (HTTP_UNAVAILABLE_RE.test(raw)) {
    return translate('errors.http_server_unavailable', 'The server is temporarily unavailable. Try again later.');
  }
  return raw;
}
