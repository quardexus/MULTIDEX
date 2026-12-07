import { showAlertToast, resolveAlertToast } from './alerts.js';
import { t } from '../i18n.js';

// Reports are host-owned observations of attempted launches. Do not infer them
// from every installed manifest: dormant apps must not generate startup noise.
const displayed = new Map();
const snapshotRevisions = new WeakMap();
let eventRevision = 0;
let installed = false;

export function dependencyAlertRevision() { return eventRevision; }

export function markDependencySnapshot(snapshot, revision) {
  if (snapshot && typeof snapshot === 'object') snapshotRevisions.set(snapshot, revision);
}

function normalizedReport(report) {
  if (!report || typeof report.name !== 'string' || !report.name || !Array.isArray(report.issues)) return null;
  const issues = report.issues.filter(issue => issue && typeof issue.name === 'string' && issue.name &&
    typeof issue.required === 'boolean' && ['missing', 'version_mismatch', 'invalid_manifest'].includes(issue.reason))
    .map(issue => ({name: issue.name, required: issue.required, reason: issue.reason,
      min_version: typeof issue.min_version === 'string' ? issue.min_version : '',
      installed_version: typeof issue.installed_version === 'string' ? issue.installed_version : ''}));
  // A malformed report is not proof that an earlier error has been resolved.
  if (issues.length !== report.issues.length) return null;
  issues.sort((a, b) => JSON.stringify(a).localeCompare(JSON.stringify(b)));
  return {name: report.name, issues};
}

function issueText(issue) {
  let text;
  if (issue.reason === 'version_mismatch') {
    text = t('dependencies.version', '{name}: requires at least {minimum}; installed {installed}')
      .replace('{minimum}', issue.min_version).replace('{installed}', issue.installed_version);
  } else if (issue.reason === 'invalid_manifest') {
    text = t('dependencies.invalid', '{name}: package metadata could not be verified');
  } else {
    text = t('dependencies.missing', '{name}: not installed');
    if (issue.min_version) text += ' ' + t('dependencies.minimum', '(requires at least {minimum})').replace('{minimum}', issue.min_version);
  }
  return '• ' + text.replace('{name}', issue.name);
}

function showReport(report) {
  report = normalizedReport(report);
  if (!report) return false;
  const previous = displayed.get(report.name) || {};
  const next = {};
  for (const required of [true, false]) {
    const issues = report.issues.filter(issue => issue.required === required);
    const severity = required ? 'error' : 'warning';
    const fingerprint = issues.length ? JSON.stringify(issues) : '';
    if (previous[severity]?.fingerprint === fingerprint) {
      next[severity] = previous[severity];
      continue;
    }
    if (previous[severity]) resolveAlertToast(previous[severity].message, report.name, severity);
    if (!issues.length) continue;
    const title = required
      ? t('dependencies.required', 'Cannot start: required packages are unavailable.')
      : t('dependencies.optional', 'Optional packages are unavailable. Some features may not work.');
    const message = title + '\n' + issues.map(issueText).join('\n');
    next[severity] = {fingerprint, message};
    showAlertToast(message, report.name, 1, severity);
  }
  if (Object.keys(next).length) displayed.set(report.name, next);
  else displayed.delete(report.name);
  return true;
}

export function showDependencySnapshot(snapshot) {
  if (!snapshot || !Array.isArray(snapshot.dependency_alerts)) return;
  const revision = snapshotRevisions.get(snapshot);
  // A delayed GET must not resurrect a dependency warning already resolved by
  // a newer event. The shell's next refresh/reconnect gets a fresh snapshot.
  if (revision != null && revision !== eventRevision) return;
  if (snapshot.dependency_alerts.some(report => !normalizedReport(report))) return;
  const present = new Set();
  for (const report of snapshot.dependency_alerts) {
    if (showReport(report)) present.add(report.name);
  }
  for (const name of displayed.keys()) if (!present.has(name)) showReport({name, issues: []});
}

export function installDependencyAlerts({listen}) {
  if (installed) return;
  installed = true;
  listen('module_dependencies', event => {
    eventRevision += 1;
    showReport(event.payload);
  });
}

export function reportDependencyError(error) {
  if (error?.code !== 'package_dependencies_missing') return false;
  const report = error.details?.dependency_report;
  const normalized = normalizedReport(report);
  if (!normalized?.issues.some(issue => issue.required)) return false;
  eventRevision += 1;
  return showReport(report);
}
