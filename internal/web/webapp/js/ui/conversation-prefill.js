// Exclude cache from BEFORE this call. A static prefix evaluated in this call
// remains completed work when native generation starts reusing it, so that
// phase transition does not restart the scale. Continuations start at 0%.
export function prefillPercent(live) {
  const processed = live?.prompt_processed ?? 0, total = live?.prompt_total;
  if (live?.progress_mode !== 'exact' || !Number.isFinite(processed) || !Number.isFinite(total) || total <= 0) return null;
  const cached = Number.isFinite(live.prompt_cached) ? Math.max(0, Math.min(total, live.prompt_cached)) : 0;
  const prepared = Number.isFinite(live.prompt_prepared) ? Math.max(0, Math.min(cached, live.prompt_prepared)) : 0;
  const priorCached = cached - prepared;
  const remaining = total - priorCached;
  if (remaining === 0) return 100;
  return Math.max(0, Math.min(100, Math.round((processed - priorCached) / remaining * 100)));
}
