import { showToast } from './toast.js';
import { t } from '../i18n.js';

// Only identical messages from the same source share a card. Closing one
// silences that exact message for a minute, including a newly opened frame.
const alerts = new Map();
const UPDATE_MS = 1000, QUIET_MS = 60_000, MAX_MESSAGE_CHARS = 2000, MAX_OPEN_PER_SOURCE = 5;

export function showAlertToast(message, source = 'Multidex', count = 1, type = 'warning') {
  // Only the two existing alert severities are allowed. A warning dismissal
  // must never suppress a later error with the same wording.
  type = type === 'error' ? 'error' : 'warning';
  const raw = String(message ?? '');
  message = raw.length > MAX_MESSAGE_CHARS ? `${raw.slice(0, MAX_MESSAGE_CHARS)}…` : raw;
  for (const [key, item] of alerts) {
    if (!item.dismiss && item.quietUntil <= Date.now()) alerts.delete(key);
  }
  const key = JSON.stringify([source, type, message]);
  let record = alerts.get(key);
  if (record?.quietUntil > Date.now()) return;
  if (!record) {
    let openForSource = 0;
    let oldestKey = null;
    for (const [existingKey, existing] of alerts) {
      if (existing.source === source && existing.dismiss) {
        if (oldestKey === null) oldestKey = existingKey;
        openForSource++;
      }
    }
    if (openForSource >= MAX_OPEN_PER_SOURCE && oldestKey !== null) {
      const oldest = alerts.get(oldestKey);
      clearTimeout(oldest.timer);
      oldest.timer = 0;
      const dismissOldest = oldest.dismiss;
      oldest.dismiss = null;
      dismissOldest(true);
      alerts.delete(oldestKey);
    }
    record = {source, count: 0, timer: 0, dismiss: null, quietUntil: 0};
    alerts.set(key, record);
  }
  const amount = Number.isSafeInteger(count) && count > 0 ? count : 1;
  record.count = Math.min(Number.MAX_SAFE_INTEGER, record.count + amount);
  record.message = message;
  const text = () => `${source}\n${record.message}` + (record.count > 1
    ? `\n${t('toast.alert_count', 'Repeated {count} times').replace('{count}', record.count)}` : '');
  if (record.dismiss) {
    if (!record.timer) record.timer = setTimeout(() => {
      record.timer = 0; record.dismiss?.update(text());
    }, UPDATE_MS);
    return;
  }
  record.dismiss = showToast(text(), type, {sticky: true, closable: true, onDismiss() {
    clearTimeout(record.timer); record.timer = 0; record.dismiss = null;
    record.count = 0; record.quietUntil = Date.now() + QUIET_MS;
  }});
}

// An authoritative resolution differs from a user dismissal: remove the old
// card and its quiet period so a later recurrence can be announced immediately.
export function resolveAlertToast(message, source = 'Multidex', type = 'warning') {
  type = type === 'error' ? 'error' : 'warning';
  const key = JSON.stringify([source, type, message]);
  const record = alerts.get(key);
  if (!record) return;
  clearTimeout(record.timer);
  record.timer = 0;
  record.dismiss?.(true);
  alerts.delete(key);
}

export function installAlertToasts() {
  window.alert = function(message) {
    showAlertToast(arguments.length ? String(message) : '');
  };
}
