import { esc } from '../util.js';
import { t } from '../i18n.js';

const PLATFORM_LABELS = {
  windows: 'Windows',
  linux: 'Linux',
  darwin: 'macOS',
};

const CONTAINER_LABELS = {
  'docker-linux': ['development.delivery_docker_linux', 'Docker · Linux containers'],
  'docker-windows': ['development.delivery_docker_windows', 'Docker · Windows containers'],
};

function deliveryCategory(target) {
  const match = /^(windows|linux|darwin|docker-linux|docker-windows)-(amd64|arm64)$/.exec(target);
  // Keep unrecognized targets visible instead of inventing a supported category.
  return match ? match[1] : target;
}

const DEPENDENCY_LABELS = {
  node: 'Node.js',
  python: 'Python',
  php: 'PHP',
  java: 'Java',
  dotnet: '.NET',
  docker: 'Docker',
  ffmpeg: 'FFmpeg',
  git: 'Git',
  sqlite: 'SQLite',
  postgres: 'PostgreSQL',
  redis: 'Redis',
  browser: 'Browser',
};

const STACK_LABELS = {
  web: 'Web',
  static: 'Web',
  native: 'Native',
  binary: 'Binary',
  node: 'Node.js',
  python: 'Python',
  php: 'PHP',
  dotnet: '.NET',
  jvm: 'JVM',
  java: 'Java',
  go: 'Go',
  rust: 'Rust',
  cpp: 'C / C++',
  docker: 'Docker',
};

const compatibilityStates = ['compatible', 'preparation_required', 'incompatible', 'unknown'];
const sourceStates = ['included', 'external', 'omitted', 'unknown'];

function selectedMetadata(app) {
  return Array.isArray(app?.releases) && app.releases.length ? app.releases[0] : app || {};
}

function stackLabel(release, app) {
  const explicit = typeof release.stack === 'string' && release.stack.trim()
    ? release.stack.trim()
    : typeof app?.stack === 'string' && app.stack.trim()
      ? app.stack.trim()
      : '';
  if (explicit) return STACK_LABELS[explicit.toLowerCase()] || explicit;
  const provider = String(release.provider_id || app?.provider_id || '').toLowerCase().trim();
  if (provider.startsWith('multidex.')) {
    const key = provider.slice('multidex.'.length);
    if (STACK_LABELS[key]) return STACK_LABELS[key];
  }
  const mode = String(release.runtime?.mode || app?.runtime?.mode || '').toLowerCase().trim();
  return STACK_LABELS[mode] || '';
}

// This is a presentation of the host's checked result, not a second resolver.
// In particular OS-only author metadata and a stale release assessment cannot
// turn a card green. The host binds its assessment to the selected archive.
export function appCompatibility(app) {
  const release = selectedMetadata(app), assessment = release.host_compatibility;
  const bound = typeof release.sha256 === 'string' && /^[a-f0-9]{64}$/i.test(release.sha256) &&
    assessment?.package_sha256 === release.sha256 && typeof assessment.target === 'string' && assessment.target.length > 0;
  if (!bound || !compatibilityStates.includes(assessment.status)) return {status: 'unknown', message: ''};
  return {status: assessment.status, message: typeof assessment.message === 'string' ? assessment.message : '', target: assessment.target};
}

const translated = (key, fallback, tag = 'span', attributes = '') => `<${tag} data-i18n="${key}"${attributes}>${esc(t(key, fallback))}</${tag}>`;

export function renderAppBadges(app) {
  const release = selectedMetadata(app), assessment = appCompatibility(app);
  const mode = String(release.runtime?.mode || app?.runtime?.mode || '').toLowerCase().trim();
  const targets = Array.isArray(release.compatibility?.targets) ? release.compatibility.targets.filter(target => typeof target === 'string') : [];
  const rawPlatforms = targets.length ? targets.map(deliveryCategory) : normalizePlatformInput(release.platforms ?? app?.platforms);
  const platforms = rawPlatforms.length ? rawPlatforms : mode === 'web' ? ['windows', 'linux', 'darwin'] : [];
  const platformBadges = renderPlatformBadges(platforms);
  const deps = Array.isArray(release.runtime_requirements) ? release.runtime_requirements : [];
  const stack = stackLabel(release, app);
  const labels = {compatible: 'Compatible', preparation_required: 'Preparation required', incompatible: 'Incompatible', unknown: 'Not checked'};
  const source = sourceStates.includes(release.source?.status) ? release.source.status : 'unknown';
  const sourceLabels = {included: 'Included', external: 'External source', omitted: 'Not included', unknown: 'Unknown'};
  const inlineReason = assessment.status === 'incompatible' || assessment.status === 'preparation_required';
  const sourceClass = source === 'included' ? 'app-package-value app-package-value--ok' : source === 'omitted' ? 'app-package-value app-package-value--muted' : 'app-package-value';
  const groups = [
    renderBadgeGroup('package.platforms', 'Platforms', platformBadges.length ? platformBadges : [translated('package.unknown', 'Unknown', 'span', ' class="app-package-value app-package-value--muted"')], 'platforms'),
    stack ? renderBadgeGroup('development.stack', 'Stack', [`<span class="app-package-value app-package-value--stack">${esc(stack)}</span>`]) : '',
    assessment.status !== 'unknown' ? renderBadgeGroup('package.compatibility', 'This computer', [
      translated(`package.compatibility_${assessment.status}`, labels[assessment.status], 'span', ` class="app-compatibility app-compatibility--${assessment.status}"${assessment.message ? ` title="${esc(assessment.message)}"` : ''}`),
      inlineReason && assessment.message ? `<span class="app-compatibility-reason">${esc(assessment.message)}</span>` : '',
    ].filter(Boolean)) : '',
    renderBadgeGroup('package.runtime', 'Runtime', deps.map(renderDependencyBadge).filter(Boolean)),
    source !== 'unknown' ? renderBadgeGroup('package.source', 'Source code', [translated(`package.source_${source}`, sourceLabels[source], 'span', ` class="${sourceClass}"`)]) : '',
  ].filter(Boolean);
  if (release.api?.declared === true) groups.push(`<span class="app-badge app-badge--api" data-i18n-title="package.api_declared" title="${esc(t('package.api_declared', 'Declared module API'))}">API</span>`);
  const details = [];
  if (!inlineReason && assessment.message) details.push(`${translated('package.compatibility', 'This computer', 'dt')}<dd>${esc(assessment.message)}</dd>`);
  if (targets.length) details.push(`${translated('package.targets', 'Targets', 'dt')}<dd>${targets.map(esc).join(', ')}</dd>`);
  if (release.compatibility?.min_host_version) details.push(`${translated('package.min_host', 'Minimum Multidex', 'dt')}<dd>${esc(release.compatibility.min_host_version)}</dd>`);
  const features = release.compatibility?.required_features;
  if (Array.isArray(features) && features.length) details.push(`${translated('package.features', 'Required capabilities', 'dt')}<dd>${features.map(esc).join(', ')}</dd>`);
  if (details.length) groups.push(`<details class="app-package-details">${translated('chat.result_details', 'Details', 'summary')}<dl>${details.join('')}</dl></details>`);
  return `<div class="app-card-badges app-package-metadata">${groups.join('')}</div>`;
}

function renderPlatformBadges(platforms) {
  const normalized = [...new Set(platforms.flatMap(platform => normalizePlatformId(platform) === 'all' ? ['windows', 'linux', 'darwin'] : [normalizePlatformId(platform)]).filter(Boolean))];
  const order = ['windows', 'linux', 'darwin', 'docker-linux', 'docker-windows'];
  normalized.sort((a, b) => (order.includes(a) ? order.indexOf(a) : order.length) - (order.includes(b) ? order.indexOf(b) : order.length) || a.localeCompare(b));
  return normalized.map(renderPlatformBadge).filter(Boolean);
}

function normalizePlatformInput(platforms) {
  if (Array.isArray(platforms)) return platforms;
  if (typeof platforms === 'string') {
    return platforms.split(/[,\s]+/).filter(Boolean);
  }
  if (platforms && typeof platforms === 'object') {
    return Object.keys(platforms).filter(key => platforms[key]);
  }
  return [];
}

function renderPlatformBadge(platform) {
  const id = normalizePlatformId(platform);
  if (CONTAINER_LABELS[id]) {
    const [key, fallback] = CONTAINER_LABELS[id];
    return badge('platform', id, t(key, fallback), dependencyIcon('docker'), key);
  }
  const label = PLATFORM_LABELS[id] || id;
  if (!label) return '';
  return badge('platform', id, label, platformIcon(id));
}

function normalizePlatformId(platform) {
  const value = String(platform || '').toLowerCase().trim();
  const aliases = {
    mac: 'darwin',
    macos: 'darwin',
    osx: 'darwin',
    win: 'windows',
    windows: 'windows',
    linux: 'linux',
    darwin: 'darwin',
  };
  return aliases[value] || value;
}

function renderDependencyBadge(dep) {
  const id = String(dep?.id || '').toLowerCase();
  if (!id) return '';
  const label = dep.label || DEPENDENCY_LABELS[id] || id;
  const version = dep.version ? ` ${dep.version}` : '';
  const optional = dep.required === false;
  const state = dep.state === 'ready' ? translated('development.phase_ready', 'Ready') : dep.state === 'missing' ? translated('package.runtime_missing', 'Not installed') : translated('package.unknown', 'Unknown');
  const size = Number.isFinite(dep.download_size) && dep.download_size > 0 ? esc(dep.download_size < 1024 ? `${dep.download_size} B` : dep.download_size < 1048576 ? `${(dep.download_size / 1024).toFixed(1)} KiB` : `${(dep.download_size / 1048576).toFixed(1)} MiB`) : translated('package.size_unknown', 'Size unknown');
  const download = dep.state === 'missing' || dep.download_size !== undefined ? ` · ${translated('package.download_size', 'Download')}: ${size}` : '';
  return `<span class="app-runtime-requirement">${badge(optional ? 'dependency app-badge--optional' : 'dependency', id, `${label}${version}`, dependencyIcon(id))}<span class="app-runtime-state">${state}${optional ? ` · ${translated('package.optional', 'Optional')}` : ''}${download}</span></span>`;
}

function renderBadgeGroup(key, label, badges, kind = '') {
  if (!badges.length) return '';
  return `
    <div class="app-badge-group${kind ? ` app-badge-group--${kind}` : ''}">
      ${translated(key, label, 'span', ' class="app-badge-group-label"')}
      <span class="app-badge-group-items">${badges.join('')}</span>
    </div>`;
}

function badge(kind, id, label, icon, translationKey = '') {
  return `
    <span class="app-badge app-badge--${kind}" title="${esc(label)}"${translationKey ? ` data-i18n-title="${esc(translationKey)}"` : ''} data-id="${esc(id)}">
      <span class="app-badge-icon">${icon}</span>
      <span${translationKey ? ` data-i18n="${esc(translationKey)}"` : ''}>${esc(label)}</span>
    </span>`;
}

function platformIcon(id) {
  const icons = {
    windows: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M3 5.4l7.7-1v7.2H3V5.4zm8.7-1.2L21 3v8.6h-9.3V4.2zM3 12.6h7.7v7.1L3 18.6v-6zm8.7 0H21V21l-9.3-1.1v-7.3z"/></svg>',
    // A plain penguin: head with two eyes, body with a light belly, two feet.
    linux: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M7.8 6.5a4.2 4.2 0 1 1 8.4 0a4.2 4.2 0 1 1-8.4 0zM5.8 14a6.2 7.5 0 1 1 12.4 0a6.2 7.5 0 1 1-12.4 0zM6 21.2a2.7 1.25 0 1 1 5.4 0a2.7 1.25 0 1 1-5.4 0zM12.6 21.2a2.7 1.25 0 1 1 5.4 0a2.7 1.25 0 1 1-5.4 0zM8.3 15.6a3.7 4.9 0 1 0 7.4 0a3.7 4.9 0 1 0-7.4 0zM9.55 5.6a.85 .85 0 1 0 1.7 0a.85 .85 0 1 0-1.7 0zM12.75 5.6a.85 .85 0 1 0 1.7 0a.85 .85 0 1 0-1.7 0z"/></svg>',
    darwin: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M16.7 2c.1 1.2-.4 2.4-1.2 3.3-.8.9-2 1.5-3.2 1.4-.1-1.1.4-2.3 1.2-3.1C14.3 2.7 15.6 2.1 16.7 2zM20 17.2c-.5 1.2-.8 1.7-1.5 2.7-1 1.4-2.4 3.1-4.1 3.1-1.5 0-1.9-1-3.9-1s-2.5 1-4 1c-1.7 0-3-1.6-4-3-2.8-4-3.1-8.7-1.4-11.2 1.2-1.8 3.1-2.8 4.9-2.8 1.8 0 3 .9 4.5.9 1.4 0 2.3-.9 4.4-.9 1.6 0 3.3.9 4.5 2.4-4 2.2-3.3 7.9.6 8.8z"/></svg>',
    native: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M4 5h16v14H4V5zm2 2v10h12V7H6zm2 2h8v2H8V9zm0 4h5v2H8v-2z"/></svg>',
  };
  return icons[id] || genericIcon();
}

function dependencyIcon(id) {
  const icons = {
    node: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M12 2l8.7 5v10L12 22l-8.7-5V7L12 2zm0 3.1L6 8.5v7l6 3.4 6-3.4v-7l-6-3.4zm-3 5.1h2.3l3.7 5.3h-2.3L9 10.2zm4.7 0H16v5.3h-2.3v-5.3z"/></svg>',
    python: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M11.8 2c3 0 4.2.8 4.2 2.5V8H9c-2.1 0-4 1.7-4 3.8v1.7H2.8C1.7 13.5 1 12.7 1 11.6V8.4C1 6.5 2.6 5 4.5 5H8V4c0-1.1.9-2 3.8-2zM9.5 3.8c-.4 0-.7.3-.7.7s.3.7.7.7.7-.3.7-.7-.3-.7-.7-.7zM13 22c-3 0-4.2-.8-4.2-2.5V16H16c2.1 0 4-1.7 4-3.8v-1.7h1.2c1.1 0 1.8.8 1.8 1.9v3.2c0 1.9-1.6 3.4-3.5 3.4H16v1c0 1.1-.9 2-3 2zm1.5-3.2c-.4 0-.7.3-.7.7s.3.7.7.7.7-.3.7-.7-.3-.7-.7-.7z"/></svg>',
    php: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M12 5C5.9 5 1 8.1 1 12s4.9 7 11 7 11-3.1 11-7-4.9-7-11-7zm-6 9l1-5h2.8c1.6 0 2.4.8 2.1 2.2-.3 1.5-1.3 2.2-2.9 2.2H7.8L7.6 14H6zm2.1-2h1c.6 0 1-.3 1.1-.8.1-.5-.2-.8-.8-.8h-1L8.1 12zm4 2l1-5h1.6l-.3 1.5h1.5c1.2 0 1.7.6 1.5 1.7l-.4 1.8h-1.6l.3-1.6c.1-.4-.1-.6-.5-.6h-1.1l-.4 2.2h-1.6zm5.2 0l1-5H21c1.6 0 2.4.8 2.1 2.2-.3 1.5-1.3 2.2-2.9 2.2H19l-.1.6h-1.6z"/></svg>',
    docker: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M4 11h2V9H4v2zm3 0h2V9H7v2zm3 0h2V9h-2v2zm3 0h2V9h-2v2zM7 8h2V6H7v2zm3 0h2V6h-2v2zm3 0h2V6h-2v2zm-1-3h2V3h-2v2zm9 7.2c-.8.3-1.4.3-2 .1-.2 1.5-1.8 5.7-8 5.7H6.5C4 18 2 16.1 2 13.8V13h16.2c.3-.8 1-1.5 2.3-1.9l.5 1.1z"/></svg>',
    ffmpeg: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M4 5h16v14H4V5zm2 2v10h12V7H6zm2 1.5l4 3.5-4 3.5v-7zm6 0h2v7h-2v-7z"/></svg>',
    git: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M21.4 10.6L13.4 2.6a2 2 0 0 0-2.8 0l-2 2 2.1 2.1a2.3 2.3 0 0 1 2.5 3.7l2.4 2.4a2.3 2.3 0 1 1-1.4 1.4l-2.4-2.4v6.3a2.3 2.3 0 1 1-2-.1V11a2.3 2.3 0 0 1-.8-3L7 6 2.6 10.6a2 2 0 0 0 0 2.8l8 8a2 2 0 0 0 2.8 0l8-8a2 2 0 0 0 0-2.8z"/></svg>',
    sqlite: databaseIcon(),
    postgres: databaseIcon(),
    redis: databaseIcon(),
    browser: '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M3 4h18v16H3V4zm2 4v10h14V8H5zm1-2h2v1H6V6zm3 0h2v1H9V6zm3 0h2v1h-2V6z"/></svg>',
    java: genericIcon(),
    dotnet: genericIcon(),
  };
  return icons[id] || genericIcon();
}

function databaseIcon() {
  return '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M12 3c4.4 0 8 1.3 8 3v12c0 1.7-3.6 3-8 3s-8-1.3-8-3V6c0-1.7 3.6-3 8-3zm0 2C8.1 5 6 5.9 6 6s2.1 1 6 1 6-.9 6-1-2.1-1-6-1zm6 4c-1.5.7-3.6 1-6 1s-4.5-.3-6-1v2c0 .1 2.1 1 6 1s6-.9 6-1V9zm0 5c-1.5.7-3.6 1-6 1s-4.5-.3-6-1v3c0 .1 2.1 1 6 1s6-.9 6-1v-3z"/></svg>';
}

function genericIcon() {
  return '<svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor"><path d="M12 2l8 4v12l-8 4-8-4V6l8-4zm0 2.2L6 7.2v8.6l6 3 6-3V7.2l-6-3zM8 9h8v2H8V9zm0 4h8v2H8v-2z"/></svg>';
}
