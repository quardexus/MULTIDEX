import { t, currentLang, translationRevision } from '../i18n.js';
import { permissionBlockedExplanation, permissionEffect } from './permission-bundle.js';
import { decidePermission, findPermissionEntry, getAppPermissionsSnapshot, permissionDecisionState, permissionEntryKey, permissionIsPending, permissionModule, permissionPolicyBlocked } from './permission-state.js';

const cards=new WeakMap();
let nextCardID=0;
function element(tag,className,text) {
  const node=document.createElement(tag);
  if(className)node.className=className;
  if(text !== undefined)node.textContent=text;
  return node;
}
export function createPermissionCard(kind,entry,{current=()=>true}={}) {
  const card=element('div','permission-card api-contract-row');
  const title=element('strong','permission-card-title');
  const status=element('span','api-consent-state');
  title.id=`permission-card-title-${++nextCardID}`;status.id=`permission-card-status-${nextCardID}`;
  status.setAttribute('role','status');status.setAttribute('aria-live','polite');status.setAttribute('aria-atomic','true');status.tabIndex=-1;
  const heading=element('div','permission-card-heading');heading.append(title);
  const scope=element('div','permission-card-scope');
  const description=element('div','permission-card-description');
  const details=element('div','permission-card-details');
  const error=element('div','permission-card-error');error.setAttribute('role','alert');
  const controls=element('div','permission-card-controls'),decision=element('div','permission-card-decision'),decisionLabel=element('span','permission-card-decision-label');
  decision.append(decisionLabel,status);
  const actions=element('div','api-consent-actions');
  actions.setAttribute('role','group');actions.setAttribute('aria-labelledby',title.id);
  const allow=element('button','btn btn--sm btn--success'),deny=element('button','btn btn--sm btn--danger');
  allow.type=deny.type='button';allow.setAttribute('aria-describedby',status.id);deny.setAttribute('aria-describedby',status.id);actions.append(allow,deny);
  controls.append(decision,actions);
  card.append(heading,scope,description,details,error,controls);
  const data={kind,entry,current,title,status,decisionLabel,scope,description,details,error,actions,allow,deny,content:null};
  const click=approved=>{
    const active=cards.get(card);
    if(!active || !card.isConnected || !active.current())return;
    void decidePermission(active.kind,active.entry,approved,{current:()=>cards.get(card)===active && card.isConnected && active.current()}).catch(()=>{});
  };
  data.onAllow=()=>click(true);data.onDeny=()=>click(false);
  allow.addEventListener('click',data.onAllow);deny.addEventListener('click',data.onDeny);
  cards.set(card,data);updatePermissionCard(card,kind,entry);
  return card;
}
export function updatePermissionCard(card,kind,entry) {
  const data=cards.get(card);if(!data)return;
  data.kind=kind;data.entry=entry;
  card.dataset.permissionKey=permissionEntryKey(kind,entry);
  const snapshot=getAppPermissionsSnapshot(), live=findPermissionEntry(kind,entry);
  const decision=permissionDecisionState(kind,entry), row=live || entry;
  data.entry=row;
  const expired=(kind==='plan'||kind==='grant_request') && !(Date.parse(row.expires_at)>Date.now());
  const selected=kind==='plan' ? ['approved','denied','consumed'].includes(row.state)
    : kind==='grant' || kind==='consent' && row.decided && !row.pending;
  const unavailable=kind==='grant'&&row.available===false;
  const blocked=permissionPolicyBlocked(kind,row,snapshot);
  const allowed=kind==='plan' ? row.state==='approved'||row.state==='consumed' : !!row.allowed;
  const available=data.current() && !!live && !expired && (kind==='consent' ? snapshot?.policy_mode==='declared'
    : kind==='plan'||kind==='grant_request' ? permissionIsPending(kind,row,snapshot) : true);
  const state=decision.busy?'saving':blocked?'policy_blocked':unavailable?'unavailable':selected?(allowed?'allowed':'denied'):expired?'expired':!live?'unavailable':'pending';
  const fallback={policy_blocked:'Blocked by host policy',saving:'Saving…',allowed:'Allowed',denied:'Denied',expired:'Expired',unavailable:'No longer available',pending:'Pending'};
  data.status.textContent=t(`permissions.${state}`,fallback[state]);data.status.dataset.state=state;
  data.decisionLabel.textContent=kind==='plan'?t('permissions.action_title','Action approval'):selected?t('permissions.saved_title','Saved permission'):t('permissions.request_title','Permission requested');
  card.setAttribute('aria-busy',String(decision.busy));
  const focusedAction=[data.allow,data.deny].find(button=>button===document.activeElement);
  data.allow.textContent=t('permissions.allow','Allow');data.deny.textContent=t('permissions.deny','Deny');
  data.allow.hidden=blocked||!available||unavailable||selected&&allowed;
  data.deny.hidden=!available||selected&&!allowed||blocked&&!(selected&&allowed&&kind!=='plan');
  data.actions.hidden=data.allow.hidden&&data.deny.hidden;
  data.allow.disabled=data.deny.disabled=decision.busy||!!decision.unverified;
  for(const button of [data.allow,data.deny]){
    const label=`${button.textContent} — ${row.app}.${row.tool}`;
    button.title=label;button.setAttribute('aria-label',label);
  }
  // An action that just became the saved state is no longer a button. Keep
  // keyboard focus on its confirmation, without targeting the opposite action.
  if(focusedAction&&(focusedAction.hidden||focusedAction.disabled))data.status.focus({preventScroll:true});
  data.error.textContent=decision.error ? (decision.error==='permissions.changed'?t('permissions.changed','Permission changed. Review the current request.'):t(decision.error,decision.error)) : '';
  data.error.hidden=!decision.error;
  const info=row.details || {};
  // Busy/event updates retain expanders and scroll positions. Only a changed
  // immutable request or translated dictionary replaces explanatory content.
  const blockedRow=blocked?(snapshot?.bundles || []).filter(bundle=>bundle.app===permissionModule(kind,row)).flatMap(bundle=>bundle.blocked || []).find(item=>item.app===row.app&&item.tool===row.tool):null;
  const blockedReason=blockedRow || row;
  const content=JSON.stringify([row.title,row.principal,row.caller,row.app,row.tool,row.why,row.consequence,row.args,info,blocked,blockedReason.reason,currentLang(),translationRevision()]);
  if(data.content===content)return;
  data.content=content;
  data.title.textContent=row.title || `${row.app}.${row.tool}`;
  data.scope.textContent=`${t('permissions.caller','Caller')}: ${row.caller || row.principal || '—'} → ${row.app}.${row.tool} · ${permissionEffect(row.side_effects)}`;
  data.description.textContent=row.why || info.description || '';
  const argsKey=JSON.stringify(row.args || {}),retainedArgs=argsKey===data.argsKey?data.details.querySelector('.permission-card-arguments'):null;
  const argsScroll=retainedArgs?.querySelector('pre')?.scrollTop || 0;data.argsKey=argsKey;
  data.details.replaceChildren();
  if(kind==='plan') {
    const effect=element('div','permission-card-consequence');
    effect.textContent=`${t('permissions.consequence','Expected effect')}: ${row.consequence || '—'}`;
    const expander=retainedArgs || element('details','permission-card-arguments');
    if(!retainedArgs)expander.append(element('summary'),element('pre','',JSON.stringify(row.args || {},null,2)));
    expander.querySelector('summary').textContent=t('permissions.arguments','Arguments');
    data.details.append(effect,expander);expander.querySelector('pre').scrollTop=argsScroll;
  }
  if(info.provider_id) {
    const provider=element('dl','permission-provider');
    for(const [key,label,value] of [
      ['provider','Provider',`${info.provider_name || info.provider_id} (${info.provider_id}) · ${info.provider_type || '—'}`],
      ['destination','Destination',info.destination || '—'],['model','Model',info.model || '—'],
      ['limits','Limits',JSON.stringify(info.limits || {})],['budget','Remaining budget',JSON.stringify(info.budget || {})],
    ])provider.append(element('dt','',t(`permissions.${key}`,label)),element('dd','',value));
    data.details.append(provider,element('p','permission-card-warning',t('permissions.paid_warning','Prompt content is sent to this provider and may incur charges.')));
  }
  data.details.append(blocked
    ? element('p','permission-card-note permission-card-policy-note',permissionBlockedExplanation(blockedReason))
    : element('p','permission-card-note',t('permissions.no_retry','A permission decision does not retry the original action.')));
}
export function destroyPermissionCard(card) {
  const data=cards.get(card);if(!data)return;
  data.allow.removeEventListener('click',data.onAllow);data.deny.removeEventListener('click',data.onDeny);
  cards.delete(card);
}
