import { t, currentLang, translationRevision } from '../i18n.js';
import { moduleDisplayName } from './module-metadata.js';
import { decidePermissionBatch, permissionBatchState } from './permission-state.js';

const views=new WeakMap();
const make=(tag,cls,text)=>{const node=document.createElement(tag);if(cls)node.className=cls;if(text!==undefined)node.textContent=text;return node;};
export function permissionEffect(effect) {
  const labels={read:'Read',write:'Write',network:'Network',destructive:'Destructive action',none:'No changes'};
  return t(`permissions.effect_${labels[effect]?effect:'unknown'}`,labels[effect] || 'Unspecified effect');
}
export function permissionBlockedExplanation(row) {
  const reasons={undeclared_capability:['undeclared_capability','The capability is not declared by the requesting app.'],destructive_policy:['destructive_blocked','App-to-app destructive calls are disabled.'],runtime_scope_required:['runtime_scope_required','A request for a specific provider is required.'],unsigned_caller:['unsigned_caller','The requesting app must be signed.'],unavailable_capability:['unavailable_capability','The requested capability is unavailable.']};
  const [key,fallback]=reasons[row.reason] || ['policy_blocked','Blocked by host policy'];
  return t(`permissions.${key}`,fallback);
}
function requestRow(row,blocked) {
  const node=make('div','permission-request-row');node.dataset.effect=row.side_effects || 'unknown';
  const heading=make('div','permission-card-heading');
  heading.append(make('strong','',`${row.app}.${row.tool}`),make('span',`api-effect api-effect--${row.side_effects || 'unknown'}`,permissionEffect(row.side_effects)));
  const state=make('span','api-consent-state',blocked?t('permissions.policy_blocked','Blocked by host policy'):t('permissions.pending','Pending'));
  state.dataset.state=blocked?'blocked':'pending';heading.append(state);node.append(heading);
  if(row.why)node.append(make('p','permission-card-description',row.why));
  if(blocked)node.append(make('p','permission-card-note permission-card-policy-note',permissionBlockedExplanation(row)));
  const info=row.details || {};
  if(info.provider_id){
    const details=make('dl','permission-provider');
    for(const [key,label,value] of [['provider','Provider',info.provider_name || info.provider_id],['destination','Destination',info.destination || '—'],['model','Model',info.model || '—'],['limits','Limits',JSON.stringify(info.limits || {})],['budget','Remaining budget',JSON.stringify(info.budget || {})]])
      details.append(make('dt','',t(`permissions.${key}`,label)),make('dd','',value));
    node.append(details,make('p','permission-card-warning',t('permissions.paid_warning','Prompt content is sent to this provider and may incur charges.')));
  }
  return node;
}
export function createPermissionBundle(app,{current=()=>true}={}) {
  const node=make('section','permission-app-group');node.dataset.app=app;
  const header=make('header','permission-app-header'),title=make('h4','permission-app-title'),identity=make('div','permission-app-identity');
  header.append(title,identity);
  const requestTitle=make('h5','permission-section-title'),pending=make('div','permission-request-list');
  const scope=make('p','permission-batch-scope'),actions=make('div','permission-batch-actions');
  const allow=make('button','btn btn--sm btn--success permission-batch-allow'),deny=make('button','btn btn--sm btn--danger permission-batch-deny');
  allow.type=deny.type='button';actions.append(allow,deny);
  const error=make('p','permission-card-error');error.setAttribute('role','alert');
  const saved=make('div','permission-saved-list'),plans=make('div','permission-plan-list');
  node.append(header,requestTitle,pending,scope,actions,error,saved,plans);
  const view={app,current,title,identity,requestTitle,pending,scope,actions,allow,deny,error,saved,plans,content:null,bundle:null};
  const decide=allow=>{const live=views.get(node);if(!live?.bundle || !node.isConnected || !live.current())return;
    void decidePermissionBatch(live.bundle,allow,{current:()=>views.get(node)===live && node.isConnected && live.current()}).catch(()=>{});};
  view.onAllow=()=>decide(true);view.onDeny=()=>decide(false);
  allow.addEventListener('click',view.onAllow);deny.addEventListener('click',view.onDeny);views.set(node,view);
  return node;
}
export function updatePermissionBundle(node,bundle,snapshot,{pendingOnly=false}={}) {
  const view=views.get(node);if(!view)return;
  view.bundle=bundle;
  view.title.textContent=moduleDisplayName(view.app) || bundle?.title || view.app;
  view.identity.textContent=[view.app,bundle?.version].filter(Boolean).join(' · ');
  const state=permissionBatchState(bundle || {app:view.app,items:[]});
  // Keep the exact server bundle/revision for the decision. Host-policy
  // blocks are informational and cannot be answered in an automatic popup.
  const pending=bundle?.items || [],blocked=pendingOnly?[]:bundle?.blocked || [];
  view.requestTitle.textContent=`${t('permissions.requests_title','Pending requests')} · ${pending.length}`;
  view.requestTitle.hidden=!pending.length&&!blocked.length;
  const pendingDetails=pending.map(row=>({...snapshot?.grant_requests?.find(entry=>!!row.request_id&&entry.request_id===row.request_id),...row}));
  const content=JSON.stringify([pendingDetails,blocked,currentLang(),translationRevision()]);
  if(content!==view.content){
    view.content=content;
    view.pending.replaceChildren(...pendingDetails.map(row=>requestRow(row,false)),...blocked.map(row=>requestRow(row,true)));
  }
  view.scope.textContent=t('permissions.batch_scope','Only the listed permissions. New requests require a separate decision.');
  view.scope.hidden=!pending.length;
  view.actions.hidden=!pending.length;
  view.allow.textContent=t('permissions.batch_allow','Allow requested');view.deny.textContent=t('permissions.batch_deny','Deny requested');
  const unverified=state.unverified;
  view.allow.disabled=view.deny.disabled=state.busy || !!unverified || !bundle?.revision || !view.current();
  node.setAttribute('aria-busy',String(state.busy));
  view.error.textContent=state.error ? t(state.error,state.error) : '';view.error.hidden=!state.error;
  return {saved:view.saved,plans:view.plans};
}
export function destroyPermissionBundle(node) {
  const view=views.get(node);if(!view)return;
  view.allow.removeEventListener('click',view.onAllow);view.deny.removeEventListener('click',view.onDeny);views.delete(node);
}
