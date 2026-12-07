// SPDX-License-Identifier: BSD-3-Clause
// Profile titles, their style contracts (built-in effects), and notifications.
import { normalizeTitleStyle } from './profile-avatar-effect.js';

const idPattern = /^[1-9][0-9]{0,19}$/;
const hashPattern = /^[0-9a-f]{64}$/;
const hexColorPattern = /^#(?:[0-9a-f]{3}|[0-9a-f]{6}|[0-9a-f]{8})$/i;
const PENDING_READS_STORAGE_KEY = 'mdx-profile-pending-reads:v1';
const PENDING_READS_MAX_ENTRIES = 500;
const PENDING_READS_MAX_ACCOUNTS = 20;

function defaultStorage() {
  try {
    return typeof globalThis.localStorage !== 'undefined' ? globalThis.localStorage : null;
  } catch (_) {
    return null;
  }
}

function readPendingReadsStore(storage) {
  if (!storage) return {};
  try {
    const raw = storage.getItem(PENDING_READS_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed : {};
  } catch (_) {
    return {};
  }
}

function loadPendingReadsForKey(storage, accountKey) {
  const map = new Map();
  if (!accountKey) return map;
  const bucket = readPendingReadsStore(storage)[accountKey];
  if (!bucket || typeof bucket !== 'object' || Array.isArray(bucket)) return map;
  for (const [id, ts] of Object.entries(bucket)) {
    if (!idPattern.test(id) || typeof ts !== 'string' || !Number.isFinite(Date.parse(ts))) continue;
    map.set(id, ts);
    if (map.size >= PENDING_READS_MAX_ENTRIES) break;
  }
  return map;
}

function savePendingReadsForKey(storage, accountKey, map) {
  if (!storage || !accountKey) return;
  try {
    const store = readPendingReadsStore(storage);
    if (map.size === 0) {
      delete store[accountKey];
    } else {
      const entries = Array.from(map.entries());
      const trimmed = entries.length > PENDING_READS_MAX_ENTRIES
        ? entries.slice(entries.length - PENDING_READS_MAX_ENTRIES)
        : entries;
      store[accountKey] = Object.fromEntries(trimmed);
      const keys = Object.keys(store);
      if (keys.length > PENDING_READS_MAX_ACCOUNTS) {
        for (const oldKey of keys.slice(0, keys.length - PENDING_READS_MAX_ACCOUNTS)) {
          if (oldKey !== accountKey) delete store[oldKey];
        }
      }
    }
    if (Object.keys(store).length === 0) {
      if (typeof storage.removeItem === 'function') storage.removeItem(PENDING_READS_STORAGE_KEY);
      else storage.setItem(PENDING_READS_STORAGE_KEY, '{}');
    } else {
      storage.setItem(PENDING_READS_STORAGE_KEY, JSON.stringify(store));
    }
  } catch (_) {
    // Sandboxed or full storage must never break notification state.
  }
}

export function profileEffect(value) {
  return value === 'alpha' || value === 'beta' || value === 'super_admin' || value === 'tidal' || value === 'custom' ? value : 'none';
}

function normalizeSwatch(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const out = {};
  for (const key of ['color', 'light_color', 'border_bottom', 'glow']) {
    if (typeof raw[key] !== 'string') continue;
    const val = raw[key].trim().toLowerCase();
    if (!val) continue;
    if (!hexColorPattern.test(val)) throw new Error('Invalid profile title swatch.');
    out[key] = val;
  }
  return Object.keys(out).length ? out : null;
}

function titleSortOrder(item) {
  if (item.sort_order != null) {
    if (!Number.isSafeInteger(item.sort_order) || item.sort_order < 0) throw new Error('Invalid profile title order.');
    return item.sort_order;
  }
  // Compatibility with older IAM responses: identity codes, never the display
  // name, selected title, grant date or locally chosen visual effect.
  switch (item.code) {
    case 'super_admin': return 0;
    case 'alpha': return 10;
    case 'beta': return 20;
    default: {
      const wave = /^wave([1-9])$/.exec(item.code || '');
      return wave ? 30 + Number(wave[1]) : 100;
    }
  }
}

function compareTitles(a, b) {
  if (a.sort_order !== b.sort_order) return a.sort_order < b.sort_order ? -1 : 1;
  if (a.code !== b.code) return a.code < b.code ? -1 : 1;
  // IDs can exceed Number's exact integer range. Validated positive decimal
  // strings sort numerically by length, then lexically (matching IAM).
  if (a.id.length !== b.id.length) return a.id.length - b.id.length;
  return a.id === b.id ? 0 : a.id < b.id ? -1 : 1;
}

export function normalizeAppearance(value) {
  if (value?.success && value.enabled === false) return { enabled: false, titles: [], active_title_id: null, active_title: null, revision: 0 };
  if (!value?.success || !Array.isArray(value.titles) || value.titles.length > 1000 || !Number.isSafeInteger(value.revision) || value.revision < 0) throw new Error('Invalid profile appearance.');
  const seen = new Set();
  const titles = value.titles.map(item => {
    if (typeof item?.id !== 'string' || !idPattern.test(item.id) || seen.has(item.id) || typeof item.name !== 'string' || !item.name || [...item.name].length > 160) throw new Error('Invalid profile title.');
    seen.add(item.id);
    let packageHash = null;
    if (item.package_hash != null && item.package_hash !== '') {
      if (typeof item.package_hash !== 'string' || !hashPattern.test(item.package_hash)) throw new Error('Invalid profile package hash.');
      packageHash = item.package_hash;
    }
    return {
      id: item.id,
      code: String(item.code || ''),
      name: item.name,
      description: String(item.description || '').slice(0, 4000),
      effect_key: profileEffect(item.effect_key),
      package_hash: packageHash,
      swatch: normalizeSwatch(item.swatch),
      sort_order: titleSortOrder(item),
    };
  }).sort(compareTitles);
  const active = titles.find(item => item.id === value.active_title_id) || null;
  return { enabled: true, titles, active_title_id: active?.id || null, active_title: active, revision: value.revision };
}

function normalizeAvatarPackage(value) {
  if (!value?.success || typeof value.title_id !== 'string' || !idPattern.test(value.title_id)) throw new Error('Invalid avatar package.');
  if (typeof value.package_hash !== 'string' || !hashPattern.test(value.package_hash)) throw new Error('Invalid avatar package hash.');
  // The style contract only (profile-avatar-effect.js); anything else is refused.
  const style = normalizeTitleStyle(value.style);
  if (!style) throw new Error('Invalid title style.');
  return {
    title_id: value.title_id,
    code: String(value.code || ''),
    package_hash: value.package_hash,
    style: { format: value.style.format, frame: style.frame, back: style.back, values: Object.fromEntries(style.values) },
    swatch: normalizeSwatch(value.swatch),
    cached: Boolean(value.cached),
  };
}

export function normalizeNotifications(value) {
  if (value?.success && value.enabled === false) return { enabled: false, notifications: [], unread_count: 0, next_cursor: null };
  if (!value?.success || !Array.isArray(value.notifications) || value.notifications.length > 50 || !Number.isSafeInteger(value.unread_count) || value.unread_count < 0) throw new Error('Invalid notifications.');
  if (value.next_cursor != null && (typeof value.next_cursor !== 'string' || value.next_cursor.length > 512)) throw new Error('Invalid notification cursor.');
  const seen = new Set();
  const notifications = value.notifications.map(item => {
    if (typeof item?.id !== 'string' || !idPattern.test(item.id) || seen.has(item.id) || typeof item.text !== 'string' || [...item.text].length > 4000 || !Number.isFinite(Date.parse(item.created_at)) || (item.read_at != null && !Number.isFinite(Date.parse(item.read_at)))) throw new Error('Invalid notification.');
    seen.add(item.id);
    return { id: item.id, text: item.text, created_at: item.created_at, read_at: item.read_at || null };
  });
  return { enabled: true, notifications, unread_count: value.unread_count, next_cursor: value.next_cursor || null };
}

export function normalizeInvites(value) {
  const empty = {
    enabled: false, member: false, depth: null, own_wave_name: null,
    grants_depth: null, grants_wave_name: null, online_days: 0, required_days: 7,
    unlocked: false, unlocked_at: null, invites: [],
  };
  if (value?.success && value.enabled === false) return empty;
  if (!value?.success || !Array.isArray(value.invites) || value.invites.length > 100) throw new Error('Invalid invites.');
  const requiredDays = Number.isSafeInteger(value.required_days) && value.required_days >= 1 && value.required_days <= 365 ? value.required_days : 7;
  const onlineDays = Number.isSafeInteger(value.online_days) && value.online_days >= 0 && value.online_days <= 10000 ? value.online_days : 0;
  const depth = value.depth == null ? null : (Number.isSafeInteger(value.depth) && value.depth >= 0 ? value.depth : null);
  const grantsDepth = value.grants_depth == null ? null : (Number.isSafeInteger(value.grants_depth) && value.grants_depth >= 1 ? value.grants_depth : null);
  const seen = new Set();
  const invites = value.invites.map(item => {
    const id = String(item?.id || '');
    if (!idPattern.test(id) || seen.has(id)) throw new Error('Invalid invite id.');
    const status = item.status === 'active' || item.status === 'redeemed' || item.status === 'revoked' ? item.status : null;
    if (!status) throw new Error('Invalid invite status.');
    if (!Number.isSafeInteger(item.grants_depth) || item.grants_depth < 1) throw new Error('Invalid invite depth.');
    seen.add(id);
    return {
      id,
      code: status === 'active' && typeof item.code === 'string' && item.code.trim() ? item.code.trim() : null,
      code_hint: typeof item.code_hint === 'string' ? item.code_hint.slice(0, 16) : '',
      grants_depth: item.grants_depth,
      grants_wave_name: typeof item.grants_wave_name === 'string' && item.grants_wave_name ? item.grants_wave_name.slice(0, 64) : null,
      status,
      created_at: typeof item.created_at === 'string' && Number.isFinite(Date.parse(item.created_at)) ? item.created_at : null,
      redeemed_at: typeof item.redeemed_at === 'string' && Number.isFinite(Date.parse(item.redeemed_at)) ? item.redeemed_at : null,
      redeemed_by_username: status === 'redeemed' && typeof item.redeemed_by_username === 'string' && item.redeemed_by_username ? item.redeemed_by_username.slice(0, 100) : null,
    };
  });
  return {
    enabled: true,
    member: Boolean(value.member),
    depth,
    own_wave_name: typeof value.own_wave_name === 'string' && value.own_wave_name ? value.own_wave_name.slice(0, 64) : null,
    grants_depth: grantsDepth,
    grants_wave_name: typeof value.grants_wave_name === 'string' && value.grants_wave_name ? value.grants_wave_name.slice(0, 64) : null,
    online_days: onlineDays,
    required_days: requiredDays,
    unlocked: Boolean(value.unlocked),
    unlocked_at: typeof value.unlocked_at === 'string' && Number.isFinite(Date.parse(value.unlocked_at)) ? value.unlocked_at : null,
    invites,
  };
}

export function createProfilePresentation({ request, onChange, onProfileChanged, now = Date.now, storage = defaultStorage(), selectRetryDelayMs = 200 }) {
  let identity = null, generation = 0, accountGeneration = 0, profileSync = null, selection = null;
  let committedAppearance = null, desiredSelection = { seq: 0, id: null, waiters: [] };
  let packageCache = new Map(); // key: `${title_id}:${package_hash}` -> normalized package
  let packageFlight = null;
  let cachedFlight = null;
  let pendingReads = new Map(); // notification id -> ISO timestamp awaiting backend sync
  let readSyncFlight = null;
  let readFailures = 0;
  let readRetryAt = 0;
  const emptyInbox = () => ({ notifications: [], unread_count: 0, next_cursor: null });
  const empty = () => ({
    appearance: null, activePackage: null, packageLoading: false,
    inbox: emptyInbox(), history: emptyInbox(), inboxMode: 'unread',
    invites: null, invitesLoading: false, invitesError: false,
    appearanceLoading: false, inboxLoading: false, historyLoading: false,
    appearanceError: false, inboxError: false, historyError: false,
    selectionError: false, selectionBusy: false, reading: new Set(), loaded: false,
  });
  const metadata = () => Object.fromEntries(['appearance', 'inbox', 'history', 'invites'].map(kind => [kind, { at: null, failures: 0, retryAt: 0 }]));
  const unloaded = () => ({ appearance: false, inbox: false, history: false, invites: false });
  let state = empty(), cache = metadata(), ready = unloaded(), flights = { appearance: null, inbox: null, history: null, invites: null };
  const inboxKind = () => state.inboxMode === 'history' ? 'history' : 'inbox';
  const emit = () => onChange?.({ ...state, pendingReadsCount: pendingReads.size });
  const endpoint = (path, extra = '') => `/api/v1/profile/${path}?profile_epoch=${encodeURIComponent(identity.epoch)}${extra}`;
  const belongs = account => identity && account === accountGeneration;
  const ttl = kind => state[kind]?.enabled === false || kind === 'appearance' ? 300000 : 60000;
  const fresh = kind => cache[kind].at !== null && now() - cache[kind].at < ttl(kind);
  const success = kind => { cache[kind] = { at: now(), failures: 0, retryAt: 0 }; ready[kind] = true; state[kind + 'Error'] = false; };
  // Everything a read of this kind can change on screen.
  const shown = kind => JSON.stringify(kind === 'inbox' || kind === 'history'
    ? [state.inbox, state.history, state.inboxError, state.historyError]
    : [state[kind], state[kind + 'Error'], state.loaded]);
  function invalidate(kind) { flights[kind] = null; state[kind + 'Loading'] = false; cache[kind].at = null; }
  function savePendingReads() { if (identity?.key) savePendingReadsForKey(storage, identity.key, pendingReads); }

  function pruneAndProjectNotifications(result, kind) {
    if (!result || result.enabled === false) return result;
    let pruned = false;
    if (pendingReads.size > 0) {
      if (result.unread_count === 0) {
        pendingReads.clear();
        pruned = true;
      } else {
        for (const n of result.notifications) {
          if (n.read_at && pendingReads.delete(n.id)) pruned = true;
        }
      }
      if (pruned) savePendingReads();
    }
    if (kind === 'inbox') {
      result.notifications = result.notifications.filter(n => !n.read_at && !pendingReads.has(n.id));
    } else if (pendingReads.size > 0) {
      result.notifications = result.notifications.map(n => (!n.read_at && pendingReads.has(n.id))
        ? { ...n, read_at: pendingReads.get(n.id) }
        : n);
    }
    if (pendingReads.size > 0) {
      result.unread_count = Math.max(0, result.unread_count - pendingReads.size);
    }
    return result;
  }

  function mergePendingReads(rawPending) {
    if (!rawPending || typeof rawPending !== 'object' || Array.isArray(rawPending)) return false;
    let added = 0;
    const newlyAdded = [];
    for (const [id, ts] of Object.entries(rawPending)) {
      if (!idPattern.test(id) || typeof ts !== 'string' || !Number.isFinite(Date.parse(ts))) continue;
      if (pendingReads.has(id)) continue;
      if (pendingReads.size >= PENDING_READS_MAX_ENTRIES) break;
      pendingReads.set(id, ts);
      newlyAdded.push([id, ts]);
      added++;
    }
    if (!added) return false;
    savePendingReads();
    const addedSet = new Set(newlyAdded.map(([id]) => id));
    const removedFromInbox = state.inbox.notifications.filter(n => addedSet.has(n.id)).length;
    if (removedFromInbox > 0 || state.inbox.unread_count > 0) {
      state.inbox = {
        ...state.inbox,
        notifications: removedFromInbox > 0 ? state.inbox.notifications.filter(n => !addedSet.has(n.id)) : state.inbox.notifications,
        unread_count: Math.max(0, state.inbox.unread_count - added),
      };
    }
    let updatedHistory = false;
    const nextHistory = state.history.notifications.map(n => {
      if (!n.read_at && addedSet.has(n.id)) {
        updatedHistory = true;
        return { ...n, read_at: pendingReads.get(n.id) };
      }
      return n;
    });
    if (updatedHistory || state.history.unread_count > 0) {
      state.history = {
        ...state.history,
        notifications: updatedHistory ? nextHistory : state.history.notifications,
        unread_count: Math.max(0, state.history.unread_count - added),
      };
    }
    return true;
  }

  function flushPendingReads({ force = false } = {}) {
    if (!identity || pendingReads.size === 0) return Promise.resolve();
    if (!force && now() < readRetryAt) return Promise.resolve();
    if (readSyncFlight && readSyncFlight.account === accountGeneration) {
      if (force) readSyncFlight.recheck = true;
      return readSyncFlight.promise;
    }
    const flight = { account: accountGeneration, recheck: false, promise: null };
    readSyncFlight = flight;
    const valid = () => belongs(flight.account) && readSyncFlight === flight;
    flight.promise = (async () => {
      let changed = false;
      try {
        do {
          flight.recheck = false;
          let anyFailed = false;
          let anyConfirmed = false;
          for (const id of Array.from(pendingReads.keys())) {
            if (!valid()) return;
            if (!pendingReads.has(id)) continue;
            let settled = false;
            for (let attempt = 0; attempt < 2; attempt++) {
              if (!valid()) return;
              const token = generation;
              try {
                await request('POST', endpoint('notifications/read'), { id });
                if (!valid()) return;
                pendingReads.delete(id);
                savePendingReads();
                readFailures = 0;
                readRetryAt = 0;
                anyConfirmed = true;
                changed = true;
                settled = true;
                break;
              } catch (error) {
                if (!valid()) return;
                if (attempt === 0 && (token !== generation || error?.code === 'profile_changed')) {
                  if (token === generation) await reconcileProfile();
                  continue;
                }
                if (error?.status === 404 || error?.status === 400 || error?.status === 422) {
                  pendingReads.delete(id);
                  savePendingReads();
                  changed = true;
                  settled = true;
                  break;
                }
                anyFailed = true;
                settled = true;
                break;
              }
            }
            if (!settled) anyFailed = true;
            if (anyFailed) break;
          }
          if (!valid()) return;
          if (anyFailed) {
            readFailures++;
            readRetryAt = now() + Math.min(300000, 15000 * 2 ** Math.min(readFailures - 1, 5));
            break;
          }
          if (anyConfirmed) {
            cache.inbox.at = null;
            cache.history.at = null;
          }
        } while (valid() && (flight.recheck || pendingReads.size > 0));
      } finally {
        if (valid()) {
          readSyncFlight = null;
          if (changed) emit();
        }
      }
    })();
    return flight.promise;
  }

  function pruneMemoryPackages(appearance) {
    if (!appearance || appearance.enabled === false) return;
    const validKeys = new Set();
    for (const item of appearance.titles || []) {
      if (item.package_hash) validKeys.add(`${item.id}:${item.package_hash}`);
    }
    for (const key of Array.from(packageCache.keys())) {
      if (!validKeys.has(key)) packageCache.delete(key);
    }
  }

  async function fetchPackageForTitle(title, account) {
    if (!title || !title.package_hash || !belongs(account)) return null;
    const key = `${title.id}:${title.package_hash}`;
    const memHit = packageCache.get(key);
    if (memHit) return memHit;
    if (cachedFlight && cachedFlight.account === account) {
      await cachedFlight.promise;
      if (!belongs(account)) return null;
      const hydrated = packageCache.get(key);
      if (hydrated) return hydrated;
    }
    // The optimistic switch may already be fetching this package: join it.
    if (packageFlight && packageFlight.account === account && packageFlight.key === key && packageFlight.promise) {
      await packageFlight.promise;
      if (!belongs(account)) return null;
      const joined = packageCache.get(key);
      if (joined) return joined;
    }
    for (let attempt = 0; attempt < 2; attempt++) {
      if (!belongs(account)) return null;
      const token = generation;
      try {
        const raw = await request('GET', endpoint('appearance/package', `&title_id=${encodeURIComponent(title.id)}&hash=${encodeURIComponent(title.package_hash)}`));
        if (!belongs(account)) return null;
        if (token !== generation) { if (attempt === 0) continue; return null; }
        const pkg = normalizeAvatarPackage(raw);
        if (pkg.title_id !== title.id || pkg.package_hash !== title.package_hash) return null;
        packageCache.set(key, pkg);
        return pkg;
      } catch (error) {
        if (!belongs(account)) return null;
        if (attempt === 0 && (token !== generation || error?.code === 'profile_changed')) {
          if (token === generation) await reconcileProfile();
          continue;
        }
        if (error?.status === 404) packageCache.delete(key);
        return null;
      }
    }
    return null;
  }

  function ensureActivePackage() {
    if (!identity) {
      state.activePackage = null;
      state.packageLoading = false;
      packageFlight = null;
      return Promise.resolve();
    }
    const active = state.appearance?.enabled !== false ? state.appearance?.active_title : null;
    if (!active || !active.package_hash) {
      packageFlight = null;
      const changed = state.activePackage !== null || state.packageLoading;
      state.activePackage = null;
      state.packageLoading = false;
      if (changed) emit();
      return Promise.resolve();
    }
    const key = `${active.id}:${active.package_hash}`;
    if (state.activePackage?.title_id === active.id && state.activePackage?.package_hash === active.package_hash) {
      state.packageLoading = false;
      return Promise.resolve();
    }
    const memHit = packageCache.get(key);
    if (memHit) {
      packageFlight = null;
      state.activePackage = memHit;
      state.packageLoading = false;
      emit();
      return Promise.resolve();
    }
    if (packageFlight && packageFlight.account === accountGeneration && packageFlight.key === key) {
      return packageFlight.promise;
    }
    // Clear stale package of another title/version while fetching the new one.
    state.activePackage = null;
    state.packageLoading = true;
    const flight = { account: accountGeneration, key, titleId: active.id, hash: active.package_hash, promise: null };
    packageFlight = flight;
    emit();
    const valid = () => belongs(flight.account) && packageFlight === flight;
    flight.promise = (async () => {
      try {
        if (cachedFlight && cachedFlight.account === flight.account) {
          await cachedFlight.promise;
          if (!valid()) return;
          const hydrated = packageCache.get(flight.key);
          if (hydrated) {
            if (state.appearance?.active_title?.id === flight.titleId && state.appearance?.active_title?.package_hash === flight.hash) {
              state.activePackage = hydrated;
            }
            return;
          }
        }
        for (let attempt = 0; attempt < 2; attempt++) {
          if (!valid()) return;
          const token = generation;
          try {
            const raw = await request('GET', endpoint('appearance/package', `&title_id=${encodeURIComponent(flight.titleId)}&hash=${encodeURIComponent(flight.hash)}`));
            if (!valid()) return;
            if (token !== generation) { if (attempt === 0) continue; return; }
            const pkg = normalizeAvatarPackage(raw);
            if (pkg.title_id !== flight.titleId || pkg.package_hash !== flight.hash) return;
            packageCache.set(flight.key, pkg);
            if (state.appearance?.active_title?.id === flight.titleId && state.appearance?.active_title?.package_hash === flight.hash) {
              state.activePackage = pkg;
            }
            return;
          } catch (error) {
            if (!valid()) return;
            if (attempt === 0 && (token !== generation || error?.code === 'profile_changed')) {
              if (token === generation) await reconcileProfile();
              continue;
            }
            if (error?.status === 404) {
              packageCache.delete(flight.key);
              state.activePackage = null;
            }
            return;
          }
        }
      } finally {
        if (valid()) {
          packageFlight = null;
          state.packageLoading = false;
          emit();
        }
      }
    })();
    return flight.promise;
  }

  function loadCached() {
    if (!identity) return Promise.resolve();
    const account = accountGeneration;
    const flight = { account, promise: null };
    cachedFlight = flight;
    flight.promise = (async () => {
      try {
        for (let attempt = 0; attempt < 2; attempt++) {
          if (!belongs(account)) return;
          const token = generation;
          try {
            const raw = await request('GET', endpoint('appearance/cached'));
            if (!belongs(account)) return;
            if (!raw?.success) return;
            let changed = false;
            const mergedPending = mergePendingReads(raw.pending_reads);
            if (mergedPending) changed = true;
            if (raw.cached) {
              let fallbackActivePkg = null;
              if (Array.isArray(raw.packages)) {
                for (const item of raw.packages) {
                  try {
                    const pkg = normalizeAvatarPackage(item);
                    packageCache.set(`${pkg.title_id}:${pkg.package_hash}`, pkg);
                  } catch (_) { /* ignore malformed disk cache entry */ }
                }
              }
              if (raw.active_package) {
                try {
                  const pkg = normalizeAvatarPackage(raw.active_package);
                  packageCache.set(`${pkg.title_id}:${pkg.package_hash}`, pkg);
                  fallbackActivePkg = pkg;
                } catch (_) { /* ignore malformed disk cache */ }
              }
              if (raw.appearance && !state.loaded && !state.appearance) {
                try {
                  state.appearance = normalizeAppearance(raw.appearance);
                  committedAppearance = state.appearance;
                  changed = true;
                } catch (_) { /* ignore */ }
              }
              const active = state.appearance?.enabled !== false ? state.appearance?.active_title : null;
              if (active?.package_hash) {
                const hit = packageCache.get(`${active.id}:${active.package_hash}`);
                if (hit && (state.activePackage?.title_id !== hit.title_id || state.activePackage?.package_hash !== hit.package_hash)) {
                  state.activePackage = hit;
                  state.packageLoading = false;
                  if (packageFlight?.key === `${active.id}:${active.package_hash}`) packageFlight = null;
                  changed = true;
                }
              } else if (!state.loaded && fallbackActivePkg && !state.activePackage) {
                state.activePackage = fallbackActivePkg;
                changed = true;
              }
            }
            if (cachedFlight === flight) cachedFlight = null;
            if (changed) {
              emit();
              if (raw.cached) void ensureActivePackage();
            }
            if (mergedPending && pendingReads.size > 0) void flushPendingReads();
            return;
          } catch (error) {
            if (!belongs(account)) return;
            if (attempt === 0 && (token !== generation || error?.code === 'profile_changed')) {
              if (token === generation) await reconcileProfile();
              continue;
            }
            // Optional fast-path: older hosts/mocks may not expose /appearance/cached.
            return;
          }
        }
      } finally {
        if (cachedFlight === flight) cachedFlight = null;
      }
    })();
    return flight.promise;
  }

  function reconcileProfile() {
    if (profileSync) return profileSync;
    const pending = Promise.resolve().then(() => onProfileChanged?.());
    profileSync = pending;
    return pending.finally(() => {
      if (profileSync === pending) {
        profileSync = null;
        if (identity) {
          void load('appearance');
          void load(inboxKind());
          if (state.invites !== null) void load('invites');
          if (pendingReads.size > 0) void flushPendingReads();
        }
      }
    });
  }

  function load(kind, { force = false, append = false, reconcileSelection = false } = {}) {
    if (!identity || (kind === 'appearance' && state.selectionBusy && !reconcileSelection) || (append && !state[kind].next_cursor)) return Promise.resolve();
    if (flights[kind]) return flights[kind].promise;
    if (!append && !force && (fresh(kind) || now() < cache[kind].retryAt)) return Promise.resolve();
    const flight = { account: accountGeneration, promise: null }, cursor = append ? state[kind].next_cursor : null;
    // Data already on screen refreshes silently and renders once, only if the answer changes it.
    const quiet = !append && !force && ready[kind], before = quiet ? shown(kind) : '';
    flights[kind] = flight;
    if (!quiet) { state[kind + 'Loading'] = true; emit(); }
    const valid = () => belongs(flight.account) && flights[kind] === flight;
    flight.promise = (async () => {
      try {
        // Only safe reads are retried, once, after a changed token epoch. Multiple
        // components share the profile refresh; mutations are never replayed.
        for (let attempt = 0; attempt < 2; attempt++) {
          if (!valid()) return;
          const token = generation;
          try {
            const path = kind === 'appearance' ? 'appearance' : kind === 'invites' ? 'invites' : 'notifications';
            const extra = (kind === 'inbox' || kind === 'history') ? `&limit=20&unread_only=${kind === 'inbox' ? '1' : '0'}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}` : '';
            const raw = await request('GET', endpoint(path, extra));
            if (!valid()) return;
            if (token !== generation) { if (attempt === 0) continue; throw new Error('Profile changed while loading.'); }
            const result = kind === 'appearance'
              ? normalizeAppearance(raw)
              : kind === 'invites'
                ? normalizeInvites(raw)
                : pruneAndProjectNotifications(normalizeNotifications(raw), kind);
            if (append) {
              const seen = new Set(state[kind].notifications.map(n => n.id));
              result.notifications = [...state[kind].notifications, ...result.notifications.filter(n => !seen.has(n.id))].slice(0, 500);
              if (result.next_cursor === cursor || result.notifications.length === 500) result.next_cursor = null;
            }
            state[kind] = result; success(kind);
            if (kind === 'appearance') {
              committedAppearance = result;
              state.loaded = true;
              pruneMemoryPackages(result);
              void ensureActivePackage();
            } else if (kind === 'inbox' || kind === 'history') {
              const other = kind === 'inbox' ? 'history' : 'inbox';
              state[other] = { ...state[other], enabled: result.enabled, unread_count: result.unread_count };
            }
            return;
          } catch (error) {
            if (!valid()) return;
            if (attempt === 0 && (token !== generation || error?.code === 'profile_changed')) {
              if (token === generation) await reconcileProfile();
              continue;
            }
            if (error?.status === 404 || error?.code === 'profile_service_disabled') {
              state[kind] = kind === 'appearance'
                ? normalizeAppearance({ success: true, enabled: false })
                : kind === 'invites'
                  ? normalizeInvites({ success: true, enabled: false })
                  : normalizeNotifications({ success: true, enabled: false });
              if (kind === 'appearance') { state.activePackage = null; packageFlight = null; }
              success(kind); return;
            }
            throw error;
          }
        }
      } catch (_) {
        if (valid()) {
          state[kind + 'Error'] = true;
          const meta = cache[kind]; meta.failures++;
          meta.retryAt = now() + Math.min(300000, 15000 * 2 ** Math.min(meta.failures - 1, 5));
        }
      } finally { if (valid()) { flights[kind] = null; state[kind + 'Loading'] = false; if (!quiet || shown(kind) !== before) emit(); } }
    })();
    return flight.promise;
  }

  return {
    get state() { const kind = inboxKind(); return { ...state, inbox: state[kind], inboxLoading: state[kind + 'Loading'], inboxReady: ready[kind], inboxError: state[kind + 'Error'], pendingReadsCount: pendingReads.size }; },
    sync(next) {
      if (identity?.key === next?.key && identity?.epoch === next?.epoch) return false;
      const sameAccount = Boolean(identity && next && identity.key === next.key);
      identity = next; generation++;
      // Session generations rotate on ordinary token refresh. Keep this
      // account's rendered cache/menu, while every old response remains fenced.
      if (!sameAccount) {
        accountGeneration++;
        state = empty();
        cache = metadata();
        ready = unloaded();
        flights = { appearance: null, inbox: null, history: null, invites: null };
        packageCache = new Map();
        packageFlight = null;
        cachedFlight = null;
        pendingReads = next?.key ? loadPendingReadsForKey(storage, next.key) : new Map();
        readSyncFlight = null;
        readFailures = 0;
        readRetryAt = 0;
        committedAppearance = null;
        for (const resolve of desiredSelection.waiters) resolve(false);
        desiredSelection = { seq: desiredSelection.seq + 1, id: null, waiters: [] };
        selection = null;
      }
      emit();
      if (identity && !profileSync) {
        if (!sameAccount) void loadCached();
        void load('appearance');
        void load(inboxKind());
        if (pendingReads.size > 0) void flushPendingReads();
      }
      return !sameAccount;
    },
    refresh({ force = false, invites = false } = {}) {
      if (force) state.selectionError = false;
      const inboxTask = pendingReads.size > 0
        ? flushPendingReads({ force }).then(() => load(inboxKind(), { force }))
        : load(inboxKind(), { force });
      const tasks = [load('appearance', { force }), inboxTask];
      if (invites || state.invites !== null) tasks.push(load('invites', { force }));
      return Promise.all(tasks);
    },
    loadInvites({ force = false } = {}) { return load('invites', { force }); },
    syncPendingReads(opts) { return flushPendingReads(opts); },
    more() { return load(inboxKind(), { append: true }); },
    viewNotifications(mode) {
      if (mode !== 'unread' && mode !== 'history') return Promise.resolve();
      const prevKind = inboxKind();
      state.inboxMode = mode;
      const nextKind = inboxKind();
      if (nextKind !== prevKind && state[nextKind].enabled == null && state[prevKind].enabled != null) {
        state[nextKind] = {
          ...state[nextKind],
          enabled: state[prevKind].enabled,
          unread_count: state[prevKind].unread_count,
        };
      }
      emit();
      return load(nextKind);
    },
    select(id) {
      if (!identity || !state.appearance?.enabled || (id !== null && !state.appearance.titles.some(t => t.id === id))) {
        return Promise.resolve(false);
      }
      if (!committedAppearance) committedAppearance = state.appearance;
      const nextTitle = id === null ? null : (state.appearance.titles.find(t => t.id === id) || null);
      const nextId = nextTitle ? nextTitle.id : null;
      if (selection && state.selectionBusy && desiredSelection.id === nextId) {
        return new Promise(resolve => desiredSelection.waiters.push(resolve));
      }

      // Apply the selected title & effect immediately (0ms) so the UI feels instant.
      state.appearance = {
        ...state.appearance,
        active_title_id: nextId,
        active_title: nextTitle,
      };
      state.selectionError = false;
      state.selectionBusy = true;

      if (!nextTitle || !nextTitle.package_hash) {
        packageFlight = null;
        state.activePackage = null;
        state.packageLoading = false;
      } else {
        const hit = packageCache.get(`${nextTitle.id}:${nextTitle.package_hash}`);
        if (hit) {
          packageFlight = null;
          state.activePackage = hit;
          state.packageLoading = false;
        } else {
          state.activePackage = null;
        }
      }

      const seq = ++desiredSelection.seq;
      const resultPromise = new Promise(resolve => {
        if (desiredSelection.id !== nextId) {
          for (const prevResolve of desiredSelection.waiters) prevResolve(false);
          desiredSelection.waiters = [];
        }
        desiredSelection.id = nextId;
        desiredSelection.waiters.push(resolve);
      });
      emit();
      if (nextTitle?.package_hash && !packageCache.get(`${nextTitle.id}:${nextTitle.package_hash}`)) {
        void ensureActivePackage();
      }
      if (selection) return resultPromise;

      const MAX_RETRIES = 3;
      const operation = { account: accountGeneration };
      selection = operation;
      const valid = () => belongs(operation.account) && selection === operation;
      const delayRetry = () => selectRetryDelayMs > 0
        ? new Promise(r => setTimeout(r, selectRetryDelayMs))
        : Promise.resolve();
      const settleWaiters = (targetSeq, ok) => {
        if (desiredSelection.seq !== targetSeq) return;
        const waiters = desiredSelection.waiters.splice(0);
        for (const r of waiters) r(ok);
      };
      const fetchCommitted = async () => {
        for (let a = 0; a < 2; a++) {
          if (!valid()) return null;
          const token = generation;
          try {
            const raw = await request('GET', endpoint('appearance'));
            if (!valid()) return null;
            if (token !== generation) { if (a === 0) continue; return null; }
            const norm = normalizeAppearance(raw);
            committedAppearance = norm;
            return norm;
          } catch (err) {
            if (!valid()) return null;
            if (a === 0 && (token !== generation || err?.code === 'profile_changed')) {
              if (token === generation) await reconcileProfile();
              continue;
            }
            return null;
          }
        }
        return null;
      };

      (async () => {
        try {
          while (valid()) {
            const targetSeq = desiredSelection.seq;
            const targetId = desiredSelection.id;
            let committedResult = null;
            let lastLatest = null;

            for (let attempt = 0; attempt <= MAX_RETRIES; attempt++) {
              if (!valid() || desiredSelection.seq !== targetSeq) break;
              const expectedRevision = committedAppearance?.revision ?? state.appearance.revision ?? 0;
              try {
                const res = normalizeAppearance(await request('POST', endpoint('appearance'), {
                  title_id: targetId,
                  expected_revision: expectedRevision,
                }));
                if (!valid()) return;
                committedAppearance = res;
                pruneMemoryPackages(res);
                committedResult = res;
                break;
              } catch (error) {
                if (!valid()) return;
                if (desiredSelection.seq !== targetSeq) break;
                if (error?.code === 'profile_changed') {
                  const prevGen = generation;
                  await reconcileProfile();
                  if (!valid() || desiredSelection.seq !== targetSeq) break;
                  if (generation === prevGen) break;
                } else {
                  // The outcome is unknown (lost reply, 5xx, 409): read the saved title before
                  // any retry, so a POST that already committed is never replayed.
                  lastLatest = await fetchCommitted();
                  if (!valid()) return;
                  if (desiredSelection.seq !== targetSeq) break;
                  if (lastLatest && lastLatest.enabled !== false && lastLatest.active_title_id === targetId) {
                    pruneMemoryPackages(lastLatest);
                    committedResult = lastLatest;
                    break;
                  }
                  // The menu shows the account's current titles at once; a title it no longer has ends the attempt.
                  if (lastLatest && lastLatest.enabled !== false) {
                    const target = targetId === null ? null : lastLatest.titles.find(t => t.id === targetId);
                    pruneMemoryPackages(lastLatest);
                    success('appearance');
                    if (targetId !== null && !target) break;
                    state.appearance = { ...lastLatest, active_title_id: targetId, active_title: target };
                    emit();
                  }
                }
                if (attempt < MAX_RETRIES && valid() && desiredSelection.seq === targetSeq) {
                  await delayRetry();
                }
              }
            }

            if (!valid()) return;
            if (desiredSelection.seq !== targetSeq) {
              // Superseded by a newer user selection; loop to persist latest choice.
              continue;
            }

            if (committedResult) {
              const activeTitle = committedResult.enabled !== false ? committedResult.active_title : null;
              let nextPkg = null;
              if (activeTitle?.package_hash) {
                const hit = packageCache.get(`${activeTitle.id}:${activeTitle.package_hash}`);
                nextPkg = hit || await fetchPackageForTitle(activeTitle, operation.account);
              }
              if (!valid()) return;
              if (desiredSelection.seq !== targetSeq) continue;
              state.appearance = committedResult;
              state.activePackage = nextPkg;
              packageFlight = null;
              state.packageLoading = false;
              state.selectionError = false;
              success('appearance');
              selection = null;
              state.selectionBusy = false;
              emit();
              settleWaiters(targetSeq, true);
              return;
            }

            // All attempts failed: reuse the last authoritative read, or read once now.
            const latest = lastLatest || await fetchCommitted();
            if (!valid()) return;
            if (desiredSelection.seq !== targetSeq) continue;
            const acceptedOnServer = Boolean(
              latest && latest.enabled !== false && latest.active_title_id === targetId
            );
            const fallbackAppearance = latest || committedAppearance || state.appearance;
            const activeTitle = fallbackAppearance?.enabled !== false ? fallbackAppearance?.active_title : null;
            let nextPkg = null;
            if (activeTitle?.package_hash) {
              const hit = packageCache.get(`${activeTitle.id}:${activeTitle.package_hash}`);
              nextPkg = hit || await fetchPackageForTitle(activeTitle, operation.account);
            }
            if (!valid()) return;
            if (desiredSelection.seq !== targetSeq) continue;
            state.appearance = fallbackAppearance;
            state.activePackage = nextPkg;
            packageFlight = null;
            state.packageLoading = false;
            if (acceptedOnServer) {
              state.selectionError = false;
              cache.appearance = { at: now(), failures: 0, retryAt: 0 };
              state.appearanceError = false;
            } else {
              state.selectionError = true;
            }
            selection = null;
            state.selectionBusy = false;
            emit();
            settleWaiters(targetSeq, acceptedOnServer);
            return;
          }
        } finally {
          if (selection === operation && belongs(operation.account)) {
            selection = null;
            state.selectionBusy = false;
            for (const r of desiredSelection.waiters.splice(0)) r(false);
            emit();
          }
        }
      })();

      return resultPromise;
    },
    read(id) {
      if (!identity || !idPattern.test(String(id || ''))) return Promise.resolve();
      if (pendingReads.has(id)) return flushPendingReads({ force: true });
      const knownUnread = state.inbox.notifications.some(n => n.id === id && !n.read_at)
        || state.history.notifications.some(n => n.id === id && !n.read_at);
      if (!knownUnread) return Promise.resolve();

      const readAt = new Date(now()).toISOString();
      pendingReads.set(id, readAt);
      savePendingReads();

      const nextInboxList = state.inbox.notifications.filter(n => n.id !== id);
      state.inbox = {
        ...state.inbox,
        notifications: nextInboxList,
        unread_count: Math.max(0, state.inbox.unread_count - 1),
      };
      let historyChanged = false;
      const nextHistoryList = state.history.notifications.map(n => {
        if (n.id === id && !n.read_at) {
          historyChanged = true;
          return { ...n, read_at: readAt };
        }
        return n;
      });
      state.history = {
        ...state.history,
        notifications: historyChanged ? nextHistoryList : state.history.notifications,
        unread_count: Math.max(0, state.history.unread_count - 1),
      };

      invalidate('inbox');
      invalidate('history');
      emit();
      return flushPendingReads({ force: true });
    },
  };
}
