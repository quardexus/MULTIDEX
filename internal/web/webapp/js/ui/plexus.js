// The Plexus page: the owner's devices as one contour.
import { api, listen } from '../api.js';
import { currentLang, t } from '../i18n.js';
import { currentSection, showSection } from '../router.js';
import { showToast } from '../components/toast.js';
import { confirmDialog } from './confirm-dialog.js';
import { choose, form, showText } from './plexus-dialogs.js';

const BASE = '/api/v1/plexus';
const RIGHTS = [
  ['command', 'plexus.right_command', 'Gives orders to the other devices'],
  ['execute', 'plexus.right_execute', 'Carries out orders of the other devices'],
  ['compute', 'plexus.right_compute', 'Lends its models'],
  ['approve', 'plexus.right_approve', 'Confirms dangerous actions'],
  ['read', 'plexus.right_read', 'Sees the records of the contour'],
];
const STATES = {
  open: ['plexus.state_open', 'Waits for the device'],
  approval: ['plexus.state_approval', 'Needs confirmation'],
  unknown: ['agent.schedule_logs_unknown', 'Outcome unknown'],
  ok: ['security.done', 'Done'],
  repeat: ['plexus.state_repeat', 'Already done before'],
  failed: ['development.phase_failed', 'Failed'],
  news: ['plexus.state_news', 'Not executed: something changed'],
  conflict: ['plexus.state_conflict', 'Not executed: step name is taken'],
  expired: ['permissions.expired', 'Expired'],
  denied: ['plexus.state_denied', 'Refused'],
  absent: ['plexus.state_absent', 'Did not happen'],
  reverted: ['plexus.state_reverted', 'Undone by an older copy'],
  recalled: ['plexus.state_recalled', 'Withdrawn'],
  waiting: ['plexus.task_waiting', 'Waits for a device with a model'],
  running: ['agent.plan_in_progress', 'In progress'],
  done: ['security.done', 'Done'],
  cancelled: ['development.phase_cancelled', 'Cancelled'],
};
const GOOD = new Set(['ok', 'repeat', 'done']);
const BAD = new Set(['failed', 'unknown', 'denied', 'conflict', 'reverted']);
const WHERE = [
  ['', 'plexus.where_any', 'Any model'],
  ['here', 'plexus.this_device', 'This device'],
  ['contour', 'plexus.where_contour', 'My own hardware'],
  ['cloud', 'plexus.where_cloud', 'Cloud'],
];

let settings = null;
let status = null;
let drawn = '';
let loading = 0;
let timer = null;
let expanded = new Set();
let offered = ''; // models of the other devices, as the chat knows them
let lastUsed = ''; // a disabled control loses the focus before the page is drawn anew

const text = ([key, fallback]) => t(key, fallback);

function el(tag, className = '', ...children) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  node.append(...children.filter(child => child !== null && child !== undefined && child !== ''));
  return node;
}

function button(label, key, run, kind = '') {
  const node = el('button', `btn btn--sm${kind ? ` btn--${kind}` : ''}`, label);
  node.type = 'button';
  node.dataset.focus = key;
  node.addEventListener('click', async () => {
    lastUsed = key;
    node.disabled = true;
    try { await run(node); } catch (error) { showToast(error.message, 'error'); }
    finally { node.disabled = false; }
  });
  return node;
}

export function ago(value, now = Date.now()) {
  const at = typeof value === 'number' ? value : Date.parse(value || '');
  if (!at || at < 0) return '';
  const seconds = Math.round((at - now) / 1000);
  const [size, unit] = Math.abs(seconds) < 60 ? [1, 'second'] : Math.abs(seconds) < 3600 ? [60, 'minute']
    : Math.abs(seconds) < 86400 ? [3600, 'hour'] : [86400, 'day'];
  return new Intl.RelativeTimeFormat(currentLang(), { numeric: 'auto', style: 'short' }).format(Math.round(seconds / size), unit);
}

// describeCall names an order the way it is written, without its arguments.
export function describeCall(call) {
  const args = call?.args || {};
  if (call?.tool === 'plexus.install') return `${args.app || ''} ${args.version || ''}`.trim();
  if (call?.tool === 'apps.call') return `${args.app}.${args.tool}`;
  if (call?.tool === 'host.call' || call?.tool === 'main_agent.call') return [args.action, args.arguments?.app].filter(Boolean).join(' ');
  return [call?.tool, args.app].filter(Boolean).join(' ');
}

// attention counts what only a person can settle.
export function attention(current) {
  if (!current) return 0;
  return (current.requests?.length || 0) + current.contours.reduce((sum, c) => sum + decisions(c).length + (c.behind ? 1 : 0), 0);
}

function decisions(c) {
  const self = c.nodes.find(d => d.self);
  if (!self?.rights?.includes('approve')) return [];
  return c.open.filter(i => i.state === 'unknown' || i.state === 'approval' && i.by !== self.id);
}

const post = (path, body = {}) => api('POST', BASE + path, body);
const tool = (name, args) => api('POST', `${BASE}/tools/${name}`, args, 0);

export async function loadPlexus() {
  const turn = ++loading;
  try {
    const nextSettings = await api('GET', `${BASE}/settings`);
    const nextStatus = nextSettings.running ? await api('GET', `${BASE}/`) : null;
    if (turn !== loading) return;
    settings = nextSettings;
    status = nextStatus;
  } catch (error) {
    if (turn !== loading) return;
    if (currentSection() === 'plexus' && !settings) showToast(error.message, 'error');
    return;
  }
  badge();
  offerModels();
  sight();
  if (currentSection() === 'plexus') draw();
}

// sight keeps the page away from accounts that may not use Plexus.
function sight() {
  const link = document.querySelector('.nav-item[data-section="plexus"]');
  if (link) link.hidden = !settings.allowed;
  if (settings.allowed) return;
  document.getElementById('plexusBody')?.replaceChildren();
  drawn = '';
  if (currentSection() === 'plexus') showSection('home');
}

// offerModels tells the chat when the models of the other devices change.
function offerModels() {
  const next = JSON.stringify((status?.contours || []).flatMap(c => c.nodes.filter(d => !d.self && d.passport?.models?.length)
    .map(d => [d.id, d.name, d.online, d.rights, d.passport.models])));
  if (offered !== next && (offered || next !== '[]')) document.dispatchEvent(new CustomEvent('mdx:providers-changed'));
  offered = next;
}

function soon() {
  clearTimeout(timer);
  timer = setTimeout(loadPlexus, currentSection() === 'plexus' ? 250 : 1500);
}

export function initPlexus() {
  listen('plexus_changed', soon);
  document.addEventListener('mdx:lang-changed', () => draw(true));
  // Connections and "seen 5 minutes ago" change without an event.
  setInterval(() => { if (currentSection() === 'plexus' && !document.hidden) loadPlexus(); }, 15000);
  void loadPlexus();
}

function badge() {
  const node = document.getElementById('plexusBadge');
  if (!node) return;
  const count = attention(status);
  node.textContent = count > 9 ? '9+' : String(count);
  node.hidden = count === 0;
}

function draw(force = false) {
  const body = document.getElementById('plexusBody');
  if (!body || !settings?.allowed) return;
  const next = JSON.stringify([settings, status, [...expanded], Math.floor(Date.now() / 60000)]);
  if (!force && next === drawn) return;
  const oldPort = body.querySelector?.('#plexusPort');
  if (!force && oldPort && oldPort === document.activeElement && oldPort.value !== String(settings.port)) return;
  drawn = next;
  const focused = body.contains(document.activeElement) ? document.activeElement.dataset.focus : document.activeElement === document.body ? lastUsed : '';
  lastUsed = '';
  const parts = [];
  if (status) {
    for (const request of status.requests) parts.push(requestPanel(request));
    for (const joining of status.joining.filter(j => j.state !== 'joined')) parts.push(joiningPanel(joining));
    for (const contour of status.contours) parts.push(...contourPanels(contour));
    if (!status.contours.length && !status.joining.some(j => j.state !== 'joined')) parts.push(startPanel());
  }
  parts.push(devicePanel());
  body.replaceChildren(...parts);
  if (focused) [...body.querySelectorAll('[data-focus]')].find(node => node.dataset.focus === focused)?.focus({ preventScroll: true });
}

function panel(title, ...children) {
  return el('div', 'panel plexus-panel', title ? el('h3', 'plexus-title', title) : '', ...children);
}

function names(c) { return new Map(c.nodes.map(d => [d.id, d.name])); }

function chip(state) {
  const kind = GOOD.has(state) ? ' plexus-chip--good' : BAD.has(state) ? ' plexus-chip--bad' : '';
  return el('span', `plexus-chip${kind}`, STATES[state] ? text(STATES[state]) : state);
}

function row(main, meta, ...actions) {
  const details = el('div', 'plexus-row-main', el('div', 'plexus-row-name', ...[].concat(main)), meta ? el('div', 'plexus-row-meta', meta) : '');
  return el('div', 'plexus-row', details, actions.some(Boolean) ? el('div', 'plexus-row-actions', ...actions.filter(Boolean)) : '');
}

function startPanel() {
  return panel(t('plexus.subtitle', 'One agent on all your devices'),
    el('p', 'plexus-note', t('plexus.start_text', 'A contour is the group of your devices. Create it on one device, then invite the others.')),
    el('div', 'plexus-actions',
      button(t('plexus.create', 'Create a contour'), 'create', create),
      button(t('plexus.join', 'Join a contour'), 'join', join)));
}

async function create() {
  await form({
    title: t('plexus.create', 'Create a contour'),
    fields: [
      { name: 'name', label: t('plexus.contour_name', 'Name of the contour'), value: t('plexus.contour_default', 'My devices'), required: true },
      { name: 'device', label: t('plexus.device_name', 'Name of this device'), value: settings.device || '', required: true },
    ],
    confirmLabel: t('plexus.create_confirm', 'Create'),
    submit: values => post('/found', values),
  });
  await loadPlexus();
}

async function join() {
  await form({
    title: t('plexus.join', 'Join a contour'),
    message: t('plexus.join_text', 'On a device that is already in the contour choose "Invite a device" and copy the invitation here.'),
    fields: [
      { name: 'invite', label: t('plexus.invitation', 'Invitation'), type: 'textarea', required: true },
      { name: 'device', label: t('plexus.device_name', 'Name of this device'), value: settings.device || '', required: true },
      { name: 'accept', label: t('plexus.accept', 'This device carries out orders of the others'), type: 'checkbox', value: true },
    ],
    confirmLabel: t('plexus.join_confirm', 'Join'),
    submit: values => post('/join', { invite: values.invite.trim(), device: values.device, accept: values.accept }),
  });
  await loadPlexus();
}

function joiningPanel(j) {
  const failed = j.state === 'refused' || j.state === 'failed';
  const note = j.state === 'refused' ? t('plexus.join_refused', 'The other device did not let this one in.')
    : failed ? (j.error || t('development.phase_failed', 'Failed'))
      : j.code ? t('plexus.join_compare', 'Compare this code with the one on the other device and let this device in there.')
        : t('plexus.join_connecting', 'Connecting to the other device…');
  const code = j.code && !failed ? el('div', 'plexus-code', j.code) : '';
  if (code) code.setAttribute('aria-live', 'polite');
  return panel(j.name || t('plexus.join', 'Join a contour'), code, el('p', `plexus-note${failed ? ' plexus-note--bad' : ''}`, note),
    el('div', 'plexus-actions', button(failed ? t('modal.close', 'Close') : t('modal.cancel', 'Cancel'), `join-${j.contour}`, async () => {
      await post('/join/cancel', { contour: j.contour });
      await loadPlexus();
    })));
}

function requestPanel(request) {
  const contour = status.contours.find(c => c.id === request.contour);
  return panel(t('plexus.request_title', 'A device asks to join'),
    row(el('span', '', request.name), [request.system, contour?.name].filter(Boolean).join(' · ')),
    el('div', 'plexus-code', request.code),
    el('p', 'plexus-note', t('plexus.request_text', 'Let it in only if the same code is on its screen.')),
    el('div', 'plexus-actions',
      button(t('plexus.admit', 'Let it in'), `admit-${request.id}`, () => admit(request), 'success'),
      button(t('plexus.refuse', 'Refuse'), `refuse-${request.id}`, async () => { await post('/requests/refuse', { id: request.id }); await loadPlexus(); }, 'danger')));
}

const rightFields = rights => RIGHTS.map(([name, key, fallback]) => ({ name, label: t(key, fallback), type: 'checkbox', value: rights.includes(name) }));
const chosenRights = values => RIGHTS.map(([name]) => name).filter(name => values[name]);

async function admit(request) {
  await form({
    title: t('plexus.admit', 'Let it in'),
    message: `${request.name}: ${request.code}`,
    fields: [...rightFields(RIGHTS.map(([name]) => name)),
      { name: 'history', label: t('plexus.admit_history', 'Show it what happened before'), type: 'checkbox', value: true }],
    confirmLabel: t('plexus.admit', 'Let it in'),
    submit: values => post('/requests/admit', { id: request.id, rights: chosenRights(values), history: values.history }),
  });
  await loadPlexus();
}

function contourPanels(c) {
  const at = path => `/contours/${encodeURIComponent(c.id)}/${path}`;
  const self = c.nodes.find(d => d.self);
  const keeper = Boolean(self?.keeper);
  const out = [];
  const head = el('div', 'plexus-head', el('h3', 'plexus-title', c.name),
    el('span', 'plexus-count', `${c.nodes.filter(d => d.online || d.self).length} / ${c.nodes.length} ${t('agent.online', 'online')}`),
    el('div', 'plexus-row-actions',
      keeper ? button(t('plexus.invite', 'Invite a device'), `invite-${c.id}`, () => invite(c, at)) : '',
      button(t('nav.settings', 'Settings'), `configure-${c.id}`, () => configure(c, at, keeper)),
      button(t('plexus.leave', 'Leave'), `leave-${c.id}`, node => leave(c, at, node), 'danger')));
  const devices = el('div', 'panel plexus-panel', head);
  if (!c.member) devices.append(el('p', 'plexus-note plexus-note--bad', t('plexus.expelled', 'This device was removed from the contour.')));
  else if (!c.readable) devices.append(el('p', 'plexus-note', t('plexus.sealed', 'This device carries the records of the contour sealed and cannot read them.')));
  for (const d of c.nodes) devices.append(deviceRow(c, d, at, keeper));
  out.push(devices);
  if (c.behind) out.push(panel(t('plexus.behind_title', 'Records are missing'),
    el('p', 'plexus-note', t('plexus.behind_text', 'This device went back to an older copy. It waits until another device returns its records and starts nothing new before that.')),
    el('div', 'plexus-actions', button(t('plexus.behind_accept', 'They are lost for good'), `loss-${c.id}`, node => acceptLoss(at, node), 'danger'))));
  const open = decisions(c);
  if (open.length) out.push(panel(t('plexus.decide_title', 'Needs your decision'), ...open.map(i => decisionRow(c, i, at))));
  const waiting = c.open.filter(i => !open.includes(i));
  if (waiting.length) out.push(panel(t('plexus.waiting_title', 'Waiting orders'), ...waiting.map(i => orderRow(c, i, at, self))));
  if (c.member && c.readable) out.push(tasksPanel(c, at));
  if (c.faults.length) out.push(panel(t('plexus.faults_title', 'Errors on the devices'),
    ...c.faults.map(f => row(el('span', '', names(c).get(f.node) || f.node.slice(0, 8)), [f.text, ago(f.at)].filter(Boolean).join(' · ')))));
  if (c.recent.length) {
    const all = expanded.has(c.id);
    out.push(panel(t('plexus.recent_title', 'What was done'), ...c.recent.slice(0, all ? undefined : 6).map(i => orderRow(c, i, at, self)),
      c.recent.length > 6 ? el('div', 'plexus-actions', button(all ? t('plexus.less', 'Show less') : t('plexus.more', 'Show more'), `more-${c.id}`, () => {
        all ? expanded.delete(c.id) : expanded.add(c.id);
        draw();
      })) : ''));
  }
  return out;
}

function deviceRow(c, d, at, keeper) {
  const p = d.passport || {};
  const usable = (p.models || []).filter(m => !m.off).length;
  const meta = [
    [p.os, p.arch].filter(Boolean).join(' '), p.version ? `Multidex ${p.version}` : '',
    usable ? `${t('plexus.models', 'Models')}: ${usable}` : '',
    !d.online && !d.self && ago(d.seen) ? `${t('plexus.seen', 'Seen')} ${ago(d.seen)}` : '',
  ].filter(Boolean).join(' · ');
  const online = d.online || d.self;
  const dot = el('span', `dot ${online ? 'dot--green' : 'dot--gray'}`);
  dot.setAttribute('role', 'img');
  dot.setAttribute('aria-label', online ? t('agent.online', 'online') : t('agent.offline', 'offline'));
  const usableNow = c.member && c.readable && online && c.nodes.length > 1;
  return row([dot, el('span', '', d.name), d.self ? el('span', 'plexus-chip', t('plexus.this_device', 'This device')) : '', d.keeper ? el('span', 'plexus-chip', t('plexus.keeper', 'Keeper')) : ''], meta,
    usableNow ? button(t('plexus.apps', 'Applications'), `apps-${c.id}-${d.id}`, () => applications(c, d)) : '',
    keeper && !d.self ? button(t('plexus.manage', 'Manage'), `manage-${c.id}-${d.id}`, node => manage(d, at, node)) : '');
}

async function invite(c, at) {
  const result = await post(at('invite'));
  await showText({
    title: t('plexus.invite', 'Invite a device'),
    message: t('plexus.invite_text', 'Open Plexus on the other device, choose "Join a contour" and paste this. It works once and for one device.'),
    text: result.invite,
    note: `${t('plexus.invite_addresses', 'The device will look for this one at')}: ${result.addrs.join(', ')}`,
  });
}

async function configure(c, at, keeper) {
  await form({
    title: t('nav.settings', 'Settings'),
    fields: [
      { name: 'name', label: t('plexus.contour_name', 'Name of the contour'), value: c.name, required: true, disabled: !keeper },
      { name: 'links', label: t('plexus.links', 'Connections between the devices'), type: 'select', value: c.links, disabled: !keeper, options: [
        ['manual', t('plexus.links_manual', 'Only those I add')], ['sticky', t('plexus.links_sticky', 'Everyone with everyone')]] },
      { name: 'accept', label: t('plexus.accept', 'This device carries out orders of the others'), type: 'checkbox', value: c.accept },
    ],
    confirmLabel: t('modal.save', 'Save'),
    submit: async values => {
      if (keeper && (values.name !== c.name || values.links !== c.links)) await post(at('configure'), { name: values.name, links: values.links });
      if (values.accept !== c.accept) await post(at('accept'), { on: values.accept });
    },
  });
  await loadPlexus();
}

async function leave(c, at, opener) {
  const others = c.nodes.filter(d => !d.self);
  if (others.length && c.nodes.some(d => d.self && d.keeper)) {
    await form({
      title: `${t('plexus.leave', 'Leave')}: ${c.name}`,
      message: t('plexus.leave_keeper', 'Only the keeper invites and removes devices. Choose which device takes this over when this one leaves.'),
      fields: [{ name: 'node', label: t('plexus.keeper', 'Keeper'), type: 'select', value: (others.find(d => d.online) || others[0]).id, options: others.map(d => [d.id, d.name]) }],
      confirmLabel: t('plexus.leave', 'Leave'),
      submit: async values => { await post(at('hand'), { node: values.node }); await post(at('leave')); },
    });
    await loadPlexus();
    return;
  }
  const yes = await confirmDialog({
    title: `${t('plexus.leave', 'Leave')}: ${c.name}`,
    message: t('plexus.leave_text', 'This device forgets the contour and its records. The other devices go on without it.'),
    confirmLabel: t('plexus.leave', 'Leave'), cancelLabel: t('modal.cancel', 'Cancel'), opener,
  });
  if (!yes) return;
  await post(at('leave'));
  await loadPlexus();
}

async function acceptLoss(at, opener) {
  const yes = await confirmDialog({
    title: t('plexus.behind_title', 'Records are missing'),
    message: t('plexus.behind_confirm', 'Work given out before the loss is then checked before it is repeated. Do this only if no other device has the records.'),
    confirmLabel: t('plexus.behind_accept', 'They are lost for good'), cancelLabel: t('modal.cancel', 'Cancel'), opener,
  });
  if (!yes) return;
  await post(at('loss'));
  await loadPlexus();
}

async function manage(d, at, opener) {
  const action = await form({
    title: d.name,
    fields: rightFields(d.rights || []),
    confirmLabel: t('modal.save', 'Save'),
    extra: [
      { value: 'hand', label: t('plexus.hand', 'Make it the keeper') },
      { value: 'expel', label: t('development.remove', 'Remove'), danger: true },
    ],
    submit: values => post(at('permit'), { node: d.id, rights: chosenRights(values) }),
  });
  if (action === 'expel' || action === 'hand') {
    const expel = action === 'expel';
    const yes = await confirmDialog({
      title: `${d.name}: ${expel ? t('development.remove', 'Remove') : t('plexus.hand', 'Make it the keeper')}`,
      message: expel ? t('plexus.expel_text', 'It can no longer read new records or act on your devices. What it already has stays on it.')
        : t('plexus.hand_text', 'Only the keeper invites and removes devices. This device will not be able to do that any more.'),
      confirmLabel: expel ? t('development.remove', 'Remove') : t('plexus.hand', 'Make it the keeper'),
      cancelLabel: t('modal.cancel', 'Cancel'), destructive: expel, icon: expel ? 'delete' : 'warning', opener,
    });
    if (yes) await post(at(action), { node: d.id });
  }
  await loadPlexus();
}

function orderMeta(c, i) {
  return [`${names(c).get(i.by) || '?'} → ${names(c).get(i.owner) || '?'}`, ago(i.receipt?.at || i.at), i.receipt?.error,
    i.changed && t('plexus.changed', 'Its sender changed it after it was carried out; what was really done is not shown.')].filter(Boolean).join(' · ');
}

function orderRow(c, i, at, self) {
  return row([el('span', 'plexus-call', describeCall(i.call)), chip(i.state)], orderMeta(c, i),
    i.state === 'open' && !i.started && i.by === self?.id ? button(t('plexus.recall', 'Withdraw'), `recall-${i.id}`, async () => { await post(at('recall'), { id: i.id }); await loadPlexus(); }) : '');
}

function decisionRow(c, i, at) {
  const send = (path, on) => async () => { await post(at(path), { id: i.id, sum: i.sum, on }); await loadPlexus(); };
  const args = JSON.stringify(i.call?.args || {}, null, 1);
  const what = row([el('span', 'plexus-call', describeCall(i.call)), chip(i.state)], orderMeta(c, i), ...(i.state === 'approval' ? [
    button(t('permissions.allow', 'Allow'), `allow-${i.id}`, send('approve', true), 'success'),
    button(t('plexus.deny', 'Do not allow'), `deny-${i.id}`, send('approve', false), 'danger'),
  ] : [
    button(t('plexus.happened', 'It happened'), `happened-${i.id}`, send('decide', true)),
    button(t('plexus.not_happened', 'It did not'), `absent-${i.id}`, send('decide', false)),
  ]));
  // Whoever confirms sees exactly what will be done.
  what.append(el('pre', 'plexus-args', args));
  return what;
}

function tasksPanel(c, at) {
  return panel(t('plexus.tasks_title', 'Tasks of the contour'),
    c.tasks.length ? '' : el('p', 'plexus-note', t('plexus.tasks_empty', 'A task outlives the device that works on it: if that one disappears, another goes on.')),
    ...c.tasks.slice(0, 20).map(task => row([el('span', '', task.title), chip(task.state)],
      [task.holder ? names(c).get(task.holder) : '', task.steps ? `${t('plexus.steps', 'Steps')}: ${task.steps}` : '', ago(task.moved || task.at), task.result || task.last].filter(Boolean).join(' · '),
      button(t('settings.context_log_open', 'Open'), `task-${task.id}`, () => openTask(c, task, at)),
      task.state === 'waiting' || task.state === 'running' ? button(t('modal.cancel', 'Cancel'), `cancel-${task.id}`, async () => { await post(at('tasks/cancel'), { id: task.id }); await loadPlexus(); }) : '')),
    el('div', 'plexus-actions', button(t('plexus.new_task', 'New task'), `new-task-${c.id}`, () => newTask(c, at))));
}

async function openTask(c, task, at) {
  const detail = await api('GET', BASE + at(`tasks/${encodeURIComponent(task.id)}`));
  const steps = (detail.progress || []).map(step => `${step.n}. ${names(c).get(step.by) || ''}: ${step.text}`);
  await showText({ title: task.title, message: detail.text, text: [...steps, detail.result || task.result].filter(Boolean).join('\n\n') || text(STATES[task.state]), copy: true });
}

async function newTask(c, at) {
  await form({
    title: t('plexus.new_task', 'New task'),
    fields: [
      { name: 'title', label: t('agent.f_name', 'Name'), required: true },
      { name: 'text', label: t('plexus.task_text', 'What has to be done and what the result must be'), type: 'textarea', required: true },
      { name: 'on', label: t('plexus.task_device', 'Which device works on it'), type: 'select', value: '', options: [['', t('plexus.any_device', 'Any device')], ...c.nodes.map(d => [d.id, d.name])] },
      ...ruleFields({}),
    ],
    confirmLabel: t('apps.start', 'Start'),
    submit: values => tool('give_task', { contour: c.id, title: values.title, text: values.text, kind: 'background', rule: ruleOf(values), ...(values.on && { device: values.on }) }),
  });
  await loadPlexus();
}

const ruleFields = rule => [
  { name: 'where', label: t('plexus.models', 'Models'), type: 'select', value: rule.where || '', options: WHERE.map(([value, key, fallback]) => [value, t(key, fallback)]) },
  { name: 'models', label: t('plexus.rule_models', 'Preferred models, best first'), value: (rule.models || []).join(', '), hint: 'qwen, claude' },
  { name: 'private', label: t('plexus.rule_private', 'The text must not leave my hardware'), type: 'checkbox', value: Boolean(rule.private) },
  { name: 'free', label: t('plexus.rule_free', 'Never use a paid model'), type: 'checkbox', value: Boolean(rule.free) },
];
const ruleOf = values => ({
  ...(values.where && { where: values.where }), private: values.private, free: values.free,
  models: values.models.split(',').map(name => name.trim()).filter(Boolean),
});

async function applications(c, d) {
  const listed = await tool('look', { contour: c.id, device: d.id, tool: 'apps.installed', args: {} });
  const apps = listed.result?.apps || [];
  if (!apps.length) { showToast(t('plexus.no_apps', 'There are no applications on this device.'), 'info'); return; }
  const picked = await choose({
    title: `${t('plexus.apps', 'Applications')}: ${d.name}`,
    message: d.self ? t('plexus.apps_send', 'Choose an application to send to another device.') : t('plexus.apps_bring', 'Choose an application to copy to this device.'),
    items: apps.map(app => ({ value: app.app, label: app.title || app.app, note: app.version })),
  });
  if (!picked) return;
  let to = 'here';
  if (d.self) {
    to = await choose({
      title: apps.find(app => app.app === picked)?.title || picked, message: t('plexus.send_title', 'Which device gets it?'),
      items: c.nodes.filter(other => !other.self).map(other => ({ value: other.id, label: other.name, note: other.online ? t('agent.online', 'online') : t('plexus.send_later', 'Offline: it gets the application when it is back') })),
    });
    if (!to) return;
  }
  const done = await tool('send_app', { contour: c.id, app: picked, from: d.id, to, wait_seconds: 300 });
  const good = done.state === 'ok' || done.state === 'open';
  showToast(`${picked}: ${text(STATES[done.state] || ['', done.state])}${done.message && !good ? `. ${done.message}` : ''}`, good ? 'success' : 'error');
  await loadPlexus();
}

function devicePanel() {
  const toggle = el('input');
  toggle.type = 'checkbox';
  toggle.id = 'plexusEnabled';
  toggle.checked = settings.enabled;
  toggle.dataset.focus = 'enabled';
  toggle.addEventListener('change', () => change(toggle, { enabled: toggle.checked }));
  const port = el('input', 'settings-number');
  port.type = 'number';
  port.min = '1'; port.max = '65535';
  port.id = 'plexusPort';
  port.value = settings.port;
  port.dataset.focus = 'port';
  port.addEventListener('change', () => change(port, { port: Number(port.value) }));
  const setting = (input, label, note) => {
    const caption = el('label', 'settings-label', label);
    caption.htmlFor = input.id;
    return el('div', 'settings-row', el('div', '', caption, el('div', 'settings-desc', note)), input);
  };
  const out = panel(t('plexus.this_device', 'This device'),
    setting(toggle, t('plexus.enable', 'Join this device with my others'), t('plexus.enable_text', 'The agent sees all your devices, acts on any of them and goes on when the network breaks apart. Off by default.')),
    settings.error ? el('p', 'plexus-note plexus-note--bad', settings.error) : '');
  if (!settings.enabled) return out;
  out.append(setting(port, t('settings.engine_port', 'Port'), t('plexus.port_text', 'The other devices connect here. Allow it in the firewall of this computer.')));
  for (const [kind, label] of [['current', t('plexus.rule_current', 'Models for current tasks')], ['background', t('plexus.rule_background', 'Models for background tasks')]]) {
    const rule = settings[kind] || {};
    const note = [text(WHERE.find(([value]) => value === (rule.where || '')).slice(1)), rule.private ? t('plexus.rule_private', 'The text must not leave my hardware') : '',
      rule.free ? t('plexus.rule_free', 'Never use a paid model') : '', (rule.models || []).join(', ')].filter(Boolean).join(' · ');
    out.append(el('div', 'settings-row', el('div', '', el('div', 'settings-label', label), el('div', 'settings-desc', note)),
      button(t('plexus.change', 'Change'), `rule-${kind}`, async () => {
        await form({ title: label, fields: ruleFields(rule), confirmLabel: t('modal.save', 'Save'), submit: values => api('PUT', `${BASE}/settings`, { [kind]: ruleOf(values) }) });
        await loadPlexus();
      })));
  }
  if (status) out.append(...connections());
  return out;
}

function connections() {
  const known = new Map(status.contours.flatMap(c => c.nodes.map(d => [d.id, d.name])));
  return [
    el('div', 'settings-row', el('div', '', el('div', 'settings-label', t('plexus.connections', 'Connections')), el('div', 'settings-desc', t('plexus.connections_text', 'Add the address of a device this one cannot find by itself.'))),
      button(t('plexus.add_address', 'Add an address'), 'add-address', async () => {
        await form({ title: t('plexus.add_address', 'Add an address'), fields: [{ name: 'addr', label: t('plexus.address', 'Address and port'), hint: '192.168.1.20:8017', required: true }],
          confirmLabel: t('agent.add', 'Add'), submit: values => post('/links', { addr: values.addr.trim() }) });
        await loadPlexus();
      })),
    ...status.links.map(link => {
      const dot = el('span', `dot ${link.up ? 'dot--green' : 'dot--gray'}`);
      dot.setAttribute('role', 'img');
      dot.setAttribute('aria-label', link.up ? t('agent.online', 'online') : t('agent.offline', 'offline'));
      return row([dot, el('span', '', known.get(link.node) || link.addr || link.node?.slice(0, 8) || '')], [known.has(link.node) ? link.addr : '', link.up ? '' : link.error].filter(Boolean).join(' · '),
        link.manual ? button(t('development.remove', 'Remove'), `link-${link.addr}`, async () => { await post('/links/remove', { addr: link.addr }); await loadPlexus(); }) : '');
    }),
  ];
}

async function change(input, patch) {
  lastUsed = input.dataset.focus;
  input.disabled = true;
  try {
    await api('PUT', `${BASE}/settings`, patch, 60000);
  } catch (error) {
    showToast(error.message, 'error');
  }
  input.disabled = false;
  drawn = '';
  await loadPlexus();
}
