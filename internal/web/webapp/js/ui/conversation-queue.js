import { createRequestID } from '../api.js';
import { createQueueMarquee } from './conversation-queue-marquee.js';

// Queue execution belongs to the host. This view only publishes user intents
// and projects the saved queue; closing a browser never cancels a queued task.
export function createConversationQueue({composer,api,t,onChange,onError,onEffortAdjusted=()=>{},refresh}) {
  const root=document.createElement('div');root.className='agent-message-queue hidden';root.id='agentMessageQueue';composer.before(root);
  let session='',snapshot=null,unavailableSnapshot=null,revision=null,items=[],busy=false,disposed=false,visible=true,epoch=0;
  const rows=new Map();
  // Only a force action performed in this presentation may produce a notice.
  // Saved steering history alone is never an instruction to replay toasts.
  const pendingSteers=new Set(),acceptedSteers=new Set();
  let recovered={};try{recovered=JSON.parse(sessionStorage.getItem('mdx-queue-pending')||'{}');}catch(_){}
  const pending=new Map(Object.entries(recovered||{}));
  const persist=()=>{try{sessionStorage.setItem('mdx-queue-pending',JSON.stringify(Object.fromEntries(pending)));}catch(_){}};
  const terminal=item=>['accepted','cancelled'].includes(item.state);
  const hiddenPlanContinuation=item=>!item?.attachments?.length&&((typeof item?.request_id==='string'&&/^project-[a-f0-9]{64}-\d+$/.test(item.request_id))||(typeof item?.text==='string'&&/^Continue the project using saved plan plan-[a-f0-9]{64}, revision \d+\. Read projects\.status and follow the saved choices\.$/.test(item.text)));
  const supportsSteering=()=>snapshot?.steer_supported===true&&snapshot!==unavailableSnapshot;
  const path=id=>`/api/v1/agent/sessions/${encodeURIComponent(id)}/queue`;
  const put=(node,value)=>{if(node.textContent!==value)node.textContent=value;};
  function acceptSteer(item) {
    if(!pendingSteers.has(item?.request_id)||item.state!=='accepted'||item.durable!==true||item.delivery_uncertain===true)return;
    pendingSteers.delete(item.request_id);acceptedSteers.add(item.request_id);
    const adjustment=item.effort_adjustment;
    if(adjustment?.reason!=='active_turn_effort_locked'||typeof adjustment.requested!=='string'||typeof adjustment.applied!=='string'||
      adjustment.requested===adjustment.applied||typeof adjustment.provider!=='string'||!adjustment.provider)return;
    const label=value=>value||t('agent.effort_default','default').toLocaleLowerCase();
    const providers={'cli:codex':'Codex','cli:claude':'Claude Code','cli:agy':'Antigravity'};
    const values={requested:label(adjustment.requested),applied:label(adjustment.applied),provider:providers[adjustment.provider]||adjustment.provider};
    const message=t('agent.queue_steer_effort_adjusted','Message effort changed from {requested} to {applied}: {provider} cannot change effort during the current turn. The message was added to that turn.')
      .replace(/\{(requested|applied|provider)\}/g,(_,name)=>values[name]);
    onEffortAdjusted(message);
  }
  function observeSteers(value) {
    if(!pendingSteers.size||value?.storage_error)return;
    for(const item of items) {
      if(item.durable===true&&['failed','cancelled'].includes(item.state))pendingSteers.delete(item.request_id);
      else acceptSteer(item);
    }
    // Ordinary snapshots omit accepted queue tombstones. Their durable input
    // remains on the active turn, or in turns if completion raced the refresh.
    const durable=value?.durable_revision;
    for(const turn of [value?.active,...(Array.isArray(value?.turns)?value.turns:[])]) {
      if(!turn||!Number.isSafeInteger(durable)||!Number.isSafeInteger(turn.revision)||turn.revision<=0||turn.revision>durable)continue;
      for(const input of turn.steering||[])if(input.accepted_at)acceptSteer({...input,state:'accepted',durable:true});
    }
  }
  function render() {
    const shown=items.filter(item=>!terminal(item)&&!(hiddenPlanContinuation(item)&&!item.error&&item.delivery_uncertain!==true)),keep=new Set(shown.map(item=>item.request_id));
    const supported=supportsSteering();
    for(const [id,row] of rows)if(!keep.has(id)){row.marquee.dispose();row.host.remove();rows.delete(id);}
    for(const item of shown) {
      let row=rows.get(item.request_id);
      if(!row) {
        const host=document.createElement('div');host.className='agent-queued-message';root.appendChild(host);
        const body=document.createElement('div');body.className='agent-queued-body';host.appendChild(body);
        const text=document.createElement('div');text.className='agent-queued-text';body.appendChild(text);
        const error=document.createElement('div');error.className='agent-schedule-error';body.appendChild(error);
        const actions=document.createElement('div');actions.className='agent-queued-actions';host.appendChild(actions);
        const force=document.createElement('button');force.type='button';force.className='agent-queued-action';force.textContent='↑';actions.appendChild(force);
        const cancel=document.createElement('button');cancel.type='button';cancel.className='agent-queued-action';cancel.textContent='×';actions.appendChild(cancel);
        row={host,text,error,actions,force,cancel,item,marquee:createQueueMarquee(text)};rows.set(item.request_id,row);
        force.addEventListener('click',()=>void act(row.item,'steer'));
        cancel.addEventListener('click',()=>void act(row.item,'cancel'));
      }
      row.item=item;
      const files=item.attachments?.length||0;
      row.marquee.setText(item.text||`${t('agent.files_attach')} (${files})`);
      row.text.title=item.text||'';
      put(row.error,item.error||'');row.error.classList.toggle('hidden',!item.error);
      row.force.title=t('agent.queue_steer');row.force.setAttribute('aria-label',row.force.title);
      if(supported){if(row.force.parentNode!==row.actions)row.actions.insertBefore(row.force,row.cancel);}
      else row.force.remove();
      row.cancel.title=t(item.delivery_uncertain?'agent.close':'agent.queue_cancel');row.cancel.setAttribute('aria-label',row.cancel.title);
      const claimed=['steering','dispatching','steer_dispatching'].includes(item.state);
      row.force.disabled=busy||!supported||claimed||item.delivery_uncertain===true||!!snapshot?.storage_error;
      row.cancel.disabled=busy||['dispatching','steer_dispatching'].includes(item.state);
    }
    root.classList.toggle('hidden',!visible||!shown.length);root.setAttribute('aria-label',t('agent.queue'));
  }
  async function act(item,action) {
    if(busy||disposed)return;
    if(action==='steer'&&(!supportsSteering()||rows.get(item.request_id)?.force.disabled))return;
    const owner=session,token=epoch,steerSnapshot=snapshot;
    if(action==='steer'&&!acceptedSteers.has(item.request_id))pendingSteers.add(item.request_id);
    if(action==='cancel')pendingSteers.delete(item.request_id);
    busy=true;render();onChange();
    try {
      let receipt;
      try{receipt=await api(action==='cancel'?'DELETE':'POST',path(owner)+'/'+encodeURIComponent(item.request_id)+(action==='steer'?'/steer':''),action==='steer'?{}:undefined);}
      catch(error){
        // A lost HTTP reply is not a failed delivery and never warrants a
        // second POST. Reconcile the same durable request identity instead.
        if(action==='steer'&&!error.code&&!disposed&&owner===session&&token===epoch){
          try{const result=await api('GET',path(owner));receipt=(result.items||[]).find(value=>value.request_id===item.request_id&&value.durable===true&&['steering','steer_dispatching','accepted'].includes(value.state));}catch(_){}
        }
        if(!receipt)throw error;
      }
      if(!disposed&&owner===session&&token===epoch&&receipt?.request_id===item.request_id&&receipt.durable===true){
        items=items.map(value=>value.request_id===item.request_id?receipt:value);
        if(action==='steer')acceptSteer(receipt);
        if(['failed','cancelled'].includes(receipt.state))pendingSteers.delete(item.request_id);
        render();
      }
      if(!disposed&&owner===session&&token===epoch)await refresh();
    } catch(error){if(!disposed&&owner===session&&token===epoch){
      if(error.code)pendingSteers.delete(item.request_id);
      if(acceptedSteers.has(item.request_id))return;
      if(error.code==='steer_unavailable'){
        // The live capability may disappear between the snapshot and click.
        // Leave the same message queued and refresh the available actions.
        unavailableSnapshot=steerSnapshot;render();
        try{await refresh();}catch(refreshError){if(!disposed&&owner===session&&token===epoch)onError(refreshError.message||String(refreshError));}
        return;
      }
      onError(error.code==='steer_route_mismatch'?t('agent.queue_steer_route_mismatch',error.message):error.message||String(error));
    }}
    finally{if(!disposed&&owner===session&&token===epoch){busy=false;render();onChange();}}
  }
  return {
    update(value,shown=true) {
      if(disposed)return;
      const id=value?.id||'';
      if(id!==session){session=id;epoch++;revision=null;unavailableSnapshot=null;items=[];busy=false;pendingSteers.clear();acceptedSteers.clear();}
      snapshot=value;
      visible=shown;
      if(revision!==value?.queue_revision){revision=value?.queue_revision;items=Array.isArray(value?.queue)?value.queue:value?.queue?.items||[];}
      const requestID = pending.get(id)?.body?.request_id;
      if (requestID && (items.some(item => item.request_id === requestID && item.durable === true) ||
          [value?.active, ...(Array.isArray(value?.turns) ? value.turns : [])].some(turn =>
            turn?.request_id === requestID && turn.revision > 0 && turn.revision <= value.durable_revision))) {
        pending.delete(id); persist();
      }
      observeSteers(value);
      render();
    },
    hasPending(){return items.some(item=>!terminal(item)&&item.state!=='failed');},
    setVisible(shown){if(visible!==shown){visible=shown;render();}},
    hasUnresolved(owner,text,route,attachments=[]) {return pending.get(owner)?.signature===JSON.stringify({text,...route,attachments});},
    isSubmitting(){return busy;},
    forget(owner){if(pending.delete(owner))persist();},
    async enqueue(owner,text,route,attachments=[],requestID='') {
      if(disposed||busy||!owner||owner!==session)return null;
      const token=epoch,body={text,...route,attachments};
      const signature=JSON.stringify(body),prior=pending.get(owner);
      body.request_id=requestID||(prior?.signature===signature?prior.body.request_id:createRequestID());
      pending.set(owner,{signature,body});persist();busy=true;render();onChange();
      try {
        let receipt;
        try {receipt=await api('POST',path(owner),body);}
        catch(error) {
          // A lost POST reply is not permission to enqueue the same intent again.
          try {const result=await api('GET',path(owner));receipt=(result.items||[]).find(item=>item.request_id===body.request_id);} catch(_) {}
          if(!receipt)throw error;
        }
        if(receipt.request_id!==body.request_id||receipt.durable!==true)throw new Error(t('chat.result_changed'));
        pending.delete(owner);persist();
        if(!disposed&&owner===session&&token===epoch){items=[...items.filter(item=>item.request_id!==receipt.request_id),receipt];render();await refresh();}
        return receipt;
      } finally {if(!disposed&&owner===session&&token===epoch){busy=false;render();onChange();}}
    },
    dispose(){disposed=true;epoch++;pendingSteers.clear();acceptedSteers.clear();for(const row of rows.values())row.marquee.dispose();root.remove();rows.clear();},
  };
}
