import { initAppPermissions, openRequestedPermission } from './app-permissions.js';

// Every blocked attempt opens the shared permission center. A notice identity
// suppresses duplicate delivery, while a later attempt can ask again after close.
// Showing a request never decides or retries the original application action.
export function initBusApprovals({listen}) {
  initAppPermissions();
  const seen=new Set();
  for(const [event,kind] of [['bus_grant_required','grant_request'],['bus_approval_required','plan'],['bus_consent_required','consent']])listen(event,({payload})=>{
    const id=payload?.notice_id || payload?.request_id || payload?.plan_id;
    if(typeof id!=='string' || !id)return;
    const key=`${event}:${id}`;
    if(seen.has(key))return;
    seen.add(key);
    if(seen.size>256)seen.delete(seen.values().next().value);
    return openRequestedPermission(kind,payload);
  });
}
