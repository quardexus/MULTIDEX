// SPDX-License-Identifier: BSD-3-Clause
// "Delete old versions" in the Versions dialog: the pure logic kept free of
// DOM dependencies. Archived versions are deleted only by explicit user action;
// nothing here schedules automatic pruning.

// Why the host keeps a version, as the preview and the result report it.
export const PRUNE_REASONS = {
  active: ['versions.reason_active', 'Active version'],
  latest: ['versions.reason_latest', 'Latest in its channel'],
  changed: ['versions.reason_changed', 'Changed since the preview'],
};

export function pruneReasonText(tr, reasons) {
  return (Array.isArray(reasons) ? reasons : []).map(reason => {
    const [key, fallback] = PRUNE_REASONS[reason] || [];
    return key ? tr(key, fallback) : reason;
  }).join(', ');
}

// The confirmation names exactly what the preview listed for deletion, with
// the digest the person saw. Kept versions never enter it.
export function pruneRequestItems(preview) {
  const items = Array.isArray(preview?.delete) ? preview.delete : [];
  return items.map(item => ({ version: item.version, channel: item.channel || 'stable', ...(item.sha256 ? { sha256: item.sha256 } : {}) }));
}

// When the host's answer is lost, the version list read afterwards is the
// only truth: a requested version still listed was not deleted.
export function reconcilePrune(requested, listed) {
  const present = new Set((Array.isArray(listed) ? listed : []).map(release => `${release.channel || 'stable'}/${release.version}`));
  const deleted = [], remaining = [];
  for (const item of requested || []) (present.has(`${item.channel}/${item.version}`) ? remaining : deleted).push(item);
  return { deleted, remaining };
}

export function pruneTotalSize(items) {
  return (Array.isArray(items) ? items : []).reduce((sum, item) => sum + (Number(item?.size) || 0), 0);
}

export function fillTemplate(text, values) {
  return Object.entries(values || {}).reduce((out, [name, value]) => out.split(`{${name}}`).join(String(value)), String(text));
}
