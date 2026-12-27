import { api, listen } from '../api.js';
import { t } from '../i18n.js';
import { showToast } from '../components/toast.js';
import { loadProviderSettings } from './provider-settings.js';
import { initConversationProviders } from './conversation-providers.js';
import { renderMarkdownInto, renderPlainTextInto } from './conversation-markdown.js';
import { createConversationController } from './conversation-state.js';
import { createConversationBuildCards } from './conversation-build-cards.js';
import { createConversationProjectCards } from './conversation-project-cards.js';
import { createConversationToolDetails } from './conversation-tool-details.js';
import { createConversationWorkerCards } from './conversation-worker-cards.js';
import { createConversationContextChip } from './conversation-context-chip.js';
import { contextWindowWarning } from './conversation-context-warning.js';
import { prefillPercent } from './conversation-prefill.js';
import { createConversationMemory } from './conversation-memory.js';
import { createConversationAttachments, renderConversationFiles } from './conversation-attachments.js';
import { createConversationWorkspace } from './conversation-workspace.js';
import { createConversationQueue } from './conversation-queue.js';
import { createConversationSteering } from './conversation-steering.js';
import { createConversationQuestions } from './conversation-questions.js';
import { placeConversationInputs } from './conversation-input-timeline.js';
import { createConversationRoutes } from './conversation-routes.js';
import { createCurrentProviderPublisher } from './conversation-current-provider.js';
import { createConversationHistoryDelete, createConversationHistoryMenu } from './conversation-history-actions.js';
import { createConversationLoopRecovery } from './conversation-loop-recovery.js';
import { createConversationFallback } from './conversation-fallback.js';
import { createConversationCommentary } from './conversation-commentary.js';
import { createConversationToolLayout } from './conversation-tool-layout.js';
import { createConversationMetrics } from './conversation-metrics.js';
import { createConversationScroll } from './conversation-scroll.js';
import { createConversationText } from './conversation-text.js';
import { builtinUnavailableMessage, providerRetryMessage } from './conversation-provider-retry.js';
import { createConversationQuota } from './conversation-quota.js';
import { createConversationReasoning } from './conversation-reasoning.js';
import { createConversationNativeHistory } from './conversation-native-history.js';
import { activityTimeline, renderActivity } from './conversation-activity.js';
import { selectContextLogSession } from './context-log.js';
import { mobileLayoutQuery } from './mobile-layout.js';
import { formatBuiltinFailure, formatFriendlyError } from './friendly-errors.js';

let currentPanel = null;
export function openAgentPanel() { return currentPanel?.open(); }
export function editAppVersion(name, version = '', channel = '', prefillDraft = '') { return currentPanel?.editAppVersion(name, version, channel, prefillDraft); }
export async function startDevelopmentConversation(description) {
  if (!currentPanel) throw new Error(t('development.agent_unavailable', 'The conversation panel is unavailable'));
  return currentPanel.startDevelopmentConversation(description);
}

export function initConversationPanel() {
  const el = id => document.getElementById(id);
  const panel = el('agent-panel'), messages = el('agentMessages'), input = el('agentInput');
  if (!panel || !messages || !input) return;
  const metrics = createConversationMetrics(value => setText(el('agentTps'), value));
  let mode = 'chat', selected = '', presentationSeen = '', maximized = false;
  // A pressed card is not marked as current until its conversation is open: the
  // mark moves while the history is hidden.
  let openedID = '', openingID = '';
  let historyClock = 0, historyFocus = false, historyCache = null, routeChoices = null;
  let ignoreHistory = false;
  const observedRunning = new Map();
  let viewed = loadViewedState();
  function loadViewedState() {
    const raw = readLocalJSON('mdx-chat-viewed', null);
    if (!raw || typeof raw !== 'object') return { baseline: null, seen: {}, unread: {} };
    return {
      baseline: typeof raw.baseline === 'number' && Number.isFinite(raw.baseline) ? raw.baseline : null,
      seen: raw.seen && typeof raw.seen === 'object' ? { ...raw.seen } : {},
      unread: raw.unread && typeof raw.unread === 'object' ? { ...raw.unread } : {},
    };
  }
  function saveViewedState() {
    try { localStorage.setItem('mdx-chat-viewed', JSON.stringify(viewed)); } catch (_) {}
  }
  function isActiveSessionState(session) {
    return !!session && (session.creation || ['running', 'stopping', 'creating'].includes(session.state) ||
      queuedNatives.has(session.id) || (!!session.id && session.id === selected && (!!controller.state.snapshot?.active || !!controller.state.pending)));
  }
  function isTerminalSessionState(stateName) {
    return ['completed', 'failed', 'incomplete', 'interrupted'].includes(stateName);
  }
  function reconcileViewed(state) {
    let dirty = false;
    const all = [...(state.sessions || []), ...(state.activeOverflow || [])];
    if (state.listLoaded && viewed.baseline === null) {
      let maxMs = 0;
      for (const s of all) {
        if (!isTerminalSessionState(s.state)) continue;
        const ms = Date.parse(s.last_finished_at || s.last_active || '');
        if (Number.isFinite(ms) && ms > maxMs) maxMs = ms;
      }
      viewed.baseline = maxMs > 0 ? maxMs : Date.now();
      dirty = true;
    }
    const viewingChat = panel.classList.contains('open') && mode === 'chat';
    for (const s of all) {
      if (!s?.id) continue;
      if (isActiveSessionState(s)) {
        if (!observedRunning.has(s.id)) observedRunning.set(s.id, Date.parse(s.last_finished_at || '') || 0);
        if (viewed.unread[s.id]) { delete viewed.unread[s.id]; dirty = true; }
        continue;
      }
      if (!isTerminalSessionState(s.state)) continue;
      const finishedMs = Date.parse(s.last_finished_at || '') || 0;
      const wasRunning = observedRunning.delete(s.id);
      if (viewingChat && selected === s.id) {
        if (viewed.unread[s.id]) { delete viewed.unread[s.id]; dirty = true; }
        if (finishedMs > 0 && finishedMs > (viewed.seen[s.id] || 0)) {
          viewed.seen[s.id] = finishedMs;
          dirty = true;
        }
      } else if (wasRunning || (finishedMs > 0 && viewed.baseline !== null && finishedMs > Math.max(viewed.baseline, viewed.seen[s.id] || 0))) {
        if (!viewed.unread[s.id]) { viewed.unread[s.id] = true; dirty = true; }
      }
    }
    if (viewingChat && selected && !controller.state.snapshot?.active && !controller.state.pending && !queuedNatives.has(selected)) {
      if (viewed.unread[selected]) { delete viewed.unread[selected]; dirty = true; }
      const snapMs = Date.parse(controller.state.snapshot?.last_finished_at || all.find(x => x.id === selected)?.last_finished_at || '') || 0;
      if (snapMs > 0 && snapMs > (viewed.seen[selected] || 0)) {
        viewed.seen[selected] = snapMs;
        dirty = true;
      }
    }
    if (dirty) saveViewedState();
  }
  function isSessionActiveOrUnviewed(session) {
    if (!session) return false;
    return isActiveSessionState(session) || !!viewed.unread[session.id];
  }
  function historyAllItems(state) {
    const creating = state.creating || state.createError ? [{ id: '', creation: true, title: t('agent.history_new'), state: state.creating ? 'creating' : 'failed', error: state.createError, ...providers.getSelection() }] : [];
    const seen = new Set();
    const list = [];
    for (const s of [...(state.sessions || []), ...(state.activeOverflow || [])]) {
      if (!s || seen.has(s.id) || state.deleting?.includes(s.id)) continue;
      seen.add(s.id);
      list.push(s);
    }
    const boosted = [];
    const normal = [];
    for (const s of list) {
      const q = queuedNatives.get(s.id);
      const activeMs = Date.parse(s.last_active || '') || 0;
      if (q && isQueuedActive(q) && q.queuedAt && q.queuedAt > activeMs) boosted.push({ s, at: q.queuedAt });
      else normal.push(s);
    }
    boosted.sort((a, b) => b.at - a.at);
    return [...creating, ...boosted.map(x => x.s), ...normal];
  }
  function activeFilteredItems(state) {
    return historyAllItems(state).filter(isSessionActiveOrUnviewed);
  }
  function unreadSignature() {
    return Object.keys(viewed.unread).sort().join(',');
  }
  let routeBootstrap = 'pending', routeUserEpoch = 0, routeDisposed = false, pendingPassiveRoute = null, fallbackOrigin = 'inherited';
  let bootstrapApplied = null, bootstrapError = null, restoringBootstrap = false, lastBuiltinToast = '';
  const rows = new Map(), complete = new Set(), drafts = new Map(), rejectedDrafts = new Map();
  const seenInstalls = new Set(), pendingRequests = new Set(), queuedNatives = new Map();
  let observedTurnNumber = null, nativeQueueSeq = 0, rendering = false, uploading = null;
  // A send without attachments holds its captured route from creating the
  // chat to its receipt, as an upload does: nothing settles in between. The
  // hold belongs to the send's chat (the new-chat composer until the send
  // creates it), so another chat opened meanwhile keeps its own controls.
  let routeHold = null;
  const scroll = createConversationScroll(messages, {visible: () => mode === 'chat', rendering: () => rendering});
  const fullText = createConversationText({api, onError:() => showToast(t('agent.history_load_error'), 'error'), visible: () => mode === 'chat' && panel.classList.contains('open'), changed(target) {
    const row = rows.get(target.closest('[data-turn]')?.dataset.turn);
    if (!row) return;
    row.turn = null; render(controller.state);
  }});
  const empty = el('agentEmpty');
  const older = document.createElement('button');
  older.type = 'button'; older.className = 'btn btn--sm hidden'; older.id = 'agentOlder';
  const olderLabel = document.createElement('span'); olderLabel.className = 'agent-older-label'; older.appendChild(olderLabel);
  messages.prepend(older);
  const notice = document.createElement('div');
  notice.className = 'agent-msg agent-msg--warning hidden'; notice.id = 'agentConversationNotice';
  messages.appendChild(notice);
  const editTag = document.createElement('div');
  editTag.className = 'agent-msg agent-mode-tag hidden';
  const editChip = document.createElement('span');
  editChip.className = 'agent-mode-chip agent-mode-chip--edit'; editTag.appendChild(editChip);
  messages.insertBefore(editTag, notice);
  const retry = document.createElement('button');
  retry.type = 'button'; retry.className = 'btn btn--sm hidden'; retry.id = 'agentRetrySubmission';
  el('agentStatus').appendChild(retry);
  const currentProvider = createCurrentProviderPublisher({api, onError: message => showToast(formatFriendlyError(message, t), 'error')});
  function providerChanged(route, meta = {}) {
    if (routeDisposed) return;
    if (meta.user) {
      ++routeUserEpoch; bootstrapApplied = null; bootstrapError = null;
      if (routeBootstrap === 'failed') { routeBootstrap = 'pending'; void restoreCurrentRoute(); }
    }
    if (providers.hasPendingChoice?.()) return;
    if (routeBootstrap !== 'ready' && !meta.user) {
      pendingPassiveRoute = {route: {...route}, owner: selected};
      return;
    }
    currentProvider.changed(route, meta); routeChoices?.changed(route, meta);
    void memory.routeChanged(route).catch(() => {});
    if (mode === 'history') renderHistory(controller.state, true);
    if (meta.user) render(controller.state);
  }
  const providers = initConversationProviders({ onIntent() {
    ++routeUserEpoch; bootstrapApplied = null; bootstrapError = null; routeChoices?.intent(); el('agentSend').disabled = true;
  }, onChange: providerChanged, onBuiltinStatus: pumpQueuedNative, onError: error => {
    const message = formatFriendlyError(error, t);
    if (routeBootstrap === 'pending' && !restoringBootstrap && !routeUserEpoch && !routeChoices?.hasChoice()) {
      bootstrapError = message;
      return;
    }
    lastBuiltinToast = message;
    queueMicrotask(() => { if (lastBuiltinToast === message) lastBuiltinToast = ''; });
    showToast(message, 'error');
  }, onEffortAdjusted: message => showToast(message, 'warning', {closable:true}) });
  // A remembered effort still waiting for its model's facts belongs to the
  // conversation where it was picked; only the chat the new-chat composer
  // becomes carries it on (created by a send, New chat, a schedule or an app
  // edit), not another chat opened meanwhile.
  routeChoices=createConversationRoutes({api,apply:(route,meta)=>{
    const skipped = bootstrapApplied;
    bootstrapApplied = null;
    if (skipped && sameRoute(route, skipped.route) && (meta?.modelOrigin || 'explicit') === skipped.modelOrigin) {
      return Promise.resolve(providers.getSelection());
    }
    return providers.setSelection(route, meta);
  },
    invalidate:({from,to}={})=>providers.invalidateDiscovery?.({keepPendingEffort:from===''&&!!to&&to===controller.state.creatingID}),
    fallback:()=>providers.getSelection(),fallbackReady:()=>routeBootstrap==='ready'||routeUserEpoch>0,fallbackOrigin:()=>fallbackOrigin,onError:message=>showToast(formatFriendlyError(message, t),'error')});
  const providersChanged = event => { void providers.refresh(event.detail); };
  document.addEventListener('mdx:providers-changed', providersChanged);
  const controller = createConversationController({
    api, onChange: render,
    onDeleted(id) {
      const deletedQueue = queuedNatives.get(id);
      if (deletedQueue) dropQueuedNative(deletedQueue, {restore: false, renderNow: false});
      drafts.delete(id); rejectedDrafts.delete(id);
      attachments.forget(id); messageQueue.forget(id); routeChoices.forget(id);
      reasoning.forget(id);
      observedRunning.delete(id);
      if (viewed.seen[id] !== undefined || viewed.unread[id] !== undefined) {
        delete viewed.seen[id]; delete viewed.unread[id]; saveViewedState();
      }
    },
    onSubmissionResolved({sessionID, request, outcome}) {
      if (outcome === 'rejected') {
        if (request.attachments?.length) rejectedDrafts.set(sessionID, request);
        return;
      }
      rejectedDrafts.delete(sessionID);
      attachments.accepted(sessionID, request.attachments || []);
      // A durable receipt is sufficient even if the next snapshot is delayed
      // or unavailable. Later metadata must not restore this accepted draft.
      if (selected === sessionID && input.value === request.text) setDraft('');
      if (drafts.get(sessionID) === request.text) drafts.delete(sessionID);
    },
    onPresentation() { open(true, false); modeChat(); },
    loadPending: () => readStorage('mdx-chat-pending', {}),
    savePending: value => writeStorage('mdx-chat-pending', value),
    loadSelected: () => readStorage('mdx-chat-selected', ''),
    saveSelected: value => writeStorage('mdx-chat-selected', value),
    seenPresentation: () => presentationSeen,
    markPresentation: value => { presentationSeen = value; },
  });
  const memory = createConversationMemory({api, t, composer: el('agentComposer'), session: () => selected,
    visible: () => panel.classList.contains('open'), preserveLayout: preserveCardLayout});
  const historyMenu = createConversationHistoryMenu({counter:el('agentHistoryCount'),state:()=>controller.state,removeAll:()=>controller.removeAll(),t,
    onError:message=>showToast(message,'error'),onResult:result=>{
      const count = result.deleted_sessions?.length || 0, retained = result.retained?.length || 0;
      showToast(t(retained ? 'agent.history_delete_partial' : 'agent.history_deleted_all').replace('{count}',String(count)).replace('{retained}',String(retained)),retained ? 'error' : 'success');
    }});
  const historyMore = document.createElement('button'); historyMore.type='button'; historyMore.id='agentHistoryMore'; historyMore.className='btn btn--sm agent-history-more';
  historyMore.addEventListener('click',()=>{ void controller.loadMore(); });
  const historyFilter = el('agentHistoryFilter');
  historyFilter?.addEventListener('click', () => {
    ignoreHistory = !ignoreHistory;
    el('agentHistoryList').scrollTop = 0;
    syncHistoryHeader(controller.state);
    renderHistory(controller.state, true);
  });
  let historyMorePending = false;
  const moreHistory = () => {
    const list = el('agentHistoryList'), state = controller.state;
    const eligible = !ignoreHistory && mode==='history' && panel.classList.contains('open') && !!state.nextCursor && !state.moreError && !state.clearing && list.scrollHeight-list.clientHeight-list.scrollTop < 480;
    historyMorePending = eligible && state.listing;
    if (eligible && !state.listing) void controller.loadMore();
  };
  const historyObserver = typeof IntersectionObserver === 'function' ? new IntersectionObserver(entries=>{ if (entries.some(entry=>entry.isIntersecting)) moreHistory(); },{root:el('agentHistoryList'),rootMargin:'480px'}) : null;
  historyObserver?.observe(historyMore);
  el('agentHistoryList').addEventListener('scroll',moreHistory,{passive:true});
  const attachments = createConversationAttachments({composer: el('agentComposer'), input, api, t, session: () => selected,
    onChange: () => {
      const rejected = rejectedDrafts.get(selected);
      if (rejected) {
        const ids = attachments.capture().map(item => item.attachment?.id).filter(Boolean);
        if (ids.length) rejectedDrafts.set(selected, {...rejected, attachments:ids});
        else rejectedDrafts.delete(selected);
      }
      render(controller.state);
    }, onError: message => showToast(message, 'error')});
  const workspace = createConversationWorkspace({composer:el('agentComposer'), controls:attachments.controls, api, t,
    route:() => providers.getSelection(), visible:() => panel.classList.contains('open') && mode === 'chat',
    createSession:isCurrent => {
      if(selected || controller.state.submitting)return;
      return controller.create(snapshot => {
        if(selected || !isCurrent())return false;
        drafts.set(snapshot.id,input.value);attachments.move('',snapshot.id);return true;
      });
    },
    openSession:id => controller.select(id),
    onError:message => showToast(message, 'error')});
  // Keep the queue directly above the input; memory, plan and schedule panes
  // are inserted first so opening them never separates the queue and composer.
  const messageQueue = createConversationQueue({composer:el('agentComposer'),api,t,
    onChange:()=>render(controller.state),onError:message=>showToast(message,'error'),
    onEffortAdjusted:message=>showToast(message,'warning',{sticky:true,closable:true}),refresh:()=>controller.refresh()});
  const reasoning = createConversationReasoning({api, t, preserveLayout: preserveCardLayout,
    visible: () => panel.classList.contains('open') && mode === 'chat'});
  const nativeHistory = createConversationNativeHistory({container: messages, api, t, place, preserveLayout: preserveCardLayout,
    visible: () => panel.classList.contains('open') && mode === 'chat',
    observe: node => scroll.observe(node), unobserve: node => scroll.unobserve(node)});

  function sameRoute(a, b) { return !!a && !!b && a.provider === b.provider && a.model === b.model && (a.effort || '') === (b.effort || ''); }
  function nativeVariant(route) { return route?.provider?.startsWith('builtin:') ? route.provider.slice('builtin:'.length) : ''; }
  function syncBuiltinWatch() { providers.setBuiltinWatch?.(queuedNatives.size > 0); }
  function isQueuedActive(queue) { return !!queue && queuedNatives.get(queue.session) === queue && !queue.cancelled; }
  function queuedForSelected() { const queue = queuedNatives.get(selected); return isQueuedActive(queue) ? queue : null; }
  function moveQueuedSession(queue, nextSession) {
    if (!isQueuedActive(queue) || queue.session === nextSession) return;
    queuedNatives.delete(queue.session);
    queue.session = nextSession;
    queuedNatives.set(nextSession, queue);
  }
  function renderQueuedNative() {
    const owned = queuedForSelected();
    for (const queue of queuedNatives.values()) if (queue !== owned) queue.bubble?.remove();
    if (!owned) return;
    if (!owned.bubble?.isConnected) {
      const bubble = document.createElement('div'); bubble.className = 'agent-msg agent-msg--user agent-msg--queued';
      const content = document.createElement('div'); content.className = 'agent-response-text'; content.textContent = owned.text; bubble.appendChild(content); owned.bubble = bubble;
    }
    if (messages.lastChild !== owned.bubble) messages.appendChild(owned.bubble);
  }
  function restoreQueuedNative(queue) {
    if (!queue) return;
    queue.bubble?.remove();
    if (selected === queue.session && !input.value) setDraft(queue.text);
    else if (!drafts.get(queue.session)) drafts.set(queue.session, queue.text);
  }
  const BUILTIN_PENDING_KEY = 'mdx-chat-builtin-pending';
  function saveQueuedNativeDrafts() {
    try {
      const items = [...queuedNatives.values()].map(q => ({ session: q.session, text: q.text }));
      if (items.length) localStorage.setItem(BUILTIN_PENDING_KEY, JSON.stringify(items));
      else localStorage.removeItem(BUILTIN_PENDING_KEY);
    } catch (_) {}
  }
  function dropQueuedNative(queue, {restore = true, renderNow = true} = {}) {
    if (!queue) return false;
    const active = queuedNatives.get(queue.session) === queue;
    queue.cancelled = true;
    queue.bubble?.remove();
    if (active) queuedNatives.delete(queue.session);
    saveQueuedNativeDrafts();
    syncBuiltinWatch();
    if (restore) restoreQueuedNative(queue);
    if (renderNow && active) render(controller.state);
    return active;
  }
  function cancelQueuedNative(sessionID = selected, renderNow = true) {
    const queue = queuedNatives.get(sessionID);
    if (!queue) return null;
    dropQueuedNative(queue, {restore: true, renderNow});
    return queue;
  }
  function cancelAllQueuedNatives(renderNow = true) {
    if (!queuedNatives.size) return;
    for (const queue of [...queuedNatives.values()]) dropQueuedNative(queue, {restore: true, renderNow: false});
    if (renderNow) render(controller.state);
  }
  function handoffQueuedNative(queue) {
    if (!isQueuedActive(queue)) return false;
    // The controller is about to create its durable pending message and POST.
    // From this point Stop belongs to its normal active-turn path; this local
    // queue must not pretend that it can cancel an admitted inference.
    dropQueuedNative(queue, {restore: true, renderNow: true});
    return true;
  }
  async function flushQueuedNative(queue) {
    if (!isQueuedActive(queue) || queue.flushing) return;
    queue.flushing = true; queue.bubble?.remove();
    const targetSession = queue.session;
    try {
      const receipt = await controller.submit(queue.text, queue.route, ({sessionID, created}) => {
        if (created) {
          if (!isQueuedActive(queue)) return false;
          moveQueuedSession(queue, sessionID);
          return true;
        }
        return handoffQueuedNative(queue);
      }, queue.attachments, {targetSession});
      if (receipt) attachments.accepted(receipt.session_id, queue.attachments);
      if (!isQueuedActive(queue)) return;
      if (!receipt) { dropQueuedNative(queue, {restore: true, renderNow: true}); return; }
      dropQueuedNative(queue, {restore: false, renderNow: false});
      if (receipt.session_id === selected && input.value === queue.text) setDraft('');
      if (drafts.get(receipt.session_id) === queue.text) drafts.delete(receipt.session_id);
      render(controller.state);
    } catch (error) {
      if (isQueuedActive(queue)) {
        dropQueuedNative(queue, {restore: true, renderNow: true});
        showToast(formatFriendlyError(error, t), 'error');
      } else if (queue.session !== selected) {
        showToast(formatFriendlyError(error, t), 'error');
      }
    }
  }
  function pumpQueuedNative(event) {
    if (!queuedNatives.size || event?.status?.transport !== 'hosted') return;
    const variants = event.status.variants || [];
    const anyBlocking = variants.some(item => item.probing || item.unloading || item.recovery?.outcome === 'running');
    const anyRecoveryRunning = variants.some(item => item.recovery?.outcome === 'running');
    const engineFailed = !event.status.alive && event.status.error && !anyRecoveryRunning;
    for (const queue of [...queuedNatives.values()]) {
      if (!isQueuedActive(queue) || !queue.prepared || queue.flushing) continue;
      const variant = variants.find(item => item.id === queue.variant);
      const ready = event.status.alive && variant?.active === true && variant?.state === 'loaded' && !variant.probing && !variant.unloading &&
        variant.recovery?.outcome !== 'running' && !anyBlocking;
      if (ready) { void flushQueuedNative(queue); continue; }
      if (variant?.state === 'error' || engineFailed) {
        const raw = (!event.status.alive ? event.status.error : '') || variant?.error || event.status.error || t('agent.builtin_retry');
        const error = formatBuiltinFailure(variant, raw, t) || formatFriendlyError(raw, t);
        dropQueuedNative(queue, {restore: true, renderNow: true});
        if (error !== lastBuiltinToast) showToast(error, 'error');
      }
    }
  }
  async function queueNativeSend(text, route, fileIDs = []) {
    const owner = selected;
    if (queuedNatives.has(owner)) return;
    const queue = {id: ++nativeQueueSeq, text, attachments: fileIDs, route: {...route}, variant: nativeVariant(route), session: owner, prepared: false, flushing: false, cancelled: false, bubble: null, queuedAt: Date.now()};
    queuedNatives.set(owner, queue); saveQueuedNativeDrafts(); syncBuiltinWatch(); setDraft(''); render(controller.state);
    try {
      const accepted = await providers.prepareBuiltin(queue.route, {isCancelled: () => !isQueuedActive(queue)});
      if (!isQueuedActive(queue)) return;
      if (accepted?.cancelled) { dropQueuedNative(queue, {restore: true, renderNow: true}); return; }
      queue.prepared = true;
      // An accepted "loaded" result describes the load request, not a fresh
      // active-worker observation. Flush only from the next exact status poll.
      void providers.refreshBuiltin?.();
    } catch (error) {
      if (isQueuedActive(queue)) { dropQueuedNative(queue, {restore: true, renderNow: true}); showToast(formatFriendlyError(error, t), 'error'); }
    }
  }

  function resizeComposer() {
    input.style.height = 'auto';
    input.style.height = Math.min(input.scrollHeight, 240) + 'px';
  }
  function setDraft(value) { input.value = value; resizeComposer(); }
  function renderEditTarget(snapshot) {
    const target = snapshot?.edit_target;
    const name = target?.app || '', display = target?.display_name || name;
    const signature = [name, display, target?.base_version, document.documentElement?.lang, renderRows.languageEpoch];
    if (renderEditTarget.last?.every((value, index) => value === signature[index])) return;
    renderEditTarget.last = signature;
    editTag.classList.toggle('hidden', !name);
    setText(editChip, name ? `✎ ${t('agent.mode_edit', 'Editing')} — ${display} (${name})${target.base_version ? ' · v' + target.base_version : ''}` : '');
    if (name) {
      delete input.dataset.i18nPlaceholder;
      input.placeholder = `${t('agent.placeholder_edit', 'Describe changes to')} ${display}…`;
    } else {
      input.dataset.i18nPlaceholder = 'agent.placeholder';
      input.placeholder = t('agent.placeholder', 'Ask anything or request an app build...');
    }
  }
  function setMode(next, focus = false) {
    historyMorePending = false;
    if (mode !== next) scroll.invalidate();
    mode = next; openedID = selected; clearInterval(historyClock); historyClock = 0;
    if (mode === 'chat') reconcileViewed(controller.state);
    historyMenu.close();
    controller.historyVisible(mode === 'history'); applyMode();
    if (mode === 'history') {
      el('agentHistoryList').scrollTop = 0;
      historyFocus = true; void controller.list({reset:true}); renderHistory(controller.state, true);
      historyClock = setInterval(() => {
        el('agentHistoryList').querySelectorAll('.agent-history-time-relative').forEach(time => { time.textContent = historyTime(time.dataset.timestamp).relative; });
      }, 30000);
    } else { historyFocus = false; if (focus && panel.classList.contains('open')) input.focus(); }
  }
  function modeChat(focus = false) { setMode('chat', focus); }
  function syncHistoryHeader(state) {
    if (historyFilter) {
      historyFilter.classList.toggle('active', ignoreHistory);
      historyFilter.setAttribute('aria-pressed', String(ignoreHistory));
      const filterTitle = t(ignoreHistory ? 'agent.history_filter_active' : 'agent.history_filter_ignore');
      historyFilter.title = filterTitle;
      historyFilter.setAttribute('aria-label', filterTitle);
    }
    const deletingCount = !ignoreHistory && state.deleting?.length
      ? [...new Set(state.deleting)].filter(id =>
          (state.sessions || []).some(s => s.id === id) ||
          (state.activeOverflow || []).some(s => s.id === id)
        ).length
      : 0;
    const count = ignoreHistory
      ? activeFilteredItems(state).length
      : Math.max(0, (state.listTotal ?? state.sessions.length) - deletingCount) + (state.creating || state.createError ? 1 : 0);
    setText(el('agentHistoryCount'), String(count));
    el('agentHistoryCount').setAttribute('aria-label', `${count} ${t(ignoreHistory ? 'agent.history_active_conversations' : 'agent.history_conversations')}`);
  }
  function applyMode() {
    const activeCount = ignoreHistory ? activeFilteredItems(controller.state).length : -1;
    const signature = [mode, panel.classList.contains('open'), document.documentElement?.lang, renderRows.languageEpoch,
      controller.state.listTotal ?? controller.state.sessions.length, !!controller.state.creating, !!controller.state.createError, !!controller.state.listing, !!controller.state.clearing, ignoreHistory, activeCount];
    if (applyMode.last?.every((value, index) => value === signature[index])) return;
    applyMode.last = signature;
    rows.forEach(row => { row.reasoning.visibilityChanged(); row.steps.forEach(view => { view.worker.visibilityChanged(); view.context.visibilityChanged(); view.commentary.visibilityChanged(); }); });
    el('agentHistory').classList.toggle('hidden', mode !== 'history');
    panel.querySelector('.agent-panel-inner').classList.toggle('agent-history-open', mode === 'history');
    el('agent-history-toggle').classList.toggle('active', mode === 'history');
    el('agent-history-toggle').setAttribute('aria-expanded', String(mode === 'history'));
    el('agentSettings').classList.toggle('hidden', mode !== 'settings');
    messages.classList.toggle('hidden', mode === 'settings');
    el('agentComposer').classList.toggle('hidden', mode === 'settings');
    memory.visibilityChanged();
    workspace.visibilityChanged();
    nativeHistory.visibilityChanged();
    messageQueue.setVisible(mode==='chat');
    el('agent-gear').classList.toggle('active', mode === 'settings');
    el('agent-gear').classList.toggle('settings-open', mode === 'settings');
    const gear = el('agent-gear'), titleKey = mode === 'settings' ? 'agent.close' : 'agent.providers';
    gear.setAttribute('aria-expanded', String(mode === 'settings'));
    gear.dataset.i18nTitle = titleKey; gear.title = t(titleKey); gear.setAttribute('aria-label', gear.title);
    const historyLabel = t('agent.history'), toggle = el('agent-history-toggle');
    toggle.title = historyLabel; toggle.setAttribute('aria-label', historyLabel);
    setText(el('agentHistoryTitle'), historyLabel);
    setText(el('agentHistory').querySelector('header p'), t('chat.history_hint'));
    syncHistoryHeader(controller.state);
    el('agentHistoryList').setAttribute('aria-busy', String(!!controller.state.listing));
    historyMenu.refresh();
  }
  // Full window: the chat covers the app; closing the panel returns it to its usual size.
  function setMaximized(value) {
    maximized = value;
    panel.classList.toggle('agent-panel--max', value);
    const sidebar = document.getElementById?.('sidebar');
    const main = document.querySelector?.('.main-content');
    if (sidebar) sidebar.inert = value;
    if (main) main.inert = value;
    const button = el('agent-maximize');
    button.dataset.i18nTitle = value ? 'agent.collapse' : 'agent.expand';
    button.title = t(button.dataset.i18nTitle);
  }
  function open(value, focus = false) {
    const hadFocusInside = !value && panel.contains(document.activeElement);
    if (!value) setMaximized(false);
    if (!value) scroll.invalidate();
    if (!value && mode === 'history') modeChat();
    if (document.documentElement.dataset?.mdxLayout !== 'mobile') {
      try { localStorage.setItem('agent-panel-open', value ? '1' : '0'); } catch (_) {}
    }
    panel.classList.toggle('open', value);
    panel.inert = !value;
    el('agent-fab').classList.toggle('hidden', value);
    if (hadFocusInside) el('agent-fab')?.focus?.({ preventScroll: true });
    controller.visible(value);
    fullText.wake();
    providers.setVisible(value);
    memory.visibilityChanged();
    workspace.visibilityChanged();
    nativeHistory.visibilityChanged();
    rows.forEach(row => { row.reasoning.visibilityChanged(); row.steps.forEach(view => { view.worker.visibilityChanged(); view.context.visibilityChanged(); view.commentary.visibilityChanged(); }); });
    if (value) {
      const boot = routeBootstrap === 'pending';
      void providers.refresh().then(() => {
        if (mode === 'history') renderHistory(controller.state, true);
        if (boot && !routeDisposed && !routeUserEpoch && !routeChoices.hasChoice() && !bootstrapApplied) {
          bootstrapApplied = {route: providers.getSelection(), modelOrigin: fallbackOrigin};
        }
      });
      resizeComposer();
      scroll.followBottom();
      if (focus && mode === 'chat') input.focus();
    }
  }
  function statusLabel(state) {
    const keys = { running: 'agent.history_busy', completed: 'agent.history_final', failed: 'agent.history_error', incomplete: 'chat.incomplete', interrupted: 'chat.interrupted' };
    return t(keys[state] || 'agent.history_draft');
  }
  function textNode(parent, className) {
    const node = document.createElement('div'); node.className = className; parent.appendChild(node); return node;
  }
  // Re-inserting an attached node detaches it, and the browser then resets
  // every scroller inside it (an open tool card, the thinking body, a file
  // spoiler), even when the node goes back to the same place. Renders run on
  // every streamed update, so move a node only when it is out of order.
  function place(parent, node, previous) {
    const reference = previous ? previous.nextSibling : parent.firstChild;
    if (node !== reference) parent.insertBefore(node, reference);
    return node;
  }
  // Writing even an identical text replaces its text node and drops the
  // user's selection in it, so settled turns are written only on change.
  function setText(node, value) { if (node.textContent !== value) renderPlainTextInto(node, value); }
  function setAttr(node, name, value) { if (node.getAttribute(name) !== value) node.setAttribute(name, value); }
  function repeatsError(turn, field, body, key) {
    return !!body && (!turn[field + '_truncated'] || complete.has(key)) && (turn.error === body || !!turn.error?.endsWith(': ' + body));
  }
  function paintText(row, turn, field, target) {
    const owner = rows.get(turn.id), source = owner?.turn || turn;
    const immutable = field === 'text' || field.startsWith('steering:');
    const requestID = source.request_id || '', completionID = immutable ? '' : source.completion_id || '';
    const session = selected;
    const entry = fullText.update(target, {session, turnID:turn.id, field, immutable,
      identity:JSON.stringify([session, turn.id, field, requestID, completionID]),
      requestID, completionID, number:source.number,
      revision:immutable ? 0 : source.revision || 0,
      preview:turn[field] || '', truncated:!!turn[field + '_truncated'],
      current:() => selected === session && rows.get(turn.id) === owner && target.isConnected});
    if (target.dataset.textKey !== entry.key) complete.delete(target.dataset.textKey);
    target.dataset.textKey = entry.key;
    if (entry.complete) complete.add(entry.key); else complete.delete(entry.key);
    const value = entry.value, exactError = repeatsError(turn, field, value, entry.key);
    const formatted = !exactError && (field === 'output' || field === 'draft' || field.endsWith(':previous_output'));
    const streaming = formatted && field === 'draft' && source.state === 'running' && !source.error &&
      controller.state.snapshot?.active?.id === source.id;
    if (target._sourceText !== value || target._formatted !== formatted || target._sourceStreaming !== streaming) {
      if (formatted) renderMarkdownInto(target, value, {streaming, onFlush: () => scroll.followBottom()});
      else renderPlainTextInto(target, value);
      target._sourceText = value; target._formatted = formatted; target._sourceStreaming = streaming;
    }
  }
  function preserveCardLayout(anchor = null, fill = false) {
    return scroll.preserve(anchor, fill);
  }
  function disposeRow(row) {
    fullText.forget(row.host);
    scroll.unobserve(row.host);
    row.quota.dispose();
    row.reasoning.dispose();
    row.loopRecovery.dispose();
    row.fallback.dispose();
    row.steering.dispose();
    row.questions.dispose();
    row.toolLayout.dispose();
    row.steps.forEach(view => { view.commentary.dispose(); view.build.dispose(); view.project.dispose(); view.worker.dispose(); view.context.dispose(); view.details.dispose(); });
    row.host.remove();
  }
  function isToolFormatRejection(step) {
    return step.state === 'rejected' && !step.request && !step.intent && step.receipt?.ok === false &&
      step.receipt.may_have_executed !== true && ['invalid_tool_call', 'incomplete_tool_reply'].includes(step.receipt.error?.code);
  }
  function toolFormatStatus(turn, step, durable, active) {
    const saved = value => Number.isSafeInteger(value.revision) && value.revision > 0 && Number.isSafeInteger(durable) && value.revision <= durable;
    if (turn.mode !== 'tools/8' || !['running', 'completed'].includes(turn.state) || turn.error || turn.cause ||
      !isToolFormatRejection(step) || !saved(step)) return '';
    const index = turn.steps.indexOf(step);
    const accepted = turn.steps.slice(index + 1).some(next => next.revision > step.revision && saved(next) &&
      typeof next.request?.tool === 'string' && !!next.request.tool && typeof next.intent?.capability === 'string' && !!next.intent.capability &&
      ['dispatch_intent', 'completed', 'failed', 'uncertain'].includes(next.state));
    const answer = turn.state === 'completed' && saved(turn) && turn.revision > step.revision &&
      step.completion_id && turn.completion_id && turn.completion_id !== step.completion_id && typeof turn.output === 'string' && !!turn.output.trim();
    if (accepted || answer) return 'chat.tool_format_corrected';
    return active && turn.state === 'running' ? 'chat.tool_format_correcting' : '';
  }
  function renderTools(row, turn, durable, active, activitySteps = new Map(), {superseded = false, pendingNextTurn = false, activityAfter = ''} = {}) {
    const keep = new Set((turn.steps || []).map(step => step.id));
    for (const [id, view] of row.steps) if (!keep.has(id)) { view.commentary.dispose(); view.build.dispose(); view.project.dispose(); view.worker.dispose(); view.context.dispose(); view.details.dispose(); view.group.remove(); row.steps.delete(id); }
    row.steering.update(selected, turn);
    row.loopRecovery.update(turn);
    row.fallback.update(turn);
    row.questions.update(selected,turn,{disabled:!!controller.state.snapshot?.storage_error||controller.state.snapshot?.origin==='legacy'||pendingNextTurn,superseded});
    row.toolLayout.begin();
    let previous = placeConversationInputs(row.tools,0,null,place,row.steering,row.questions,row.loopRecovery,row.fallback), stepIndex = 0;
    for (const step of turn.steps || []) {
      let view = row.steps.get(step.id);
      if (!view) {
        const group = textNode(row.tools, 'agent-tool-step'); group.style.display = 'contents';
        const host = textNode(group, 'agent-msg agent-msg--assistant agent-step-card');
        const chip = document.createElement('span'); chip.className = 'agent-chip'; host.appendChild(chip);
        const error = textNode(host, 'settings-desc');
        // Existing history is not a live event. A new step in observed work is.
        const pending = step.state !== 'completed' || !(step.revision <= durable);
        view = { group, host, chip, error, notifyInstall: row.live || row.wasActive || (active && pending) }; row.steps.set(step.id, view);
        view.commentary = createConversationCommentary(group, host, {api, t, preserveLayout: preserveCardLayout,
          visible: () => panel.classList.contains('open') && mode === 'chat',
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view});
        view.build = createConversationBuildCards(host, chip, {
          api, t, preserveLayout: preserveCardLayout,
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view,
          onError: error => showToast(error.message || String(error), 'error'),
          onInstalled(saved, result) {
            const key = `${saved.session}:${saved.turn}:${saved.step}`;
            if (seenInstalls.has(key)) return;
            seenInstalls.add(key);
            if (view.notifyInstall) showToast(`"${result.app}" v${result.version || '?'} — ${t(result.archived === true ? 'agent.chip_updated' : 'agent.chip_installed')}`, 'success');
          },
        });
        view.project = createConversationProjectCards(group, {api, t, preserveLayout: preserveCardLayout,
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view,
          async onContinue(saved, plan) {
            if (selected !== saved.session || rows.get(saved.turn)?.steps.get(saved.step) !== view || controller.state.pending || controller.state.submitting || uploading || queuedForSelected() || !routeReady()) throw new Error(t('development.continue_unavailable'));
            const route = {...providers.getSelection()};
            if (!route.provider || !route.model && /^(api|local):/.test(route.provider)) throw new Error(t('development.continue_unavailable'));
            const message = `Continue the project using saved plan ${plan.plan_ref}, revision ${plan.revision}. Read projects.status and follow the saved choices.`;
            const receipt = await messageQueue.enqueue(saved.session, message, route, [], `project-${plan.plan_ref.slice(5)}-${plan.revision}`);
            if (!receipt) throw new Error(t('development.continue_unavailable'));
            return receipt;
          }});
        view.worker = createConversationWorkerCards(host, chip, {
          api, t, preserveLayout: preserveCardLayout,
          visible: () => panel.classList.contains('open') && mode === 'chat',
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view,
        });
        view.context = createConversationContextChip(host, chip, {
          api, t, preserveLayout: preserveCardLayout,
          visible: () => panel.classList.contains('open') && mode === 'chat',
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view,
        });
        view.details = createConversationToolDetails(host, chip, {
          api, t, preserveLayout: preserveCardLayout,
          current: saved => selected === saved.session && rows.get(saved.turn)?.steps.get(saved.step) === view,
        });
      }
      // Long instruction bodies are paged out of snapshots. Their bounded
      // host-projected topic still identifies the saved instruction card;
      // request args and partial JSON previews are not delivery evidence.
      const deliveredTopic = step.result_truncated ? step.instruction_topic : step.receipt?.result?.topic;
      const topic = step.request?.tool === 'instructions.read' && step.state === 'completed' && step.receipt?.ok === true &&
        !step.receipt.error && step.receipt.may_have_executed !== true && Number.isSafeInteger(step.revision) &&
        step.revision > 0 && step.revision <= durable && typeof deliveredTopic === 'string' && deliveredTopic;
      view.project.update(selected, turn, step, durable, !active && step === turn.steps.at(-1));
      const hasProjectCard = view.project.hasCard();
      previous = row.toolLayout.step(view, step, previous, !!activitySteps.get(step.id)?.changed, !!topic, hasProjectCard);
      if (step.id === activityAfter) {
        if (hasProjectCard) place(view.group, row.activity, view.host); else previous = place(row.tools, row.activity, previous);
      }
      view.commentary.update(selected, turn, step);
      previous = placeConversationInputs(row.tools,++stepIndex,previous,place,row.steering,row.questions,row.loopRecovery,row.fallback);
      const selection = activitySteps.get(step.id);
      const hasQuestion=(turn.questions||[]).some(question=>question.step_id===step.id);
      view.host.classList.toggle('hidden',hasQuestion||hasProjectCard);
      if(hasQuestion||hasProjectCard){view.details.clear();continue;}
      if (selection) {
        // A provisional activity.set row may already have an open inspector.
        // Its durable projection is a mode badge, not an inspectable tool card.
        view.details.clear();
        view.host.classList.add('agent-mode-tag');
        view.host.classList.remove('agent-msg--warning');
        view.error.classList.add('hidden');
        renderActivity({activity: view.host, activityChip: view.chip}, selection.activity, t, selection.changed);
        continue;
      }
      const request = step.request, intent = step.intent;
      const app = intent?.app || (typeof request?.args?.app === 'string' ? request.args.app : '');
      const capability = intent?.capability || (typeof request?.args?.tool === 'string' ? request.args.tool : '');
      const label = request?.tool === 'apps.call' && app && capability ? `${app}.${capability}` : request?.tool || t('groups.tools');
      const formatStatus = toolFormatStatus(turn, step, durable, active);
      const formatError = isToolFormatRejection(step);
      const correcting = formatStatus === 'chat.tool_format_correcting';
      const failed = !formatStatus && ['failed', 'uncertain', 'rejected'].includes(step.state);
      const warning = failed || correcting;
      const status = step.state === 'dispatch_intent' ? t('agent.stage_tool') : step.state === 'completed' ? statusLabel('completed') : step.state === 'uncertain' ? t('chat.tool_uncertain') : statusLabel('failed');
      const title = formatStatus ? t(formatStatus) : [status, step.receipt?.error?.code].filter(Boolean).join(' · ');
      setText(view.error, correcting ? t(formatStatus) : formatStatus ? '' : [step.state === 'uncertain' ? t('chat.tool_uncertain') : '', step.receipt?.error?.message].filter(Boolean).join(' · '));
      view.error.classList.toggle('hidden', !warning || !view.error.textContent);
      view.host.classList.toggle('agent-msg--warning', warning);
      // The chip is written once per render by its owner: a worker or context
      // card paints all of it, a build card its label, otherwise this row.
      view.worker.update(selected, turn, step, durable);
      view.context.update(selected, turn, step, durable, active);
      const exclusive = view.worker.ownsChip() || view.context.ownsChip();
      if (!exclusive) {
        const base = topic ? 'agent-mode-chip agent-mode-chip--docs' : 'agent-chip';
        const className = view.chip.classList.contains('agent-chip--app') ? `${base} agent-chip--app` : base;
        if (view.chip.className !== className) view.chip.className = className;
        if (view.chip.dataset.state !== step.state) view.chip.dataset.state = step.state;
        if (view.chip.title !== title) view.chip.title = title;
      }
      view.host.classList.toggle('agent-mode-tag', !!topic || view.context.ownsChip());
      view.build.update(selected, turn, step, durable);
      if (!exclusive && !view.build.ownsChip()) {
        const name = formatError && (correcting || !formatStatus) ? t('chat.tool_format_error') : formatStatus ? t(formatStatus) : label;
        const text = topic ? `📚 ${t('agent.docs_loaded')}: ${topic}` : `${warning ? '⚠' : '◉'} ${name}`;
        setText(view.chip, text);
        setAttr(view.chip, 'aria-label', `${topic ? text : name}: ${title}`);
      }
      view.details.update(selected, turn, step, durable);
    }
    return previous;
  }
  function isHiddenPlanContinuation(turn) {
    if (!turn || turn.attachments?.length) return false;
    if (typeof turn.request_id === 'string' && /^project-[a-f0-9]{64}-\d+$/.test(turn.request_id)) return true;
    return typeof turn.text === 'string' && /^Continue the project using saved plan plan-[a-f0-9]{64}, revision \d+\. Read projects\.status and follow the saved choices\.$/.test(turn.text);
  }
  function renderRows(state) {
    const keep = new Set(state.turns.map(turn => turn.id));
    for (const [id, row] of rows) if (!keep.has(id)) { disposeRow(row); rows.delete(id); }
    // Rows follow the notice; a queued message bubble stays after them.
    let previous = nativeHistory.placeAfter(notice);
    let previousActivity = '';
    const latestTurnID = state.turns.at(-1)?.id;
    for (const turn of state.turns) {
      let row = rows.get(turn.id);
      if (!row) {
        const host = document.createElement('section'); host.className = 'agent-turn'; host.dataset.turn = turn.id;
        const user = textNode(host, 'agent-msg agent-msg--user');
        const userContent = textNode(user, 'agent-response-text');
        const files = textNode(user, 'agent-message-files hidden');
        const activity = textNode(host, 'agent-msg agent-mode-tag hidden');
        const activityChip = textNode(activity, 'agent-mode-chip');
        const tools = textNode(host, 'agent-tool-sequence');
        const answer = textNode(host, 'agent-msg agent-msg--assistant');
        const content = textNode(answer, 'agent-response-text');
        const detail = textNode(host, 'agent-msg'); detail.dataset.outcome = 'true';
        const live = (observedTurnNumber !== null && Number.isSafeInteger(turn.number) && turn.number > observedTurnNumber) ||
          pendingRequests.has(`${selected}:${turn.request_id}`);
        row = { host, user, userContent, files, activity, activityChip, tools, steps: new Map(), answer, content, emptyReply: null, emptyChip: null, detail, live, wasActive: false };
        row.steering = createConversationSteering({container:tools, paintText, place});
        row.toolLayout = createConversationToolLayout(tools, place);
        row.loopRecovery = createConversationLoopRecovery({t});
        row.fallback = createConversationFallback({t});
        row.quota = createConversationQuota({parent:host,api,t,preserveLayout:preserveCardLayout,
          current:saved=>selected===saved.session&&rows.get(saved.turn)===row,refresh:()=>controller.refresh()});
        row.questions = createConversationQuestions({container:tools,api,t,place,preserveLayout:preserveCardLayout,
          current:saved=>selected===saved.session&&rows.get(saved.turn)===row,refresh:()=>controller.refresh()});
        row.reasoning = reasoning.createRow(answer, () => {
          answer.classList.toggle('hidden', !row.hasText && !row.reasoning.hasAnswer() && !row.emptyReply);
        });
        rows.set(turn.id, row);
        scroll.observe(host);
      }
      pendingRequests.delete(`${selected}:${turn.request_id}`);
      // Ordinal order; existing nodes keep their DOM identity and position.
      previous = place(messages, row.host, previous);
      const activeTurn = state.snapshot?.active?.id === turn.id;
      const quota = row.quota.update(selected, turn, state.snapshot?.quota_settings,
        {settingsError:state.snapshot?.quota_settings_error,
          disabled: !!state.snapshot?.storage_error || state.snapshot?.origin === 'legacy' || activeTurn && !!state.snapshot?.live?.stopping});
      const timeline = activityTimeline(turn, previousActivity, state.snapshot?.durable_revision || 0);
      const activityChanged = timeline.rowChanged;
      previousActivity = timeline.previous;
      const superseded = !!latestTurnID && turn.id !== latestTurnID;
      const pendingNextTurn = !activeTurn && turn.state !== 'running' && !!state.pending;
      const presentation = `${document.documentElement?.lang}:${mode}:${panel.classList.contains('open')}:${Math.min(state.snapshot?.durable_revision || 0, turn.revision || 0)}:${renderRows.languageEpoch || 0}:${activityChanged}:${timeline.stamp}:${superseded}:${pendingNextTurn}`;
      // Reconciliation preserves turn objects at the same revision. A settled
      // row needs no content, tool-card or Markdown work for another turn's delta.
      if (row.turn === turn && !activeTurn && !row.wasActive && turn.state !== 'running' && row.presentation === presentation) continue;
      row.turn = turn; row.presentation = presentation;
      const hiddenUser = isHiddenPlanContinuation(turn) || (!turn.text && !turn.text_truncated && !turn.attachments?.length);
      row.user.classList.toggle('hidden', hiddenUser);
      if (!hiddenUser) paintText(row.user, turn, 'text', row.userContent);
      renderConversationFiles(row.files, selected, turn.attachments || []);
      renderActivity(row, turn.activity, t, activityChanged);
      if (!timeline.after) place(row.host, row.activity, row.user);
      const toolTail = renderTools(row, turn, state.snapshot?.durable_revision, activeTurn, timeline.steps, {superseded, pendingNextTurn, activityAfter: timeline.after});
      row.wasActive = activeTurn;
      const field = turn.state === 'completed' || turn.output || turn.output_truncated ? 'output' : 'draft';
      paintText(row.answer, turn, field, row.content);
      const answerTitle = turn.reported_model ? `${t('agent.model')}: ${turn.reported_model}` : '';
      if (row.answer.title !== answerTitle) row.answer.title = answerTitle;
      const hasText = !!row.content._sourceText?.trim() || (!!turn[field + '_truncated'] && !complete.has(row.content.dataset.textKey));
      row.hasText = hasText;
      row.reasoning.update(selected, turn, activeTurn ? state.snapshot.live || {} : null, row.steps, new Map([...row.steering.reasoningTargets(), ...row.loopRecovery.reasoningTargets(), ...row.fallback.reasoningTargets()]), state.thinking);
      row.toolLayout.finish(row.answer, toolTail);
      const durableRev = state.snapshot?.durable_revision || 0;
      const lastStep = Array.isArray(turn.steps) && turn.steps.length ? turn.steps[turn.steps.length - 1] : null;
      const endedOnProjectPlan = !!(lastStep && lastStep.request?.tool === 'projects.plan' && lastStep.state === 'completed' &&
        lastStep.receipt?.ok === true && !lastStep.receipt.error && lastStep.receipt.may_have_executed !== true &&
        !lastStep.result_truncated && lastStep.receipt.result?.state === 'input_required' &&
        Number.isSafeInteger(lastStep.revision) && lastStep.revision > 0 && lastStep.revision <= durableRev);
      // Stop cancels the call itself; its "context canceled" in older turns is not an error.
      const userStopped = turn.cause === 'user_stop';
      const turnError = userStopped && turn.error === 'context canceled' ? '' : turn.error;
      const emptyReply = !hasText && !endedOnProjectPlan && !turnError && !userStopped && ['completed', 'incomplete', 'failed', 'interrupted'].includes(turn.state);
      if (emptyReply) {
        if (!row.emptyReply) {
          row.emptyReply = textNode(row.answer, 'agent-empty-reply');
          row.emptyChip = document.createElement('span'); row.emptyChip.className = 'agent-chip'; row.emptyReply.appendChild(row.emptyChip);
        }
        setText(row.emptyChip, t('agent.empty_reply'));
      } else { row.emptyReply?.remove(); row.emptyReply = row.emptyChip = null; }
      row.answer.classList.toggle('hidden', !hasText && !row.reasoning.hasAnswer() && !emptyReply);
      row.reasoning.syncScroll();
      // Some providers repeat their entire streamed error inside a diagnostic wrapper.
      // Compare the full body at a wrapper boundary; partial/truncated text is not a duplicate.
      const body = row.content._sourceText;
      const repeatsBody = repeatsError(turn, field, body, row.content.dataset.textKey);
      const quotaOutcome = quota && (!turnError || turn.cause === 'provider_quota');
      row.content.classList.toggle('hidden', quotaOutcome && repeatsBody);
      if (quotaOutcome && repeatsBody) row.answer.classList.toggle('hidden', !row.reasoning.hasAnswer());
      row.answer.classList.toggle('agent-msg--error', repeatsBody && !quotaOutcome);
      const retryMessage = providerRetryMessage(turn, activeTurn ? state.snapshot.live : null, t);
      row.detail.classList.toggle('agent-msg--provider-retry', !!retryMessage);
      row.detail.classList.toggle('agent-msg--warn', !!retryMessage || ['incomplete', 'interrupted'].includes(turn.state));
      row.detail.classList.toggle('agent-msg--error', !retryMessage && !['incomplete', 'interrupted'].includes(turn.state));
      if (retryMessage) setAttr(row.detail, 'role', 'status'); else row.detail.removeAttribute('role');
      // A built-in route without its engine page reads as one translated
      // sentence; the server's English diagnostic stays in the tooltip.
      const unavailable = builtinUnavailableMessage(turn, t);
      setAttr(row.detail, 'title', retryMessage || unavailable ? turn.error || '' : '');
      setText(row.detail, retryMessage || [statusLabel(turn.state), unavailable || turn.cause, unavailable || repeatsBody ? '' : contextWindowWarning(turnError, t) || turnError].filter(Boolean).join(' · '));
      row.detail.classList.toggle('hidden', quotaOutcome || !retryMessage && ['running', 'completed'].includes(turn.state) && !turn.error);
    }
    if (state.snapshot) {
      const numbers = state.turns.map(turn => turn.number).filter(Number.isSafeInteger);
      observedTurnNumber = Math.max(observedTurnNumber ?? 0, ...numbers);
    }
  }
  function historyTime(timestamp) {
    const date = new Date(timestamp || ''), valid = Number.isFinite(date.getTime());
    const locale = document.documentElement?.lang || 'en';
    if (!valid) return { absolute: '—', relative: t('agent.history_now'), datetime: '' };
    const seconds = Math.max(0, Math.round((Date.now() - date.getTime()) / 1000));
    const [value, unit] = seconds < 45 ? [0, 'second'] : seconds < 90 ? [-1, 'minute'] : seconds < 2700 ? [-Math.round(seconds / 60), 'minute'] : seconds < 5400 ? [-1, 'hour'] : seconds < 79200 ? [-Math.round(seconds / 3600), 'hour'] : seconds < 129600 ? [-1, 'day'] : [-Math.round(seconds / 86400), 'day'];
    return { absolute: new Intl.DateTimeFormat(locale, { day: '2-digit', month: 'short', hour: '2-digit', minute: '2-digit' }).format(date), relative: new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(value, unit), datetime: date.toISOString() };
  }
  // History cards are keyed by conversation and rebuilt only when what they
  // show changes: the list is re-read while any conversation streams, and a
  // card replaced between press and release swallows the click.
  const historyCards = new Map();
  const historyKey = session => session.creation ? 'new:' : `id:${session.id}`;
  function historyView(session, index, options) {
    const current = session.creation ? !openedID : session.id === openedID;
    const label = session.state === 'creating' ? t('agent.history_pending') : statusLabel(session.state);
    const title = session.title || t('agent.history_new');
    const provider = options.find(option => option.value === session.provider)?.textContent || session.provider || '';
    const count = Number.isSafeInteger(session.message_count) && session.message_count >= 0 ? `${session.message_count} ${t('agent.history_messages')}` : '';
    const timestamp = session.last_active || session.created_at, formatted = historyTime(timestamp);
    return {
      id: session.id, current, latest: index === 0, label, title,
      status: session.state === 'creating' ? 'pending' : session.state === 'running' ? 'busy' : session.state === 'completed' ? 'final' : session.error || ['failed', 'incomplete', 'interrupted'].includes(session.state) ? 'error' : 'draft',
      scope: session.edit_target?.app ? `${t('agent.history_app', 'APP')} · ${session.edit_target.app}` : t(session.origin === 'legacy' ? 'chat.legacy' : 'agent.history_chat'),
      currentLabel: t('agent.history_current'), latestLabel: t('agent.history_latest'),
      footer: [provider, session.model, count].filter(Boolean).join(' · '), absolute: formatted.absolute, error: session.error || '',
      aria: [current ? t('agent.history_current') : '', title, label, provider, session.model, formatted.absolute].filter(Boolean).join(', '),
      deleteLabel: t('agent.history_delete', 'Delete conversation'),
      // Updated in place: they change with every activity of the conversation.
      live: { timestamp: timestamp || '', datetime: formatted.datetime, relative: formatted.relative },
    };
  }
  function historyItem(key, view, node) {
    const item = node('div', 'agent-history-item'); item.setAttribute('role', 'listitem');
    const card = node('button', 'agent-history-card', item); card.type = 'button'; card.dataset.sessionId = view.id;
    card.dataset.status = view.status; card.setAttribute('aria-current', String(view.current));
    card.setAttribute('aria-busy', String(!!openingID && view.id === openingID));
    const top = node('div', 'agent-history-card-top', card), context = node('div', 'agent-history-card-context', top);
    const badge = (className, parent, text) => node('span', 'agent-history-badge-label', node('span', className, parent), text);
    badge('agent-history-scope', context, view.scope);
    if (view.current) badge('agent-history-marker', context, view.currentLabel);
    if (view.latest) badge('agent-history-marker agent-history-marker--latest', context, view.latestLabel);
    badge('agent-history-status', top, view.label);
    node('h3', 'agent-history-card-title', card, view.title);
    const footer = node('div', 'agent-history-card-footer', card);
    node('span', 'agent-history-provider', footer, view.footer);
    const clock = node('span', 'agent-history-card-time', footer); clock.setAttribute('aria-hidden', 'true');
    const relative = node('time', 'agent-history-time-relative', clock); relative.title = view.absolute;
    node('span', 'agent-history-time-absolute', clock, `· ${view.absolute}`);
    if (view.error) node('div', 'agent-history-card-detail', card, view.error);
    card.setAttribute('aria-label', view.aria);
    card.addEventListener('click', async () => {
      const entry = historyCards.get(key), session = entry?.session;
      if (!session || entry.card !== card || session.id && session.id === openingID) return;
      if (session.creation) { modeChat(true); return; }
      markOpening(session.id);
      await controller.select(session.id);
      if (mode === 'history' && selected === session.id) {
        if (controller.state.snapshot) {
          // History hides the scroller with display:none. Scroll only after
          // showing it, including reopening the already selected conversation.
          modeChat(true); scroll.toBottom();
        }
        else if (controller.state.error) showToast(controller.state.error, 'error');
      }
      if (openingID === session.id) markOpening('');
    });
    const deleteButton = view.id ? createConversationHistoryDelete({parent:item, session:()=>historyCards.get(key)?.session,
      remove:id=>controller.remove(id), t, onError:message=>showToast(message, 'error')}) : null;
    return { item, card, relative, deleteButton };
  }
  function markOpening(id) {
    openingID = id;
    for (const { card } of historyCards.values()) card.setAttribute('aria-busy', String(!!id && card.dataset.sessionId === id));
  }
  function renderHistory(state, force = false) {
    if (selected !== openingID || !selected || state.error) openedID = selected;
    reconcileViewed(state);
    const unreadKey = unreadSignature();
    const signature = [state.sessions, state.activeOverflow, selected, openedID, state.listing, state.listError, state.moreError, state.nextCursor, state.creating, state.createError, state.deleting, state.clearing, ignoreHistory, unreadKey];
    if (!force && historyCache?.every((value, i) => value === signature[i])) return;
    historyCache = signature;
    syncHistoryHeader(state);
    const list = el('agentHistoryList'), top = list.scrollTop;
    const focused = [...list.querySelectorAll('.agent-history-card')].find(card => card.contains(document.activeElement))?.dataset.sessionId;
    const node = (tag, className, parent, text = '') => { const item = document.createElement(tag); item.className = className; item.textContent = text; parent?.appendChild(item); return item; };
    const options = [...(el('agentProviderSelect')?.querySelectorAll('option') || [])];
    const allItems = historyAllItems(state);
    const latestID = allItems[0]?.id;
    const items = ignoreHistory ? allItems.filter(isSessionActiveOrUnviewed) : allItems;
    if (!items.length) {
      historyCards.clear(); list.textContent = '';
      if (state.listing && !state.listLoaded) {
        for (let i = 0; i < 3; i++) node('div', 'agent-history-placeholder', list).setAttribute('aria-hidden', 'true');
      } else {
        const empty = node('div', 'agent-history-empty', list), body = node('div', '', empty);
        const emptyTitle = state.listError ? 'agent.history_load_error' : ignoreHistory ? 'agent.history_active_empty' : 'agent.history_empty';
        const emptyHint = ignoreHistory ? t('agent.history_active_empty_hint') : t('agent.history_empty_hint');
        node('strong', '', body, t(emptyTitle));
        node('span', '', body, state.listError || emptyHint);
        if (state.listError) { const retry = node('button', 'btn btn--sm', body, t('modal.retry')); retry.type = 'button'; retry.addEventListener('click', () => { historyFocus = true; void controller.list(); }); }
      }
    } else {
      const keys = new Set(items.map(historyKey));
      for (const [key, entry] of historyCards) if (!keys.has(key)) { entry.item.remove(); historyCards.delete(key); }
      for (const child of [...list.children]) if (!child.classList.contains('agent-history-item')) child.remove();
      let previous = null;
      items.forEach((session) => {
        const key = historyKey(session), view = historyView(session, session.id === latestID ? 0 : 1, options), sig = JSON.stringify({ ...view, live: null });
        let entry = historyCards.get(key);
        if (!entry || entry.sig !== sig) {
          entry?.item.remove();
          entry = { sig, ...historyItem(key, view, node) }; historyCards.set(key, entry);
        }
        entry.session = session;
        if (entry.deleteButton) entry.deleteButton.disabled = state.clearing || state.deleting?.includes(session.id) || false;
        const { relative } = entry;
        setText(relative, view.live.relative);
        if (relative.dataset.timestamp !== view.live.timestamp) relative.dataset.timestamp = view.live.timestamp;
        if (relative.dateTime !== view.live.datetime) relative.dateTime = view.live.datetime;
        previous = place(list, entry.item, previous);
      });
    }
    if (!ignoreHistory && state.nextCursor) {
      historyMore.textContent=t(state.loadingMore ? 'home.loading' : state.moreError ? 'modal.retry' : 'agent.history_more');
      historyMore.disabled=state.listing || state.clearing; historyMore.title=state.moreError || '';
      list.appendChild(historyMore);
    } else historyMore.remove();
    const cards = [...list.querySelectorAll('.agent-history-card')];
    const target = cards.find(card => card.dataset.sessionId === focused) || (historyFocus ? cards.find(card => card.getAttribute('aria-current') === 'true') || cards[0] || list.querySelector('button') : null);
    // Late provider metadata can replace the focused card after the user has
    // scrolled. WebKit may otherwise scroll it into view after scrollTop is restored.
    if (target && target !== document.activeElement) target.focus({preventScroll:true});
    if (target) historyFocus = false;
    list.scrollTop = top;
    // A scroll/observer notification can arrive during a background refresh.
    // Replay only that blocked intent, with fresh visibility and geometry,
    // after rendering finishes; an ordinary reset must not load extra pages.
    if (historyMorePending && !state.listing) queueMicrotask(moreHistory);
  }
  function render(state) {
    const outer = rendering; rendering = true;
    try { renderPanel(state); } finally {
      rendering = outer;
      // Include the pending/queued message and resized composer, which are
      // rendered after the saved turns. A reader who scrolled away stays put.
      if (!outer) scroll.followBottom();
    }
  }
  function renderPanel(state) {
    // Capture before any DOM/layout changes, including a wheel movement whose scroll event is still queued.
    if (selected === state.selected) scroll.capture();
    if (selected !== state.selected) {
      if (uploading && uploading.session !== state.selected) uploading = null;
      drafts.set(selected, input.value);
      scroll.reset();
      selected = state.selected; rows.forEach(disposeRow); rows.clear(); fullText.reset(); complete.clear(); observedTurnNumber = null;
      setDraft(state.pending?.body.text || drafts.get(selected) || '');
      selectContextLogSession(selected);
      memory.changed();
    }
    if (selected && state.pending?.body.request_id) pendingRequests.add(`${selected}:${state.pending.body.request_id}`);
    if (state.pending && rejectedDrafts.get(selected)?.request_id !== state.pending.body.request_id) rejectedDrafts.delete(selected);
    const recoverDraft = state.pending?.body || rejectedDrafts.get(selected);
    if (recoverDraft?.attachments?.length) {
      const id = selected, request = recoverDraft.request_id;
      void attachments.restorePendingIDs(id, recoverDraft.attachments, () => selected === id &&
        (controller.state.pending?.body.request_id === request || rejectedDrafts.get(id)?.request_id === request));
    }
    const snapshot = state.snapshot, legacy = snapshot?.origin === 'legacy';
    const imported = snapshot?.native?.origin === 'imported';
    nativeHistory.update(snapshot);
    routeChoices.update(state);
    renderEditTarget(snapshot);
    reconcileViewed(state);
    empty.classList.toggle('hidden', !!selected && !snapshot || state.turns.length > 0 || legacy || imported || !!snapshot?.edit_target);
    setText(olderLabel, t('chat.older')); older.classList.toggle('hidden', !state.nextBefore);
    const warning = snapshot?.storage_error || state.createError || state.error || contextWindowWarning(state.turns.at(-1)?.error, t) || (legacy ? t('chat.legacy_hint') : '');
    setText(notice, warning); notice.classList.toggle('hidden', !warning);
    if (mode === 'history') renderHistory(state);
    const active = snapshot?.active, live = snapshot?.live;
    const pending = state.pending;
    const queue = queuedForSelected();
    const status = el('agentStatus'); status.classList.toggle('hidden', !active && !pending && !state.creating && !queue);
    const processed = live?.prompt_processed ?? 0, total = live?.prompt_total;
    const percent = prefillPercent(live);
    const exactPrefill = percent !== null &&
      (live.phase === 'prefill' || (['', 'decode', 'thinking', 'reasoning', 'streaming'].includes(live.phase || '') && processed < total && !(live.completion_tokens > 0)));
    const phase = exactPrefill ? 'prefill' : live?.phase === 'decode' ? (live.reasoning && !active?.draft ? 'reasoning' : 'streaming') : live?.phase;
    // 'queued': the built-in engine's single slot is busy with another
    // conversation or job; this call waits its turn (Stop cancels the wait).
    const waitingForAnswer=snapshot?.questions?.some(question=>question.state==='waiting'&&question.turn_id===active?.id);
    const quotaWaiting = phase === 'quota_wait' || phase === 'quota_retry';
    const phaseLabel = waitingForAnswer ? t('agent.question_waiting') : quotaWaiting ? t(phase === 'quota_retry' ? 'agent.quota_retrying' : 'agent.quota_pending') : phase === 'provider_retry' ? t('agent.provider_waiting', 'Waiting for the service…') : phase === 'loop_recovery' ? t('agent.loop_retry') : ['prefill', 'streaming', 'tool', 'queued', 'waiting_approval'].includes(phase) ? t(`agent.stage_${phase}`) : t('agent.thinking');
    const stopping = !!active && (!!state.stopping || !!live?.stopping);
    const lastStep = active?.steps?.at(-1);
    // A record or recall the agent asked for owns an exact durable tool intent and
    // is named for what it does; only real context maintenance reads as optimization.
    const memoryTool = lastStep?.request?.tool;
    const memoryPending = !!active && !waitingForAnswer && phase === 'tool' && ['memory.record', 'memory.recall'].includes(memoryTool) &&
      lastStep.state === 'dispatch_intent' && lastStep.intent?.capability === memoryTool &&
      Number.isSafeInteger(lastStep.revision) && lastStep.revision > 0 && lastStep.revision <= snapshot.durable_revision;
    const memoryLabel = !memoryPending ? '' : memoryTool === 'memory.record' ? t('agent.memory_recording', 'Saving to memory…') : t('agent.memory_recalling', 'Searching memory…');
    // A CLI agent's own native context compaction reports the same state.
    const optimizing = (!!active && live?.phase === 'compacting') || (lastStep?.request?.tool === 'context.optimize' && lastStep.state === 'dispatch_intent' && lastStep.intent?.capability === 'context.optimize' && lastStep.revision > 0 && lastStep.revision <= snapshot.durable_revision);
    setText(el('agentStatusText'), queue ? t('agent.engine_queued', 'The engine is loading — the message will be sent once it is ready') : state.creating ? t('agent.history_pending') : stopping ? t('agent.stopping_generation') : optimizing ? t('agent.context_compacting') : memoryLabel || (active ? phaseLabel : pending ? t(state.submitting ? 'agent.sending' : 'chat.checking') : ''));
    const tps = live?.tokens_per_second;
    const numeric = !active || stopping || optimizing || memoryLabel || waitingForAnswer || phase === 'tool' || phase === 'queued' || phase === 'waiting_approval' || phase === 'loop_recovery' || phase === 'provider_retry' || quotaWaiting ? '' : exactPrefill ? `${percent}%` :
      phase !== 'prefill' && Number.isFinite(tps) && tps > 0 ? `${tps >= 100 ? Math.round(tps) : tps.toFixed(1)} ${t('agent.tps')}` : '';
    metrics.update(`${selected}:${active?.id}:${active?.completion_id}:${phase}:${live?.progress_mode}:${document.documentElement?.lang}:${renderRows.languageEpoch || 0}`, numeric,
      !active || !['running', undefined].includes(active.state) || live?.progress_mode === 'terminal');
    el('agentStop').classList.toggle('hidden', !active && !queue); el('agentStop').disabled = stopping;
    setText(retry, t('chat.retry')); retry.classList.toggle('hidden', !pending?.retryable); retry.disabled = state.submitting;
    // Temporary admission/loading must not blur the composer or dismiss the
    // keyboard. Keep its draft locked until delivery is resolved, but focusable.
    input.disabled = !!legacy || !!snapshot?.storage_error;
    messageQueue.update(snapshot,mode==='chat');
    input.readOnly = !!pending || (!!selected && !snapshot) || !!queue || !!uploading || messageQueue.isSubmitting();
    el('agentSend').disabled = input.disabled || input.readOnly || state.submitting || !!queue || !routeReady();
    el('agentProviderSelect')?.setAttribute('aria-busy', String(routeBootstrap === 'pending'));
    el('agent-new-chat').disabled = state.submitting;
    providers.setDisabled?.(!!pending || !!legacy || !!uploading || routeHold?.session === selected || !!selected&&!snapshot || !!snapshot?.storage_error || !!snapshot?.composer_route_error);
    attachments.update({disabled: input.disabled || input.readOnly || state.submitting});
    workspace.update(snapshot,state.selected);
    applyMode();
    renderRows(state); renderQueuedNative();
  }

  el('agent-fab').addEventListener('click', () => open(true, true));
  el('agent-close').addEventListener('click', () => open(false));
  el('agent-new-chat').addEventListener('click', async () => {
    const created = await controller.create();
    if (created && controller.state.selected === created.id) { modeChat(); input.focus(); }
  });
  el('agent-history-toggle').addEventListener('click', () => setMode(mode === 'history' ? 'chat' : 'history', true));
  el('agent-gear').addEventListener('click', () => { setMode(mode === 'settings' ? 'chat' : 'settings'); if (mode === 'settings') void loadProviderSettings('rescan'); });
  el('agent-maximize').addEventListener('click', () => setMaximized(!maximized));
  // A phone shows the chat full screen already, without this button.
  window.matchMedia?.(mobileLayoutQuery).addEventListener?.('change', event => { if (event.matches) setMaximized(false); });
  el('agentSend').addEventListener('click', async () => {
    if (!routeReady()) return;
    const text = input.value, route = {...providers.getSelection()}, batch = attachments.capture();
    if ((!text.trim() && !batch.length) || uploading) return;
    input.focus({ preventScroll: true });
    if (!route.provider) { showToast(t('agent.select_provider'), 'warning'); return; }
    if (!route.model && /^(api|local):/.test(route.provider)) { showToast(t('chat.model_required'), 'warning'); return; }
    // Sending explicitly returns to the live tail, including when the reader
    // had scrolled up. Later renders follow it until the reader moves again.
    scroll.toBottom();
    let upload = null, hold = null;
    try {
      let fileIDs = [];
      if (batch.length) {
        upload = {session:selected}; uploading = upload; render(controller.state);
        if (!selected) {
          const created = await controller.create(snapshot => {
            if (uploading !== upload || selected !== '' || !sameRoute(route, providers.getSelection())) return false;
            upload.session = snapshot.id; drafts.set(snapshot.id, text); attachments.move('', snapshot.id); return true;
          });
          if (!created) return;
        }
        const current = () => uploading === upload && selected === upload.session && sameRoute(route, providers.getSelection());
        fileIDs = await attachments.prepare(upload.session, batch, current);
        if (!fileIDs || !current()) return;
      }
      if (controller.state.snapshot?.active || messageQueue.hasPending() || messageQueue.hasUnresolved(selected,text,route,fileIDs)) {
        const owner=selected;
        const queued=await messageQueue.enqueue(owner,text,route,fileIDs);
        if(queued){attachments.accepted(owner,fileIDs);if(selected===owner&&input.value===text)setDraft('');if(drafts.get(owner)===text)drafts.delete(owner);}
        return;
      }
      if (route.provider.startsWith('builtin:')) { await queueNativeSend(text, route, fileIDs); return; }
      const id = selected;
      if (!upload) hold = routeHold = {session: id};
      const receipt = await controller.submit(text, route, upload ? () => uploading === upload && selected === id && sameRoute(route, providers.getSelection())
        : ({sessionID, created}) => { if (created) hold.session = sessionID; return true; }, fileIDs);
      if (receipt) attachments.accepted(receipt.session_id, fileIDs);
      if (receipt?.session_id === selected && input.value === text) { const restore = preserveCardLayout(); setDraft(''); restore(); }
    } catch (error) { if (!upload || uploading === upload) showToast(formatFriendlyError(error, t), 'error'); }
    finally {
      if (upload && uploading === upload) { uploading = null; render(controller.state); }
      if (hold && routeHold === hold) { routeHold = null; render(controller.state); }
    }
  });
  input.addEventListener('keydown', event => { if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) { event.preventDefault(); if (!el('agentSend').disabled) el('agentSend').click(); } });
  input.addEventListener('input', () => { resizeComposer(); scroll.followBottom(); });
  older.addEventListener('click', async () => {
    const restore = scroll.preservePrepend();
    older.disabled = true;
    try { await controller.older(); restore(); } finally { older.disabled = false; }
  });
  retry.addEventListener('click', () => { input.focus({ preventScroll: true }); void controller.retry(); });
  el('agentStop').addEventListener('click', () => { if (queuedForSelected()) cancelQueuedNative(selected); else void controller.stop(); });
  listen('agent_session_changed', event => controller.changed(event.payload));
  listen('connected', () => { void controller.list(); if (panel.classList.contains('open')) { void controller.refresh(); void memory.refresh(); } });
  window.addEventListener('focus', () => { void memory.refresh(); });
  document.addEventListener('mdx:lang-changed', () => { historyCache = null; renderRows.languageEpoch = (renderRows.languageEpoch || 0) + 1; render(controller.state); memory.relabel(); nativeHistory.relabel(); });
  document.addEventListener('keydown', event => { if (event.key === 'Escape' && panel.classList.contains('open') && mode === 'history') { event.preventDefault?.(); modeChat(); el('agent-history-toggle').focus(); } });
  providers.setVisible(false);
  window.addEventListener('pagehide', () => { routeDisposed = true; if (currentPanel?.controller === controller) currentPanel = null; uploading = null; metrics.dispose(); attachments.dispose(); workspace.dispose(); messageQueue.dispose(); routeChoices.dispose(); currentProvider.dispose(); cancelAllQueuedNatives(false); clearInterval(historyClock); historyMenu.dispose(); historyObserver?.disconnect(); controller.dispose(); memory.dispose(); nativeHistory.dispose(); document.removeEventListener('mdx:providers-changed', providersChanged); providers.dispose(); rows.forEach(disposeRow); rows.clear(); fullText.dispose(); scroll.dispose(); }, { once: true });
  function routeReady() { return !providers.hasPendingChoice?.() && (routeBootstrap === 'ready' || routeUserEpoch > 0 || !!routeChoices?.hasChoice()); }
  async function restoreCurrentRoute() {
    try {
      const saved = await currentProvider.load();
      if (routeDisposed) return;
      // History/pending turns and a real choice made while GET was in flight
      // belong to this window. A global default must not replace any of them.
      let appliedSaved = false;
      if (!routeUserEpoch && !routeChoices.hasChoice() && saved.revision > 0) {
        if (!saved.provider) throw new Error('Invalid current provider preference');
        fallbackOrigin = 'explicit';
        appliedSaved = true;
        bootstrapError = null; bootstrapApplied = null; restoringBootstrap = true;
        const restored = {provider: saved.provider, model: saved.model || '', effort: saved.effort || ''};
        try { await providers.setSelection(restored, {modelOrigin: 'explicit'}); }
        finally { restoringBootstrap = false; }
        if (!routeDisposed && !routeUserEpoch && !routeChoices.hasChoice()) {
          bootstrapApplied = {route: providers.getSelection(), modelOrigin: 'explicit'};
        }
      }
      if (routeDisposed) return;
      const deferredError = appliedSaved ? null : bootstrapError;
      bootstrapError = null;
      const shouldFlushError = !!deferredError && !routeUserEpoch && !routeChoices.hasChoice();
      routeBootstrap = 'ready';
      render(controller.state);
      if (shouldFlushError) showToast(deferredError, 'error');
      const pending = pendingPassiveRoute; pendingPassiveRoute = null;
      if (pending && pending.owner === selected && sameRoute(pending.route, providers.getSelection())) providerChanged(pending.route);
    } catch (error) {
      if (routeDisposed) return;
      routeBootstrap = 'failed'; pendingPassiveRoute = null; bootstrapError = null; bootstrapApplied = null; restoringBootstrap = false;
      showToast(formatFriendlyError(error, t), 'error'); render(controller.state);
    }
  }
  void restoreCurrentRoute();
  // Refresh keeps this window's selected conversation. A separate window has
  // its own sessionStorage and starts blank; loading history waits for opening.
  void controller.list();
  render(controller.state);
  // Restore any text that waited for a built-in model load when the page closed.
  try {
    const savedPending = readLocalJSON(BUILTIN_PENDING_KEY, []);
    if (Array.isArray(savedPending) && savedPending.length) {
      localStorage.removeItem(BUILTIN_PENDING_KEY);
      for (const item of savedPending) {
        if (!item?.text) continue;
        if (item.session && !drafts.has(item.session)) drafts.set(item.session, item.text);
        else if (!input.value) setDraft(item.text);
      }
    }
  } catch (_) {}
  panel.inert = !panel.classList.contains('open');
  try { if (localStorage.getItem('agent-panel-open') === '1') open(true, true); } catch (_) {}
  const instance = {
    open: () => open(true, true), controller,
    async startDevelopmentConversation(description) {
      if (controller.state.submitting || uploading) throw new Error(t('development.agent_busy', 'Wait for the current send or model preparation to finish'));
      const value = String(description || '').trim();
      if (!value) throw new Error(t('development.describe_stack', 'Describe the stack to add'));
      const request = t('development.agent_request', 'Create a stack provider project for Multidex. Implement the provider contract, templates, instructions and conformance tests. Keep source code included. Requested stack:') + '\n\n' + value;
      const created = await controller.create(snapshot => { drafts.set(snapshot.id, request); return true; });
      if (!created || controller.state.selected !== created.id) throw new Error(controller.state.createError || t('development.agent_create_failed', 'The new conversation could not be opened'));
      open(true); modeChat(); input.focus();
      return created;
    },
    async editAppVersion(name, version, channel = '', prefillDraft = '') {
      if (!name || !version || controller.state.submitting) return;
      open(true); modeChat();
      const draftText = String(prefillDraft || '').trim();
      const onCreated = draftText ? (snapshot => { drafts.set(snapshot.id, draftText); return true; }) : undefined;
      const created = await controller.create(onCreated, {app: name, version, ...(['stable', 'beta', 'nightly'].includes(channel) ? {channel} : {})});
      if (created && controller.state.selected === created.id && panel.classList.contains('open')) input.focus();
      return created;
    },
  };
  currentPanel = instance;
  return instance;
}

function readLocalJSON(key, fallback) {
  try { const raw = localStorage.getItem(key); return raw ? JSON.parse(raw) : fallback; } catch (_) { return fallback; }
}
function readStorage(key, fallback) {
  try { const raw = sessionStorage.getItem(key); return raw ? JSON.parse(raw) : fallback; } catch (_) { return fallback; }
}
function writeStorage(key, value) { try { sessionStorage.setItem(key, JSON.stringify(value)); } catch (_) {} }
