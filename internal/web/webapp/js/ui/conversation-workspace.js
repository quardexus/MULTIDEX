import { createRequestID } from '../api.js';
import { createScheduleTime, scheduleDescription } from './conversation-schedule-time.js';
import { createScheduleRoute } from './conversation-schedule-route.js';
import { createScheduleFallback } from './conversation-schedule-fallback.js';
import { createScheduleLogs, scheduleQuery } from './conversation-schedule-logs.js';
import { confirmDialog } from './confirm-dialog.js';

// The visible plan is a projection of durable tool receipts. Editing schedules
// uses the same host API as app instances; this view never runs a local timer task.
export function createConversationWorkspace({composer, controls, api, t, route, visible, createSession, openSession, onError}) {
  const node = (tag, cls, parent) => { const el = document.createElement(tag); el.className = cls; parent?.appendChild(el); return el; };
  const text = (el, value) => { if (el.textContent !== value) el.textContent = value; };
  const button = (parent, cls, id, handler) => { const el = node('button', cls, parent); el.type = 'button'; el.id = id; el.addEventListener('click', handler); return el; };
  const logs = createScheduleLogs({api, t, fallbackFocus: () => scheduleButton});
  const taskTitle = job => job.title?.trim() || job.session_title || job.text?.slice(0,120) || job.id;
  const taskLogs = (job, trigger) => logs.open({...job, title: taskTitle(job)}, trigger);
  function trashButton(parent, handler) {
    const el = button(parent, 'btn btn--sm agent-schedule-delete', '', handler);
    const svg = document.createElementNS?.('http://www.w3.org/2000/svg', 'svg') || document.createElement('svg');
    for (const [key, value] of Object.entries({viewBox:'0 0 24 24',width:'15',height:'15',fill:'none',stroke:'currentColor','stroke-width':'1.7','stroke-linecap':'round','stroke-linejoin':'round','aria-hidden':'true'})) svg.setAttribute(key,value);
    const path = document.createElementNS?.('http://www.w3.org/2000/svg', 'path') || document.createElement('path');
    path.setAttribute('d','M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15M10 10v7M14 10v7');svg.appendChild(path);el.appendChild(svg);
    return el;
  }
  function labelTrash(el, job) {
    el.title = `${t('agent.schedule_remove')}: ${taskTitle(job)}`; el.setAttribute('aria-label', el.title);
  }
  const scheduleButton = button(controls, 'agent-composer-action', 'agentSchedulesToggle', () => toggle('schedules'));
  const clock = document.createElementNS?.('http://www.w3.org/2000/svg', 'svg') || document.createElement('svg');
  for (const [key, value] of Object.entries({viewBox: '0 0 24 24', width: '18', height: '18', fill: 'none', stroke: 'currentColor', 'stroke-width': '1.6', 'stroke-linecap': 'round', 'stroke-linejoin': 'round', 'aria-hidden': 'true'})) clock.setAttribute(key, value);
  const clockFace = document.createElementNS?.('http://www.w3.org/2000/svg', 'circle') || document.createElement('circle');
  clockFace.setAttribute('cx', '12'); clockFace.setAttribute('cy', '12'); clockFace.setAttribute('r', '8'); clock.appendChild(clockFace);
  const hands = document.createElementNS?.('http://www.w3.org/2000/svg', 'path') || document.createElement('path');
  hands.setAttribute('d', 'M12 7v5l3 2'); clock.appendChild(hands); scheduleButton.appendChild(clock);
  const planButton = button(controls, 'agent-composer-action agent-plan-toggle', 'agentPlanToggle', () => toggle('plan'));
  const pane = node('section', 'agent-workspace hidden'); pane.id = 'agentWorkspace'; composer.before(pane);
  const header = node('header', 'agent-workspace-header', pane), title = node('h3', '', header);
  const titleLabel = node('span', '', title), schedulesSpinner = node('span', 'btn-spinner agent-schedules-spinner hidden', title);
  schedulesSpinner.setAttribute('role','status');
  const close = button(header, 'agent-memory-close', 'agentWorkspaceClose', () => toggle(tab)); close.textContent = '×';
  const planBody = node('div', 'agent-workspace-body', pane), explanation = node('p', 'agent-plan-explanation', planBody);
  const planList = node('ol', 'agent-plan-list', planBody); planList.id = 'agentPlanList';
  const planEmpty = node('p', 'muted', planBody);
  const schedulesBody = node('div', 'agent-workspace-body', pane);
  const schedulesStatus = node('p', 'muted agent-schedules-status', schedulesBody);
  const currentHeading = node('h4', '', schedulesBody);
  const schedulesList = node('div', 'agent-schedules-list', schedulesBody); schedulesList.id = 'agentSchedulesList';
  const otherHeading = node('h4', '', schedulesBody);
  const otherList = node('div', 'agent-schedules-list', schedulesBody); otherList.id = 'agentOtherSchedulesList';
  const appsHeading = node('h4', '', schedulesBody);
  const appsList = node('div', 'agent-schedules-list', schedulesBody); appsList.id = 'agentModuleSchedulesList';
  const add = button(schedulesBody, 'btn btn--sm', 'agentScheduleAdd', () => void addTask());
  const form = node('form', 'agent-schedule-form hidden', schedulesBody); form.id = 'agentScheduleForm';
  const fields = {}, labels = {};
  for (const [key, tag] of [['title','input'],['text','textarea']]) {
    const label = node('label', '', form); labels[key] = node('span', '', label);
    fields[key] = node(tag, '', label); fields[key].name = key; fields[key].id = 'agentSchedule_' + key;
    if (tag === 'input') fields[key].type = 'text';
    fields[key].maxLength = key === 'text' ? 131072 : 200;
  }
  fields.text.required = true; fields.text.rows = 4;
  const timing = createScheduleTime({parent:form,t});
  const modelRoute = createScheduleRoute({parent:form,api,t,
    inherit:()=>snapshot?.instance?.provider?snapshot.instance:snapshot?.turns?.at(-1)||{},
    onError:error=>onError(error.message||String(error))});
  const fallbackRoute = createScheduleFallback({parent:form,api,t,onError:error=>onError(error.message||String(error))});
  const refreshLabels=()=>timing.refreshLabels();
  document.addEventListener('mdx:lang-changed',refreshLabels);
  const formActions = node('div', 'agent-schedule-actions', form);
  const save = node('button', 'btn btn--sm', formActions); save.type = 'submit'; save.id = 'agentScheduleSave';
  const cancel = button(formActions, 'btn btn--sm', 'agentScheduleCancel', () => { form.classList.add('hidden'); modelRoute.reset(); fallbackRoute.reset(); });
  let sessionID = '', snapshot = null, tab = '', epoch = 0, poll = 0, disposed = false, loading = false, readonly = true, busy = false;
  let editing = null, editingJob = null, draftID = '', jobs = [], status = '';
  let overview = [], overviewStatus = '', schedulesLoaded = false;
  let creating = false, deletePending = false, toggleEpoch = 0;
  const openedPlans = new Set(), planRows = new Map(), jobRows = new Map(), overviewRows = new Map();
  const path = id => `/api/v1/agent/sessions/${encodeURIComponent(id)}/schedules`;
  const current = (id, token) => !disposed && sessionID === id && epoch === token;
  const activePlan = () => snapshot?.plan?.steps?.some(step => step.status === 'pending' || step.status === 'in_progress') ? snapshot.plan : null;

  function toggle(value) {
    toggleEpoch++;
    tab = tab === value ? '' : value;
    render();
    if (tab === 'schedules') void refresh();
  }
  function renderPlan() {
    const plan = activePlan(), steps = plan?.steps || [];
    for (const [index, row] of planRows) if (index >= steps.length) { row.host.remove(); planRows.delete(index); }
    steps.forEach((step, index) => {
      let row = planRows.get(index);
      if (!row) {
        const host = node('li', 'agent-plan-step', planList), icon = node('span', 'agent-plan-marker', host), label = node('span', '', host);
        row = {host,icon,label}; planRows.set(index,row);
      }
      row.host.dataset.status = step.status;
      row.host.setAttribute('aria-label', `${t('agent.plan_' + step.status)}: ${step.step}`);
      text(row.icon, step.status === 'completed' ? '✓' : step.status === 'in_progress' ? '●' : '○');
      row.icon.setAttribute('aria-hidden','true'); text(row.label,step.step);
    });
    text(explanation,plan?.explanation || ''); explanation.classList.toggle('hidden',!explanation.textContent);
    text(planEmpty,t('agent.plan_empty')); planEmpty.classList.toggle('hidden',!!steps.length);
    const completed = steps.filter(step => step.status === 'completed').length;
    text(planButton,t('agent.plan') + (steps.length ? ` ${completed}/${steps.length}` : ''));
  }
  function renderJobs() {
    const keep = new Set(jobs.map(job => job.id));
    for (const [id,row] of jobRows) if (!keep.has(id)) {row.host.remove();jobRows.delete(id);}
    for (const job of jobs) {
      let row=jobRows.get(job.id);
      if (!row) {
        const host=node('article','agent-schedule',schedulesList), header=node('div','agent-schedule-header',host), heading=node('strong','',header);
        const detail=node('div','muted',host), error=node('div','agent-schedule-error',host);
        const actions=node('div','agent-schedule-actions',host);
        row={host,heading,detail,error};
        row.edit=button(actions,'btn btn--sm','',()=>edit(row.job));
        row.pause=button(actions,'btn btn--sm','',()=>void mutate(row.job.id,'PUT',{enabled:!row.job.enabled}));
        row.logs=button(actions,'btn btn--sm agent-schedule-logs-button','',()=>taskLogs({...row.job,kind:'agent',session_id:sessionID},row.logs));
        row.remove=trashButton(header,()=>void removeTask({...row.job,kind:'agent',session_id:sessionID},row.remove));
        jobRows.set(job.id,row);
      }
      row.job={...job,session_title:job.session_title || snapshot?.title};
      text(row.heading,taskTitle(row.job));
      const next = job.exhausted ? t('agent.schedule_finished','Scheduled run sent') : job.enabled && job.next_run ? new Date(job.next_run).toLocaleString(document.documentElement?.lang || 'en') : t('agent.schedule_paused');
      text(row.detail,`${scheduleDescription(job,t)}\n${t('agent.schedule_next')}: ${next}${job.last_state ? '\n'+job.last_state : ''}`);
      text(row.error,job.last_error || ''); row.error.classList.toggle('hidden',!job.last_error);
      text(row.edit,t('agent.schedule_edit')); text(row.pause,t(job.enabled?'agent.schedule_pause':'agent.schedule_resume'));
      text(row.logs,t('modal.logs'));labelTrash(row.remove,row.job);
      row.edit.disabled=row.pause.disabled=row.remove.disabled=readonly || busy;
      row.pause.classList.toggle('hidden',!!job.exhausted);
    }
    renderOverview();
    const empty = !jobs.length && !overview.length;
    // Background polling keeps the existing content and geometry; only the
    // first read needs a visible loading placeholder.
    const initialLoading = loading && !schedulesLoaded;
    schedulesBody.setAttribute('aria-busy',String(loading));
    text(schedulesStatus,[status,overviewStatus].filter(Boolean).join('\n') || (!initialLoading && empty ? t('agent.schedules_empty') : ''));
    schedulesStatus.classList.toggle('hidden',!schedulesStatus.textContent);
    schedulesStatus.classList.toggle('agent-schedules-empty',!status&&!overviewStatus&&!initialLoading&&empty);
  }
  function renderOverview() {
    const selectedJobs=new Set(jobs.map(job=>job.id));
    const other=overview.filter(job=>job.kind==='agent' && !(job.session_id===sessionID && selectedJobs.has(job.id)));
    const modules=overview.filter(job=>job.kind==='module_cron');
    const key=job=>JSON.stringify([job.kind,job.owner?.id,job.session_id,job.id]);
    const keep=new Set([...other,...modules].map(key));
    for(const [id,row] of overviewRows)if(!keep.has(id)){row.host.remove();overviewRows.delete(id);}
    text(currentHeading,t('agent.schedules_current','This conversation')); currentHeading.classList.toggle('hidden',!jobs.length&&!other.some(job=>job.session_id===sessionID));
    text(otherHeading,t('agent.schedules_other','Other conversations and agents')); otherHeading.classList.toggle('hidden',!other.some(job=>job.session_id!==sessionID));
    text(appsHeading,t('agent.schedules_apps','Application timers')); appsHeading.classList.toggle('hidden',!modules.length);
    for(const job of [...other,...modules]) {
      const module=job.kind==='module_cron', id=key(job);
      let row=overviewRows.get(id);
      if(!row) {
        const host=node('article','agent-schedule',module?appsList:job.session_id===sessionID?schedulesList:otherList), header=node('div','agent-schedule-header',host), heading=node('strong','',header);
        const source=node('div','muted',host), detail=node('div','muted',host), hint=node('div','muted',host);
        const actions=node('div','agent-schedule-actions',host);
        row={host,heading,source,detail,hint};
        row.open=button(actions,'btn btn--sm','',()=>void openOverview(row.job));
        row.logs=button(actions,'btn btn--sm agent-schedule-logs-button','',()=>taskLogs(row.job,row.logs));
        row.remove=trashButton(header,()=>void removeTask(row.job,row.remove));
        overviewRows.set(id,row);
      }
      row.job=job;
      text(row.heading,taskTitle(job));
      const owner=job.owner?.kind==='app'?`${t('agent.schedule_app','Application')}: ${job.owner.id}`:t('agent.schedule_agent','Agent');
      text(row.source,module?`${owner} · ${job.to}.${job.tool}`:`${owner} · ${job.session_title||job.session_id}`);
      const next=job.exhausted?t('agent.schedule_finished','Scheduled run sent'):!job.enabled?t('agent.schedule_paused'):job.next_run?new Date(job.next_run).toLocaleString(document.documentElement?.lang||'en'):t('agent.schedule_pending','Awaiting next run');
      const last=job.last_run?`\n${t('agent.schedule_last','Last run')}: ${new Date(job.last_run).toLocaleString(document.documentElement?.lang||'en')}`:'';
      text(row.detail,`${scheduleDescription(job,t)}\n${t('agent.schedule_next')}: ${next}${last}${job.last_state?' · '+job.last_state:''}`);
      text(row.hint,module?t('agent.schedule_manage_app','Manage this timer in its application.'):t('agent.schedule_manage_conversation','Open its conversation to edit or pause this task.'));
      text(row.open,t(module?'agent.schedule_open_app':'agent.schedule_open_conversation',module?'Open application':'Open conversation'));
      row.open.disabled=module?!job.owner?.id:!openSession||!job.session_id;
      text(row.logs,t('modal.logs'));labelTrash(row.remove,job);
      row.remove.disabled=busy || (module?!job.owner?.id:!job.session_id);
    }
  }
  async function openOverview(job) {
    if(disposed)return;
    try {
      if(job.kind==='module_cron')await (await import('./apps.js')).openInstalledApp(job.owner.id);
      else await openSession?.(job.session_id);
    } catch(error){if(!disposed)onError(error.message||String(error));}
  }
  async function removeTask(job, opener) {
    if(disposed || busy || deletePending)return;
    const token=epoch;
    deletePending=true;
    let confirmed;
    try { confirmed=await confirmDialog({
      title:t('agent.schedule_remove_title','Delete scheduled task?'),
      message:t('agent.schedule_remove_confirm','Delete “{name}”? This only removes the schedule; its conversation or application stays.').replace('{name}',taskTitle(job)),
      confirmLabel:t('agent.schedule_remove'),cancelLabel:t('modal.cancel'),destructive:true,opener
    }); } finally {deletePending=false;}
    if(!confirmed || disposed || token!==epoch || busy)return;
    const owner=sessionID, mutationToken=++epoch;
    busy=true;loading=false;render();
    try {
      await api('DELETE',`/api/v1/schedules/item?${scheduleQuery(job)}`);
      if(!current(owner,mutationToken))return;
      // A confirmed deletion stays removed even if the following list refresh
      // is unavailable. Never keep an editor pointed at its deleted task.
      jobs=jobs.filter(local=>!(job.kind==='agent' && job.session_id===owner && local.id===job.id));
      overview=overview.filter(item=>scheduleQuery(item)!==scheduleQuery(job));
      if(job.kind==='agent' && job.session_id===owner && editing===job.id) {
        editing=editingJob=null;form.classList.add('hidden');modelRoute.reset();fallbackRoute.reset();
      }
      status='';await refresh();
      if(current(owner,mutationToken) && !opener?.isConnected)scheduleButton.focus({preventScroll:true});
    } catch(error) {
      if(current(owner,mutationToken)){status=error.message||String(error);onError(status);}
    } finally {if(current(owner,mutationToken)){busy=false;render();}}
  }
  function render() {
    if (disposed) return;
    renderPlan(); renderJobs();
    scheduleButton.setAttribute('aria-label',t('agent.schedules'));
    planButton.disabled = !sessionID;
    planButton.setAttribute('aria-expanded',String(tab==='plan')); scheduleButton.setAttribute('aria-expanded',String(tab==='schedules'));
    planButton.title=t('agent.plan'); scheduleButton.title=t('agent.schedules');
    pane.classList.toggle('hidden',!tab || !visible());
    planBody.classList.toggle('hidden',tab!=='plan'); schedulesBody.classList.toggle('hidden',tab!=='schedules');
    text(titleLabel,t(tab==='schedules'?'agent.schedules':'agent.plan')); close.title=t('agent.close'); close.setAttribute('aria-label',close.title);
    schedulesSpinner.classList.toggle('hidden',tab!=='schedules'||!loading||schedulesLoaded);
    schedulesSpinner.setAttribute('aria-label',t('agent.schedules_loading'));
    text(add,t('agent.schedule_add')); add.disabled=creating || busy || (sessionID ? readonly : !createSession);
    add.setAttribute('aria-busy',String(creating));
    text(save,t('agent.schedule_save')); text(cancel,t('modal.cancel')); save.disabled=cancel.disabled=readonly || busy;
    for (const key of Object.keys(fields)) { text(labels[key],t('agent.schedule_'+key)); fields[key].disabled=readonly || busy; }
    timing.setDisabled(readonly||busy);modelRoute.setDisabled(readonly||busy);fallbackRoute.setDisabled(readonly||busy);
    void modelRoute.refreshInheritance();
    if(tab!=='schedules' || !visible()){clearTimeout(poll);poll=0;}
    else if(!poll)poll=setTimeout(()=>{poll=0;void refresh();},10000);
  }
  async function refresh() {
    if(disposed || loading)return;
    const id=sessionID, token=epoch; loading=true;render();
    try {
      const [local,all]=await Promise.allSettled([id?api('GET',path(id)):Promise.resolve({schedules:[]}),api('GET','/api/v1/schedules')]);
      if(current(id,token)) {
        schedulesLoaded=true;
        if(local.status==='fulfilled'){jobs=local.value.schedules||[];status='';}else status=local.reason.message||String(local.reason);
        if(all.status==='fulfilled') {
          overview=all.value.schedules||[];
          overviewStatus=all.value.unavailable?.length?t('agent.schedules_partial','Some schedulers are unavailable; this list may be incomplete.'):'';
        } else overviewStatus=all.reason.message||String(all.reason);
      }
    }
    finally{if(current(id,token)){loading=false;render();}}
  }
  async function addTask() {
    if(disposed || creating || busy)return;
    if(sessionID){edit(null);return;}
    if(!createSession)return;
    const intent=toggleEpoch, ownsView=()=>!disposed && toggleEpoch===intent && visible();
    creating=true;render();
    try {
      // Viewing an empty schedule is read-only. Allocate its conversation only
      // when adding a task, using the controller's normal selection ownership.
      const created=await createSession(ownsView);
      if(!ownsView() || !created?.id || sessionID!==created.id)return;
      tab='schedules';render();edit(null);void refresh();
    } catch(error) {
      if(ownsView()){status=error.message||String(error);onError(status);}
    } finally {creating=false;render();}
  }
  function edit(job) {
    if(readonly||busy)return;
    editing=job?.id||null;
    editingJob=job;
    try { draftID=editing||createRequestID(); } catch(error){onError(error.message);return;}
    const selectedRoute=route() || {};
    for(const key of Object.keys(fields))fields[key].value=job?.[key]||'';
    timing.reset(job);
    void modelRoute.setSelection(job||selectedRoute);
    void fallbackRoute.setSelection(job?.fallback);
    form.classList.remove('hidden'); fields.text.focus({preventScroll:true});
  }
  async function mutate(id, method, body, submitting = false) {
    if(readonly||busy)return;
    const owner=sessionID,token=++epoch;busy=true;loading=false;render();
    try {await api(method,path(owner)+(id?'/'+encodeURIComponent(id):''),body);if(current(owner,token)){status='';if(submitting){form.classList.add('hidden');modelRoute.reset();fallbackRoute.reset();}await refresh();}}
    catch(error){if(current(owner,token)){status=error.message||String(error);onError(status);}}
    finally{if(current(owner,token)){busy=false;render();}}
  }
  form.addEventListener('submit',event=>{
    event.preventDefault();
    if(readonly||busy)return;
    let timingPatch, fallback;
    try {timingPatch=timing.getPatch();fallback=fallbackRoute.getSelection();} catch(error){onError(error.message);return;}
    const body={...Object.fromEntries(Object.entries(fields).map(([key,field])=>[key,field.value])),...modelRoute.getSelection(),...timingPatch,fallback};
    if(editingJob?.exhausted&&Object.keys(timingPatch).length)body.enabled=true;
    if(!editing)body.id=draftID;
    void mutate(editing,editing?'PUT':'POST',body,true);
  });
  return {
    update(value, selectedID=value?.id||'') {
      if(sessionID !== selectedID) {
        logs.close();
        sessionID=selectedID;epoch++;loading=false;busy=false;jobs=[];status='';overview=[];overviewStatus='';schedulesLoaded=false;tab='';form.classList.add('hidden');
        editing=editingJob=null;modelRoute.reset();fallbackRoute.reset();
        for(const row of jobRows.values())row.host.remove();jobRows.clear();
      }
      snapshot=value;
      readonly=!sessionID||!value||value.origin==='legacy'||!!value.storage_error;
      if(activePlan()) {
        if(!openedPlans.has(sessionID)){openedPlans.add(sessionID);if(!tab)tab='plan';}
      } else if(openedPlans.delete(sessionID) && tab==='plan') {
        // A durable clear or all-completed plan retires this panel only.
        // Turn completion, failure and Stop never complete its pending steps.
        tab='';
      }
      render();
    },
    visibilityChanged:render,
    dispose(){disposed=true;epoch++;clearTimeout(poll);logs.dispose();timing.dispose();modelRoute.dispose();fallbackRoute.dispose();document.removeEventListener('mdx:lang-changed',refreshLabels);}
  };
}
