// Permission writes are durable independently of refreshing the app list.
// Reconcile a lost acknowledgement without replaying an application's action.
export function createAppConsentDecision({entry,api,onChange,onSaved,onError,current=()=>true}) {
  let state={...entry},busy=false;
  const emit=()=>{if(current())onChange(state,busy);};
  const matches=value=>value.caller===entry.caller&&value.app===entry.app&&value.tool===entry.tool;
  async function decide(allow) {
    if(busy||!current()||state.decided&&!state.pending&&state.allowed===allow)return;
    busy=true;emit();
    let confirmed=false;
    try {
      try {
        await api('PUT','/api/v1/bus/consents',{caller:entry.caller,app:entry.app,tool:entry.tool,allow});
        state={...state,allowed:allow,pending:false,decided:true};confirmed=true;
      } catch(error) {
        // A committed decision can outlive its HTTP response. Reading the
        // exact tuple establishes the current value without another mutation.
        try {
          const data=await api('GET',`/api/v1/bus/consents?app=${encodeURIComponent(entry.caller)}`);
          const saved=(data.consents||[]).find(matches);
          if(saved){state={...saved};confirmed=saved.decided&&!saved.pending&&saved.allowed===allow;}
        } catch(_) {}
        if(!confirmed)throw error;
      }
      emit();
      if(current())onSaved(state);
    } catch(error){if(current())onError(error.message||String(error));}
    finally{busy=false;emit();}
  }
  emit();
  return {decide};
}
