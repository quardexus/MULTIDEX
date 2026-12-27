import { api, listen } from '../api.js';

const collections = {consent:'consents', grant:'grants', grant_request:'grant_requests', plan:'plans'};
const canonical = value => JSON.stringify(value, (_key, item) => item && typeof item === 'object' && !Array.isArray(item)
  ? Object.fromEntries(Object.keys(item).sort().map(key => [key, item[key]])) : item);
const sameGrant = (a,b) => a?.principal === b?.principal && a?.app === b?.app && a?.tool === b?.tool;
export function permissionEntryKey(kind, entry) {
  if (kind === 'plan') return `plan:${entry.plan_id}`;
  // Requests and saved grants share a write lock for the exact tuple.
  return JSON.stringify([kind === 'consent' ? 'consent' : 'grant', kind === 'consent' ? entry.caller : entry.principal, entry.app, entry.tool]);
}
export function permissionModule(kind, entry) {
  if (kind === 'consent') return entry.caller;
  const principal = entry.principal || '';
  return principal.startsWith('app:') ? principal.slice(4).split('@')[0] : entry.app;
}
export function permissionPolicyBlocked(kind, entry, snapshot) {
  const policyBlocked=typeof entry.policy_blocked==='boolean' ? entry.policy_blocked
    : entry.side_effects === 'destructive' && (kind === 'consent' || (entry.principal || '').startsWith('app:'));
  return !!entry.blocked || policyBlocked ||
    (snapshot?.bundles || []).some(bundle => bundle.app === permissionModule(kind,entry) &&
      (bundle.blocked || []).some(row => row.app === entry.app && row.tool === entry.tool));
}
export function permissionBelongsToModule(kind, entry, name) {
  if (!name) return true;
  if (kind === 'consent') return entry.caller === name;
  const principal = entry.principal || '';
  if (principal.startsWith('app:')) return principal === `app:${name}` || principal.startsWith(`app:${name}@`);
  return entry.app === name;
}
export function permissionIsPending(kind, entry, snapshot, now = Date.now()) {
  if (permissionPolicyBlocked(kind,entry,snapshot)) return false;
  if (kind === 'consent') return snapshot?.policy_mode === 'declared' && entry.pending;
  if (kind === 'grant') return false;
  return (kind !== 'plan' || entry.state === 'issued') && Date.parse(entry.expires_at) > now;
}
export function pendingPermissionCount(snapshot, name, now = Date.now()) {
  if (!snapshot) return 0;
  const pending=new Set();
  for (const [kind,key] of Object.entries(collections)) for (const entry of snapshot[key] || [])
    if (permissionBelongsToModule(kind,entry,name) && permissionIsPending(kind,entry,snapshot,now)) pending.add(permissionEntryKey(kind,entry));
  for (const bundle of snapshot.bundles || []) if (!name || bundle.app===name)
    for (const entry of bundle.items || []) pending.add(permissionEntryKey(entry.kind==='consent'?'consent':'grant',entry));
  return pending.size;
}

// One authoritative snapshot and one write lock per permission. Permission
// decisions never retry the original app call.
export function createPermissionStore({api, listen, now=Date.now, schedule=setTimeout, unschedule=clearTimeout}) {
  let snapshot = null, error = null, generation = 0, started = false, expiryTimer;
  const listeners = new Set(), decisions = new Map(), batches = new Map(), stops = [];
  const emit = () => { for (const fn of listeners) fn(snapshot); };
  const batchReceipt = (bundle,allow,source) => source?.bundle_decisions?.some(row=>row.app===bundle.app && row.revision===bundle.revision && row.allow===allow && row.count===bundle.items.length && Number.isFinite(Date.parse(row.decided_at)));
  // The host validates the exact revision atomically. Only a matching receipt
  // proves success. An unchanged pending request allows another explicit choice.
  const stillPending = (bundle, source) => source?.bundles?.some(row =>
    row.app === bundle.app && row.revision === bundle.revision && canonical(row) === canonical(bundle));
  function settleBatches() {
    for (const [app, state] of batches) {
      if (!state.busy && (batchReceipt(state.bundle, state.allow, snapshot) || (state.unverified && stillPending(state.bundle, snapshot)))) batches.delete(app);
    }
  }
  const unresolvedFor=(kind,entry)=>[...batches.values()].some(state=>state.unverified && state.bundle.items.some(row=>permissionEntryKey(row.kind==='consent'?'consent':'grant',row)===permissionEntryKey(kind,entry)));

  function armExpiry() {
    if (expiryTimer) unschedule(expiryTimer);
    const deadlines = [...(snapshot?.grant_requests || []), ...(snapshot?.plans || [])]
      .map(entry => Date.parse(entry.expires_at)).filter(value => value > now());
    if (deadlines.length) expiryTimer = schedule(() => { emit(); armExpiry(); }, Math.min(...deadlines)-now()+1);
  }
  function normalize(data) {
    if (!data || typeof data.policy_mode !== 'string' || Object.values(collections).some(key => !Array.isArray(data[key]))) {
      throw Error('Permission snapshot unavailable');
    }
    return data;
  }
  async function refresh() {
    const request = ++generation;
    try {
      const value = normalize(await api('GET','/api/v1/bus/permissions'));
      if (request === generation) { snapshot=value; error=null; settleBatches(); armExpiry(); emit(); }
      return value;
    } catch (failure) {
      if (request === generation) { error=failure; emit(); }
      throw failure;
    }
  }
  function find(kind, entry, source=snapshot) {
    return source?.[collections[kind]]?.find(row => kind === 'grant_request' ? row.request_id === entry.request_id
      : permissionEntryKey(kind,row) === permissionEntryKey(kind,entry));
  }
  function confirmed(kind, entry, allow, source) {
    if (kind === 'grant_request') return source.grants.some(row => sameGrant(row,entry) && row.allowed === allow &&
      Number.isFinite(Date.parse(entry.created_at)) && Date.parse(row.updated_at) >= Date.parse(entry.created_at)) && !find(kind,entry,source);
    const saved = find(kind,entry,source);
    return kind === 'plan' ? saved?.state === (allow ? 'approved' : 'denied')
      : !!saved && saved.allowed === allow && (kind !== 'consent' || saved.decided && !saved.pending);
  }
  async function decide(kind, entry, allow, {current=()=>true}={}) {
    const key=permissionEntryKey(kind,entry);
    if (!current() || decisions.get(key)?.busy || unresolvedFor(kind,entry)) return;
    decisions.set(key,{busy:true,error:null}); emit();
    try {
      const verification=refresh(), verificationGeneration=generation;
      const fresh=await verification;
      if (!current()) return;
      if (generation!==verificationGeneration || fresh!==snapshot) throw Error('permissions.changed');
      const row=find(kind,entry,fresh);
      if (!row || canonical(row) !== canonical(entry) || ((kind === 'plan' || kind === 'grant_request') &&
          !permissionIsPending(kind,row,fresh,now()))) throw Error('permissions.changed');
      if (kind === 'consent' && fresh.policy_mode !== 'declared') throw Error('permissions.changed');
      if (allow && permissionPolicyBlocked(kind,row,fresh)) throw Error('permissions.changed');
      if (kind === 'grant' && allow && row.available === false) throw Error('permissions.changed');
      if (confirmed(kind,entry,allow,fresh)) return;
      // No await between the final lifetime check and the exact permission write.
      if (!current()) return;
      const writeGeneration=++generation;
      try {
        if (kind === 'consent') await api('PUT','/api/v1/bus/consents',{caller:entry.caller,app:entry.app,tool:entry.tool,allow});
        else if (kind === 'plan') await api('POST',`/api/v1/bus/approvals/${encodeURIComponent(entry.plan_id)}`,{allow});
        else await api('PUT','/api/v1/bus/grants',{principal:entry.principal,app:entry.app,tool:entry.tool,allowed:allow,
          ...(kind === 'grant_request' ? {request_id:entry.request_id} : {})});
      } catch (failure) {
        // A lost response is reconciled by reading the exact saved decision;
        // neither permission writes nor the application operation are replayed.
        let recovered, recoveryGeneration;
        try { const recovery=refresh(); recoveryGeneration=generation; recovered=await recovery; } catch (_) {}
        if (!recovered || recoveryGeneration!==generation || recovered!==snapshot || !confirmed(kind,entry,allow,recovered)) throw failure;
        return;
      }
      // Keep a confirmed decision offline only while this is still the
      // dispatch snapshot. A newer read may already contain a later revocation.
      if (generation===writeGeneration) {
        const next={...snapshot};
        if (kind === 'grant_request') {
          next.grant_requests=(next.grant_requests || []).filter(value => value.request_id !== entry.request_id);
          next.grants=[...(next.grants || []).filter(value => !sameGrant(value,entry)),
            {principal:entry.principal,app:entry.app,tool:entry.tool,allowed:allow,updated_at:new Date(now()).toISOString()}];
        } else next[collections[kind]]=(next[collections[kind]] || []).map(value => permissionEntryKey(kind,value) !== key ? value
          : kind === 'plan' ? {...value,state:allow?'approved':'denied'} : {...value,allowed:allow,...(kind==='consent'?{pending:false,decided:true}:{})});
        snapshot=next; error=null; ++generation; emit();
      }
      try { await refresh(); } catch (_) {}
    } catch (failure) {
      decisions.set(key,{busy:false,error:failure.message || String(failure)});
      throw failure;
    } finally {
      const state=decisions.get(key);
      if (state?.busy) decisions.delete(key);
      if (decisions.size > 256) for (const [id,value] of decisions) { if (!value.busy) decisions.delete(id); if (decisions.size <= 256) break; }
      emit();
    }
  }
  const batchRows = bundle => (bundle.items || []).map(entry => [entry.kind === 'consent' ? 'consent' : entry.request_id ? 'grant_request' : 'grant',entry]);
  const batchBusy = bundle => batches.get(bundle.app)?.busy || batchRows(bundle).some(([kind,entry]) => decisions.get(permissionEntryKey(kind,entry))?.busy);
  async function decideBatch(bundle, allow, {current=()=>true}={}) {
    if (!current() || !bundle?.revision || !bundle.items?.length || batchBusy(bundle) ||
        batches.get(bundle.app)?.unverified) return;
    const rows=batchRows(bundle), keys=[...new Set(rows.map(([kind,entry])=>permissionEntryKey(kind,entry)))];
    batches.set(bundle.app,{busy:true,error:null,revision:bundle.revision,allow,bundle});
    for (const key of keys) decisions.set(key,{busy:true,error:null});
    emit();
    try {
      const verification=refresh(), verificationGeneration=generation;
      const fresh=await verification;
      if (!current()) return;
      const live=fresh.bundles?.find(row=>row.app===bundle.app);
      if (generation!==verificationGeneration || fresh!==snapshot || !live || canonical(live)!==canonical(bundle)) throw Error('permissions.changed');
      if (!current()) return;
      const writeGeneration=++generation;
      try {
        // The server validates the entire exact revision before applying any
        // decision. This endpoint never retries the application operation.
        const result=await api('POST','/api/v1/bus/permissions/batch',{app:bundle.app,revision:bundle.revision,allow});
        const receipt=result?.decision;
        if (result?.ok!==true || receipt?.app!==bundle.app || receipt?.revision!==bundle.revision || receipt?.allow!==allow || receipt?.count!==bundle.items.length || !Number.isFinite(Date.parse(receipt?.decided_at))) throw Error('permissions.batch_unverified');
        if (generation===writeGeneration) {
        const next={...snapshot,bundle_decisions:[...(snapshot.bundle_decisions || []),receipt],
          bundles:(snapshot.bundles || []).filter(row=>row.app!==bundle.app || row.revision!==bundle.revision)};
        next.consents=[...snapshot.consents];next.grants=[...snapshot.grants];next.grant_requests=[...snapshot.grant_requests];
        for (const [kind,entry] of rows) {
          if (kind==='consent') {
            next.consents=next.consents.filter(row=>permissionEntryKey('consent',row)!==permissionEntryKey('consent',entry));
            next.consents.push({...entry,allowed:allow,decided:true,pending:false});
          } else {
            next.grants=next.grants.filter(row=>!sameGrant(row,entry));
            next.grants.push({...entry,allowed:allow,updated_at:receipt.decided_at});
            if(entry.request_id)next.grant_requests=next.grant_requests.filter(row=>row.request_id!==entry.request_id);
          }
        }
        snapshot=next;error=null;++generation;armExpiry();emit();
        }
      } catch (failure) {
        // A missing response is not evidence that the write failed. Refresh
        // once, but never replay a batch or infer success from its absence.
        let recovered;
        try { recovered=await refresh(); } catch (_) {}
        if (recovered===snapshot && batchReceipt(bundle,allow,recovered)) return;
        if (failure.status===409) throw Error('permissions.changed');
        if (recovered && recovered===snapshot && stillPending(bundle,recovered)) {
          throw Object.assign(Error('permissions.batch_unverified'), {pendingConfirmed:true});
        }
        throw Error('permissions.batch_unverified');
      }
      try { await refresh(); } catch (_) {}
    } catch (failure) {
      batches.set(bundle.app,{busy:false,error:failure.message || String(failure),revision:bundle.revision,allow,bundle,unverified:failure.message==='permissions.batch_unverified' && !failure.pendingConfirmed});
      throw failure;
    } finally {
      for (const key of keys) if (decisions.get(key)?.busy) decisions.delete(key);
      if (batches.get(bundle.app)?.busy) batches.delete(bundle.app);
      emit();
    }
  }
  return {
    refresh, decide, decideBatch, find, getSnapshot:()=>snapshot, getError:()=>error,
    batchState:bundle=>({...batches.get(bundle.app),busy:!!batchBusy(bundle)}),
    pendingChecks:()=>[...batches.values()].filter(state=>state.unverified).map(state=>state.bundle),
    state:(kind,entry)=>decisions.get(permissionEntryKey(kind,entry)) || (unresolvedFor(kind,entry)?{busy:false,unverified:true,error:'permissions.batch_unverified'}:{busy:false,error:null}),
    subscribe(fn) { listeners.add(fn); fn(snapshot); return ()=>listeners.delete(fn); },
    start() {
      if (started) return; started=true;
      for (const event of ['connected','bus_permissions_changed','bus_grant_required','bus_approval_required','bus_consent_required','bus_grant_changed','bus_registry_changed','module_installed','module_uninstalled'])
        stops.push(listen(event,()=>{ void refresh().catch(()=>{}); }));
      void refresh().catch(()=>{});
    },
    stop() { stops.splice(0).forEach(stop=>stop?.()); if(expiryTimer)unschedule(expiryTimer); started=false; ++generation; },
  };
}
const store=createPermissionStore({api,listen});
export const initPermissionState=()=>store.start();
export const subscribeAppPermissions=listener=>store.subscribe(listener);
export const getAppPermissionsSnapshot=()=>store.getSnapshot();
export const getAppPermissionsError=()=>store.getError();
export const refreshAppPermissions=()=>store.refresh();
export const findPermissionEntry=(kind,entry)=>store.find(kind,entry);
export const permissionDecisionState=(kind,entry)=>store.state(kind,entry);
export const decidePermission=(kind,entry,allow,options)=>store.decide(kind,entry,allow,options);

export const decidePermissionBatch=(bundle,allow,options)=>store.decideBatch(bundle,allow,options);
export const permissionBatchState=bundle=>store.batchState(bundle);

export const permissionPendingChecks=()=>store.pendingChecks();
