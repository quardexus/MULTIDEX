import { renderPlainTextInto } from './conversation-markdown.js';
import { createConversationReasoning } from './conversation-reasoning.js';
import { createConversationToolDetails } from './conversation-tool-details.js';
import { createConversationWorkerCards } from './conversation-worker-cards.js';
import { createConversationQuestions } from './conversation-questions.js';
import { createConversationSteering } from './conversation-steering.js';
import { placeConversationInputs } from './conversation-input-timeline.js';
import { createConversationLoopRecovery } from './conversation-loop-recovery.js';
import { createConversationFallback } from './conversation-fallback.js';
import { createConversationCommentary } from './conversation-commentary.js';
import { createConversationToolLayout } from './conversation-tool-layout.js';
import { providerRetryMessage } from './conversation-provider-retry.js';
import { createConversationQuota } from './conversation-quota.js';
import { createConversationText } from './conversation-text.js';

// A child card observes its run and can answer its explicitly saved questions.
// Reuse the parent's readers, retaining DOM identity per step.
export function createWorkerProgress(host, {api, t, visible, preserveLayout}) {
  const node = (tag, className, parent) => {
    const value = document.createElement(tag); value.className = className; parent.appendChild(value); return value;
  };
  const stepsHost = node('div', 'agent-worker-steps agent-tool-sequence', host);
  const answer = node('div', 'agent-msg agent-msg--assistant', host);
  const output = node('div', 'agent-response-text', answer);
  const status = node('div', 'settings-desc', host);
  const steps = new Map();
  let disposed = false, session = '', turnID = '', following = true, currentTurn = null, currentLive = null, quotaVisible = false, textError = '';
  const quota = createConversationQuota({parent:host,api,t,preserveLayout,
    current:saved=>!disposed&&saved.session===session&&saved.turn===turnID});
  const put = (element, value) => { if (element.textContent !== value) renderPlainTextInto(element, value); };
  const atBottom = () => host.scrollHeight - host.clientHeight - host.scrollTop <= 1;
  const follow = () => { if (!disposed && following && visible()) host.scrollTop = host.scrollHeight; };
  const changed = () => { answer.classList.toggle('hidden', !output.textContent && !reasoning.hasAnswer()); follow(); };
  const place=(parent,item,previous)=>{const expected=previous?previous.nextSibling:parent.firstChild;if(expected!==item)parent.insertBefore(item,expected);return item;};
  const toolLayout=createConversationToolLayout(stepsHost,place);
  const questions=createConversationQuestions({container:stepsHost,api,t,place,preserveLayout,
    current:saved=>!disposed&&saved.session===session&&saved.turn===turnID});
  const fullText = createConversationText({api, visible, changed: element => {
    const restore = preserveLayout(element, true); put(element, element._fullEntry.value);
    if (element === output) output.classList.toggle('hidden', !element.textContent);
    textError = ''; paintStatus(); changed(); restore();
  }, onError: error => { textError = error.message || t('chat.result_read_error'); paintStatus(); }});
  function paintStatus() {
    if (!currentTurn || disposed) return;
    const retryMessage = providerRetryMessage(currentTurn, currentLive, t);
    status.classList.toggle('agent-msg--provider-retry', !!retryMessage);
    status.classList.toggle('agent-msg--warn', !!retryMessage);
    status.title = retryMessage ? currentTurn.error || '' : '';
    put(status, retryMessage || [currentTurn.error, currentLive?.phase === 'loop_recovery' ? t('agent.loop_retry') : '', textError,
      output._fullEntry && !output._fullEntry.complete && !textError ? t('home.loading') : ''].filter(Boolean).join(' · '));
    status.classList.toggle('hidden', !status.textContent || quotaVisible && (!currentTurn.error || currentTurn.cause === 'provider_quota'));
  }
  function paintText(record, field, element) {
    const owner = session, id = turnID, requestID = currentTurn?.request_id || '';
    const immutable = field.startsWith('steering:'), completionID = immutable ? '' : currentTurn?.completion_id || '';
    const entry = fullText.update(element, {session:owner, turnID:id, field, immutable,
      identity:JSON.stringify([owner,id,field,requestID,completionID]), requestID, completionID, number:currentTurn?.number,
      preview:record[field] || '', truncated:!!record[field + '_truncated'], revision:immutable ? 0 : currentTurn?.revision || 0,
      current:() => !disposed && session === owner && turnID === id && element.isConnected &&
        (currentTurn?.request_id || '') === requestID && (immutable || (currentTurn?.completion_id || '') === completionID)});
    element._fullEntry = entry; put(element, entry.value);
  }
  const steering=createConversationSteering({container:stepsHost,place,paintText:(_host,record,field,element)=>paintText(record,field,element)});
  const loopRecovery=createConversationLoopRecovery({t});
  const fallback=createConversationFallback({t});
  const reasoning = createConversationReasoning({api, t, visible, preserveLayout}).createRow(answer, changed);
  const onScroll = () => { following = atBottom(); };
  const onWheel = event => { if (event.deltaY < 0) following = false; };
  const onKey = event => { if (['ArrowUp', 'PageUp', 'Home'].includes(event.key)) following = false; };
  host.addEventListener('scroll', onScroll);
  host.addEventListener('wheel', onWheel, {passive: true});
  host.addEventListener('keydown', onKey);
  host.setAttribute('tabindex', '0');

  function update(snapshot, turn) {
    if (disposed) return;
    if (session !== snapshot.id || turnID !== turn.id) textError = '';
    session = snapshot.id; turnID = turn.id; currentTurn = turn;
    const turns = Array.isArray(snapshot.turns) ? snapshot.turns : [];
    const latestID = snapshot.active?.id || turns.at(-1)?.id;
    const superseded = !!latestID && turn.id !== latestID;
    questions.update(session,turn,{disabled:!!snapshot.storage_error||snapshot.origin==='legacy',superseded});
    steering.update(session,turn);
    loopRecovery.update(turn);
    fallback.update(turn);
    toolLayout.begin();
    let previous = placeConversationInputs(stepsHost,0,null,place,steering,questions,loopRecovery,fallback),stepIndex=0;
    const present = new Set();
    for (const step of turn.steps || []) {
      present.add(step.id);
      let view = steps.get(step.id);
      if (!view) {
        const group = node('div', 'agent-worker-step agent-tool-step', stepsHost); group.style.display = 'contents';
        const card = node('div', 'agent-msg agent-tool-call agent-step-card', group);
        const chip = node('span', 'agent-chip', card);
        const error = node('div', 'settings-desc', card);
        const details = createConversationToolDetails(card, chip, {api, t, preserveLayout,
          current: saved => !disposed && saved.session === session && saved.turn === turnID && steps.has(saved.step)});
        const worker = createConversationWorkerCards(card, chip, {api, t, visible, preserveLayout,
          current: saved => !disposed && saved.session === session && saved.turn === turnID && steps.has(saved.step)});
        const commentary = createConversationCommentary(group, card, {api, t, preserveLayout, visible,
          current: saved => !disposed && saved.session === session && saved.turn === turnID && steps.get(saved.step)?.commentary === commentary});
        view = {group, host: card, chip, error, details, worker, commentary}; steps.set(step.id, view);
      }
      previous = toolLayout.step(view, step, previous);
      view.commentary.update(session, turn, step);
      previous = placeConversationInputs(stepsHost,++stepIndex,previous,place,steering,questions,loopRecovery,fallback);
      const hasQuestion=(turn.questions||[]).some(question=>question.step_id===step.id);
      view.host.classList.toggle('hidden',hasQuestion);
      if(hasQuestion){view.details.clear();continue;}
      const tool = step.request?.tool || step.intent?.capability || '';
      const topic = tool === 'instructions.read' ? step.request?.args?.topic || step.intent?.args?.topic : '';
      view.worker.update(session, turn, step, snapshot.durable_revision);
      if (!view.worker.ownsChip()) { put(view.chip, topic ? `📚 ${topic}` : tool); view.chip.title = step.state || ''; }
      put(view.error, step.receipt?.error?.message || '');
      view.error.classList.toggle('hidden', !step.receipt?.error?.message);
      view.details.update(session, turn, step, snapshot.durable_revision);
    }
    for (const [id, view] of steps) if (!present.has(id)) { view.commentary.dispose(); view.details.dispose(); view.worker.dispose(); view.group.remove(); steps.delete(id); }
    const field = turn.state === 'completed' || turn.output || turn.output_truncated ? 'output' : 'draft';
    paintText(turn, field, output);
    output.classList.toggle('hidden', !output.textContent);
    const live = currentLive = snapshot.active?.id === turn.id ? snapshot.live || {} : null;
    reasoning.update(session, turn, live, steps, new Map([...steering.reasoningTargets(), ...loopRecovery.reasoningTargets(), ...fallback.reasoningTargets()]));
    toolLayout.finish(answer, previous);
    answer.classList.toggle('hidden', !output.textContent && !reasoning.hasAnswer());
    quotaVisible = quota.update(session, turn, snapshot.quota_settings,
      {settingsError:snapshot.quota_settings_error, disabled: !!snapshot.storage_error || snapshot.origin === 'legacy' || !!live?.stopping});
    paintStatus();
    follow();
  }
  return {update, follow, visibilityChanged() { fullText.wake(); reasoning.visibilityChanged(); for (const view of steps.values()) { view.worker.visibilityChanged(); view.commentary.visibilityChanged(); } follow(); },
    dispose() {
      disposed = true; fullText.dispose(); reasoning.dispose();questions.dispose();steering.dispose();loopRecovery.dispose();fallback.dispose();quota.dispose();
      toolLayout.dispose();
      for (const view of steps.values()) { view.commentary.dispose(); view.details.dispose(); view.worker.dispose(); }
      steps.clear(); host.removeEventListener('scroll', onScroll); host.removeEventListener('wheel', onWheel); host.removeEventListener('keydown', onKey);
    }};
}
