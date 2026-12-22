import { api, listen } from '../api.js';
import { t } from '../i18n.js';
import { currentAppContract } from '../app-contract.js';
import { getModuleMetadata, moduleDisplayName } from './module-metadata.js';
import { createPermissionCard, updatePermissionCard, destroyPermissionCard } from './permission-card.js';
import { createPermissionBundle, updatePermissionBundle, destroyPermissionBundle } from './permission-bundle.js';
import { initPermissionState, subscribeAppPermissions, getAppPermissionsSnapshot, getAppPermissionsError, refreshAppPermissions,
  permissionBelongsToModule, permissionModule, permissionEntryKey, permissionIsPending, pendingPermissionCount, permissionPendingChecks } from './permission-state.js';

let initialized=false, loadGeneration=0, registryGeneration=0, previousFocus=null, uses=[], registryError=null;
const rendered=new Map(), labels=new Map(), appGroups=new Map();
const requested=[];
let checkingRequests=false, requestVerificationError=false, pendingOnly=false, hadPermissions=false;
const groups=[['consent','consents','decisions_title','App permission decisions'],['grant_request','grant_requests','requests_title','Pending requests'],
  ['plan','plans','plans_title','Action approvals'],['grant','grants','grants_title','Saved access']];
function el(tag,className,text) {
  const node=document.createElement(tag);if(className)node.className=className;if(text!==undefined)node.textContent=text;return node;
}
function releaseCards() { for(const card of rendered.values())destroyPermissionCard(card); rendered.clear(); labels.clear();for(const group of appGroups.values())destroyPermissionBundle(group);appGroups.clear(); }
function label(key,tag,className,text) {
  let node=labels.get(key);if(!node){node=el(tag,className);labels.set(key,node);}
  if(node.textContent!==text)node.textContent=text;
  return node;
}
function updateCounts(snapshot=getAppPermissionsSnapshot()) {
  if(!snapshot)return;
  document.querySelectorAll('.btn-permissions[data-module]').forEach(button=>{
    const count=pendingPermissionCount(snapshot,button.dataset.module);
    const badge=button.querySelector('.permission-count');
    if(badge){badge.textContent=String(count);badge.hidden=count===0;}
    button.classList.toggle('has-pending',count>0);
  });
}
export function refreshPermissionButtons() {updateCounts();}
function renderPopup() {
  const modal=document.getElementById('appPermissionsModal'), body=document.getElementById('appPermissionsModalBody');
  if(!modal||!body||modal.classList.contains('hidden'))return;
  const focus=document.activeElement, scrollTop=body.scrollTop;
  const name=modal.dataset.name || '', snapshot=requestVerificationError?null:getAppPermissionsSnapshot(), error=requestVerificationError || getAppPermissionsError() || registryError;
  document.getElementById('appPermissionsModalTitle').textContent=`${name?moduleDisplayName(name)+' — ':''}${t('permissions.title','Permissions')}`;
  const desired=[], active=new Set(), activeApps=new Set();
  if(error){
    const notice=el('div','api-contract-error',t('permissions.load_error','Could not load permissions.'));
    const retry=el('button','btn btn--sm',t('permissions.retry','Retry'));retry.type='button';retry.addEventListener('click',()=>{
      void refreshPermissionsPopup();
    });
    notice.append(' ',retry);desired.push(notice);
  }
  if(!snapshot){
    if(!error)desired.push(el('div','versions-loading',t('permissions.loading','Loading permissions…')));
  }else{
    const applications=new Map();
    const forApp=app=>{if(!applications.has(app))applications.set(app,{bundle:null,rows:[]});return applications.get(app);};
    for(const bundle of permissionPendingChecks()) if(!name || bundle.app===name) forApp(bundle.app).bundle=bundle;
    for(const bundle of snapshot.bundles || []) if((!name || bundle.app===name) && (!pendingOnly || bundle.items?.length)) forApp(bundle.app).bundle=bundle;
    for(const [kind,key] of groups){
      if(kind==='consent'&&snapshot.policy_mode!=='declared')continue;
      for(const entry of snapshot[key].filter(entry=>permissionBelongsToModule(kind,entry,name) && (!pendingOnly || permissionIsPending(kind,entry,snapshot))))
        forApp(permissionModule(kind,entry)).rows.push({kind,entry});
    }
    for(const [app,group] of [...applications].sort(([a],[b])=>a.localeCompare(b))){
      activeApps.add(app);
      let container=appGroups.get(app);
      if(!container){const generation=loadGeneration;container=createPermissionBundle(app,{current:()=>generation===loadGeneration&&!modal.classList.contains('hidden')});appGroups.set(app,container);}
      const slots=updatePermissionBundle(container,group.bundle,snapshot,{pendingOnly}),saved=[],plans=[];
      for(const {kind,entry} of group.rows.sort((a,b)=>permissionEntryKey(a.kind,a.entry).localeCompare(permissionEntryKey(b.kind,b.entry)))){
        // Pending entries are shown once in the exact server bundle. Saved
        // decisions and one-time action approvals retain their own controls.
        if(kind!=='plan' && group.bundle?.items?.some(row=>permissionEntryKey(row.kind==='consent'?'consent':'grant',row)===permissionEntryKey(kind,entry)))continue;
        const id=`${kind}:${kind==='grant_request'?entry.request_id:permissionEntryKey(kind,entry)}`;active.add(id);
        let card=rendered.get(id);
        if(!card){const generation=loadGeneration;card=createPermissionCard(kind,entry,{current:()=>generation===loadGeneration&&!modal.classList.contains('hidden')});rendered.set(id,card);}
        else updatePermissionCard(card,kind,entry);
        (kind==='plan'?plans:saved).push(card);
      }
      if(saved.length)saved.unshift(labelNode(`saved:${app}`,pendingOnly?t('permissions.requests_title','Pending requests'):t('permissions.grants_title','Saved access')));
      if(plans.length)plans.unshift(labelNode(`plans:${app}`,t('permissions.plans_title','Action approvals')));
      syncChildren(slots.saved,saved);syncChildren(slots.plans,plans);
      desired.push(container);
    }
    if(!pendingOnly && uses.length){
      desired.push(labelNode('uses',t('permissions.declared_title','Declared app permissions')));
      for(const [index,use] of uses.entries()){
        const key=`use:${index}`;let row=labels.get(key);
        if(!row){row=el('div','api-contract-row');labels.set(key,row);}
        const value=JSON.stringify(use);
        if(row._permissionUse!==value){row._permissionUse=value;row.replaceChildren(el('strong','',`${use.app}.${(use.tools || []).join(', ')}`),el('div','',use.why || ''));}
        desired.push(row);
      }
    }
    if(activeApps.size)hadPermissions=true;
    if(!activeApps.size && !error && !requestVerificationError && !checkingRequests && (pendingOnly || (hadPermissions && !uses.length))){
      closeAppPermissionsModal();
      return;
    }
    if(!activeApps.size&&(pendingOnly || !uses.length)&&!error)desired.push(el('div','api-empty',t('permissions.empty','No permissions requested.')));
  }
  for(const [id,card] of rendered)if(!active.has(id)){destroyPermissionCard(card);rendered.delete(id);}
  for(const [app,group] of appGroups)if(!activeApps.has(app)){destroyPermissionBundle(group);appGroups.delete(app);}
  // Move retained cards only when ordering changes; do not detach an open
  // argument expander on every busy/stream notification.
  syncChildren(body,desired);
  if(focus?.isConnected&&modal.contains(focus)&&document.activeElement!==focus)focus.focus({preventScroll:true});
  else if(!modal.contains(document.activeElement))document.getElementById('appPermissionsModalClose')?.focus({preventScroll:true});
  body.scrollTop=scrollTop;
}
function syncChildren(parent,desired) {
  const retained=new Set(desired);
  for(const node of [...parent.children])if(!retained.has(node))node.remove();
  desired.forEach((node,index)=>{if(parent.children[index]!==node)parent.insertBefore(node,parent.children[index] || null);});
}
function labelNode(key,text) {return label(`heading:${key}`,'h4','api-contract-heading',text);}
async function refreshOpenUses() {
  const modal=document.getElementById('appPermissionsModal');
  if(!modal||modal.classList.contains('hidden'))return;
  const name=modal.dataset.name || '', generation=loadGeneration, request=++registryGeneration;
  const current=()=>request===registryGeneration&&generation===loadGeneration&&modal.dataset.name===name&&!modal.classList.contains('hidden');
  if(pendingOnly || !name){uses=[];registryError=null;renderPopup();return;}
  try{
    const registry=await api('GET','/api/v1/bus/registry');
    if(!current())return;
    uses=currentAppContract((registry.apps || []).find(app=>app.app===name)?.api)?.uses || [];
    registryError=null;
  }catch(error){if(!current())return;uses=[];registryError=error;}
  renderPopup();
}
export function closeAppPermissionsModal() {
  ++loadGeneration;++registryGeneration;
  requestVerificationError=false;pendingOnly=false;hadPermissions=false;for(const item of requested.splice(0))item.resolve(false);
  const modal=document.getElementById('appPermissionsModal');modal?.classList.add('hidden');
  if(modal)delete modal.dataset.name;
  releaseCards();
  if(previousFocus?.isConnected)previousFocus.focus();previousFocus=null;
}
export async function openAppPermissionsModal(name='',returnFocus=document.activeElement) {
  initAppPermissions();
  const modal=document.getElementById('appPermissionsModal');if(!modal)return;
  const wasHidden=modal.classList.contains('hidden');
  if(wasHidden)previousFocus=returnFocus;
  const generation=++loadGeneration;++registryGeneration;releaseCards();uses=[];registryError=null;requestVerificationError=false;pendingOnly=false;hadPermissions=false;
  for(const item of requested.splice(0))item.resolve(false);
  modal.dataset.name=name;modal.classList.remove('hidden');renderPopup();
  if(wasHidden)document.getElementById('appPermissionsModalClose')?.focus();
  await Promise.allSettled([refreshAppPermissions(),refreshOpenUses()]);
  if(generation===loadGeneration)renderPopup();
}

function requestedEntry(kind,payload,snapshot) {
  const collection=kind==='plan'?'plans':kind==='grant_request'?'grant_requests':'consents';
  const entry=snapshot?.[collection]?.find(row=>kind==='plan'?row.plan_id===payload.plan_id
    : kind==='grant_request'?row.request_id===payload.request_id
      : row.caller===payload.caller&&row.app===payload.app&&row.tool===payload.tool);
  if(!entry || entry.app!==payload.app || entry.tool!==payload.tool ||
    (kind!=='consent' && entry.principal!==payload.principal))return null;
  return permissionIsPending(kind,entry,snapshot)?entry:null;
}
function showGlobalPermissions() {
  const modal=document.getElementById('appPermissionsModal');if(!modal)return;
  const wasHidden=modal.classList.contains('hidden');
  if(wasHidden)previousFocus=document.activeElement;
  // Widen an existing app-specific popup without recreating cards, resetting
  // open arguments or replacing its original focus-return target.
  ++registryGeneration;uses=[];registryError=null;pendingOnly=true;
  modal.dataset.name='';modal.classList.remove('hidden');renderPopup();
  return {modal,wasHidden};
}
function revealRequestedPermission(kind,entry) {
  const shown=showGlobalPermissions();if(!shown)return;
  const {wasHidden}=shown;
  const id=`${kind}:${kind==='grant_request'?entry.request_id:permissionEntryKey(kind,entry)}`;
  const card=rendered.get(id) || appGroups.get(permissionModule(kind,entry)),heading=card?.querySelector('.permission-card-title,.permission-app-title');
  if(wasHidden){
    if(heading){heading.tabIndex=-1;heading.focus({preventScroll:true});}
    else document.getElementById('appPermissionsModalClose')?.focus();
  }
  if(wasHidden || !document.activeElement?.closest('.permission-card'))card?.scrollIntoView({block:'nearest'});
}
export function openRequestedPermission(kind,payload) {
  initAppPermissions();
  // Capture the user's popup lifetime before any read. Closing or manually
  // switching the popup during verification cancels every queued old notice.
  return new Promise(resolve=>{
    requested.push({kind,payload,generation:loadGeneration,resolve});
    void checkRequestedPermissions();
  });
}
async function checkRequestedPermissions() {
  if(checkingRequests)return;checkingRequests=true;
  try {
    while(requested.length){
      const batch=requested.splice(0);
      let fresh;
      try {
        for(let attempt=0;attempt<2;attempt++){
          if(batch.every(item=>item.generation!==loadGeneration))break;
          fresh=await refreshAppPermissions();
          // A later SSE refresh may supersede this read. Only show requests
          // verified against the authoritative snapshot, never a late result.
          if(fresh===getAppPermissionsSnapshot())break;
          fresh=null;
        }
      }catch(_){fresh=null;}
      if(batch.every(item=>item.generation!==loadGeneration)){
        for(const item of batch)item.resolve(false);
        continue;
      }
      if(!fresh){
        const failed=[...batch,...requested.splice(0)],pending=failed.filter(item=>item.generation===loadGeneration);
        for(const item of failed){item.resolve(false);item.resolve=()=>{};}
        if(pending.length){
          requested.push(...pending.slice(-256));requestVerificationError=true;
          const shown=showGlobalPermissions();if(shown?.wasHidden)document.getElementById('appPermissionsModalClose')?.focus();
          break;
        }
        continue;
      }
      if(requestVerificationError){requestVerificationError=false;renderPopup();}
      for(const item of batch){
        const entry=item.generation===loadGeneration&&fresh&&fresh===getAppPermissionsSnapshot()
          ? requestedEntry(item.kind,item.payload,fresh):null;
        if(entry)revealRequestedPermission(item.kind,entry);
        item.resolve(!!entry);
      }
    }
  }finally{checkingRequests=false;}
}
async function refreshPermissionsPopup() {
  if(requestVerificationError)return checkRequestedPermissions();
  // An automatic request shows only unanswered decisions. Refresh must not
  // turn it into the manual access-management view or replay a request.
  if(pendingOnly){try{await refreshAppPermissions();}catch(_){}return;}
  return openAppPermissionsModal(document.getElementById('appPermissionsModal')?.dataset.name || '');
}
export function initAppPermissions() {
  if(initialized)return;initialized=true;
  initPermissionState();
  subscribeAppPermissions(snapshot=>{updateCounts(snapshot);renderPopup();});
  document.getElementById('appPermissionsModalClose')?.addEventListener('click',closeAppPermissionsModal);
  document.getElementById('appPermissionsModalRefresh')?.addEventListener('click',()=>{void refreshPermissionsPopup();});
  document.getElementById('appPermissionsModal')?.addEventListener('click',event=>{if(event.target.id==='appPermissionsModal')closeAppPermissionsModal();});
  document.addEventListener('mdx:lang-changed',()=>{updateCounts();renderPopup();});
  document.addEventListener('mdx:module-metadata-changed',event=>{
    const modal=document.getElementById('appPermissionsModal'), name=modal?.dataset.name;
    if(!name||modal.classList.contains('hidden')||!event.detail?.names?.includes(name))return;
    if(!getModuleMetadata(name)){closeAppPermissionsModal();return;}
    void refreshOpenUses();
  });
  listen('bus_registry_changed',({payload})=>{
    const modal=document.getElementById('appPermissionsModal'), name=modal?.dataset.name;
    if(!modal||modal.classList.contains('hidden')||payload?.name&&name&&payload.name!==name)return;
    if(payload?.removed&&payload.name===name){closeAppPermissionsModal();return;}
    void refreshOpenUses();
  });
  document.addEventListener('keydown',event=>{
    const modal=document.getElementById('appPermissionsModal');if(!modal||modal.classList.contains('hidden'))return;
    if(event.key==='Escape'){event.preventDefault();closeAppPermissionsModal();return;}
    if(event.key!=='Tab')return;
    const controls=[...modal.querySelectorAll('button:not(:disabled), summary, [tabindex="0"]')].filter(node=>!node.hidden);
    if(!controls.length)return;
    const first=controls[0],last=controls.at(-1);
    if(event.shiftKey&&(document.activeElement===first||!modal.contains(document.activeElement))){event.preventDefault();last.focus();}
    else if(!event.shiftKey&&(document.activeElement===last||!modal.contains(document.activeElement))){event.preventDefault();first.focus();}
  });
}
