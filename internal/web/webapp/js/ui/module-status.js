import { api } from '../api.js';
import { dependencyAlertRevision, markDependencySnapshot } from '../components/package-dependencies.js';

// All shell consumers share read ordering. A slow Library/dashboard response
// must not undo a newer status already observed by a direct open or lifecycle
// poll. Keep the last successful read; a newer failed request does not erase it.
let requested = 0;
let accepted = 0;
let latest = null;
const revisions = new WeakMap();

export async function readModuleStatus() {
  const revision = ++requested;
  const dependencyRevision = dependencyAlertRevision();
  const status = await api('GET', '/api/v1/status');
  revisions.set(status, revision);
  markDependencySnapshot(status, dependencyRevision);
  if (revision > accepted) {
    accepted = revision;
    latest = status;
  }
  return currentModuleStatus(status);
}

// Resolve again after unrelated awaits (groups, localization, runtime version)
// because the supplied snapshot may have been superseded in the meantime.
export function currentModuleStatus(snapshot = latest) {
  const revision = snapshot && revisions.get(snapshot);
  return latest && (snapshot == null || (revision != null && revision < accepted)) ? latest : snapshot;
}
