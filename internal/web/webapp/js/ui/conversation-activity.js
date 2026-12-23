// Activity records the model's choice. It never selects a provider or grants
// permission; historical snapshots without this field stay unlabelled.
export function activityKey(activity) {
  if (['build.create', 'build.edit'].includes(activity?.mode) && !activity.branch) {
    return activity.mode.replace('.', ':');
  }
  const mode = ['answer', 'control', 'build'].includes(activity?.mode) ? activity.mode : '';
  if (!mode) return '';
  const branch = mode === 'build' && ['create', 'edit'].includes(activity.branch) ? activity.branch : '';
  return `${mode}:${branch}`;
}

export function activityTimeline(turn, previous, durable) {
  const steps = new Map(), done = step => step.state === 'completed' && step.receipt?.ok === true && !step.receipt.may_have_executed &&
    Number.isSafeInteger(step.revision) && step.revision > 0 && step.revision <= durable;
  for (const step of turn.steps || []) {
    if (step.request?.tool !== 'activity.set' || step.intent?.capability !== 'activity.set' || !done(step)) continue;
    const key = activityKey(step.receipt.result);
    if (!key) continue;
    steps.set(step.id, {activity: step.receipt.result, changed: previous !== key});
    previous = key;
  }
  const key = activityKey(turn.activity);
  const rowChanged = !steps.size && !!key && key !== previous;
  // Without activity.set the host switches the mode when a plan is finished: the label belongs after that step.
  const after = rowChanged ? (turn.steps || []).find(step => step.request?.tool === 'projects.plan' && done(step))?.id || '' : '';
  if (!steps.size && key) previous = key;
  return {steps, rowChanged, after, previous, stamp: [...steps].map(([id, item]) => `${id}:${activityKey(item.activity)}:${item.changed}`).join('|') + after};
}

export function renderActivity(row, activity, t, changed = true) {
  const key = activityKey(activity), hidden = !key || !changed;
  if (row.activity.classList.contains('hidden') !== hidden) row.activity.classList.toggle('hidden', hidden);
  if (hidden) return;
  const [mode, branch] = key.split(':');
  const label = t(`agent.mode_${mode}`) + (branch ? ` · ${t(`agent.mode_${branch}`)}` : '');
  if (row.activityChip.textContent !== label) row.activityChip.textContent = label;
  const className = `agent-mode-chip agent-mode-chip--mode-${mode}`;
  if (row.activityChip.className !== className) row.activityChip.className = className;
}
