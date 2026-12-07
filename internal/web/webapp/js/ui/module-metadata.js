import { formatName } from '../util.js';

// Live presentation follows accepted host status, never the newest archive or
// a label captured when a tab opened. Stable module names remain routing IDs.
let modules = null;

export function getModuleMetadata(name) {
  return modules?.get(name);
}

export function moduleMetadataSnapshot() {
  return modules ? [...modules.values()] : null;
}

export function moduleDisplayName(value) {
  const module = typeof value === 'string' ? getModuleMetadata(value) : value;
  const name = typeof value === 'string' ? value : value?.name || value?.app || '';
  return module?.display_name || formatName(name);
}

export function syncModuleMetadata(snapshot) {
  const next = new Map();
  for (const module of snapshot || []) {
    if (!module || typeof module.name !== 'string' || !module.name) continue;
    const metadata = {name: module.name};
    for (const key of ['display_name', 'description', 'version', 'type', 'icon', 'package_digest', 'group_id']) {
      metadata[key] = typeof module[key] === 'string' ? module[key] : '';
    }
    metadata.frontend = module.frontend === true;
    next.set(module.name, Object.freeze(metadata));
  }
  const names = [...new Set([...(modules?.keys() || []), ...next.keys()])]
    .filter(name => JSON.stringify(modules?.get(name)) !== JSON.stringify(next.get(name)));
  const initialized = modules !== null;
  modules = next;
  if (names.length || !initialized) {
    document.dispatchEvent(new CustomEvent('mdx:module-metadata-changed', {
      detail: {modules: moduleMetadataSnapshot(), names},
    }));
  }
  return names;
}
