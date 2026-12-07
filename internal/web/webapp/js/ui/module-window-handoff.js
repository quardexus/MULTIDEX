// One transaction per module. Removal is synchronous; native acknowledgement
// owns the outcome. Never restore on an unknown timeout until native cancellation
// has acknowledged destroying the candidate window.
export function createModuleWindowHandoff({host = window, remove, restore, onError = () => {}, timeout = 75000}) {
  const entries = new Map(), pendingEvents = new Map();
  let reconciled = typeof host.nativeModuleWindowList !== 'function';
  const nonce = () => [...crypto.getRandomValues(new Uint8Array(16))].map(n => n.toString(16).padStart(2, '0')).join('');
  const clear = entry => { host.clearTimeout(entry.timer); entry.timer = 0; };
  function finish(entry, ready) {
    if (entry.finishing) return;
    clear(entry);
    if (ready) { entry.ready = true; entry.resolve(true); return; }
    entry.finishing = true;
    const complete = () => {
      if (entries.get(entry.name) === entry) entries.delete(entry.name);
      if (!entry.ready) entry.resolve(false);
      entry.closed?.();
    };
    // Keep the reservation while restoring: status refreshes must not create
    // a competing hidden frame in the gap before the restored tab is inserted.
    if (!entry.ready && entry.snapshot) Promise.resolve().then(() => restore(entry.snapshot)).catch(onError).finally(complete);
    else complete();
  }
  function receive(event) {
    const value = event.detail;
    const entry = [...entries.values()].find(item => item.id === value?.id);
    if (!entry) {
      if (!reconciled && /^[a-f0-9]{32}$/.test(value?.id || '') && pendingEvents.size < 32) pendingEvents.set(value.id, value);
      return;
    }
    if (value.state === 'ready' && !entry.cancelled) finish(entry, true);
    else if (value.state === 'failed' || value.state === 'closed') finish(entry, false);
  }
  host.addEventListener('mdx:module-window', receive);
  async function cancel(name) {
    const entry = entries.get(name); if (!entry) return;
    if (!entry.closing) entry.closing = new Promise(resolve => { entry.closed = resolve; });
    if (!entry.cancelled) {
      entry.cancelled = true; clear(entry);
      try { await host.nativeModuleWindowCancel(entry.id); }
      catch (error) { onError(error); } // Unknown native state stays reserved, never duplicate it.
    }
    return entry.closing;
  }
  function detach(name) {
    if (!reconciled) return ready.then(() => detach(name));
    if (entries.has(name)) return entries.get(name).outcome;
    if (typeof host.nativeModuleWindowOpen !== 'function') return Promise.resolve(false);
    const entry = {name, id: nonce(), ready: false};
    entry.outcome = new Promise(resolve => { entry.resolve = resolve; });
    entries.set(name, entry);
    const releaseReservation = () => {
      try {void Promise.resolve(host.nativeModuleWindowCancel?.(entry.id)).catch(onError);} catch (error) {onError(error);}
    };
    const launch = async () => {
      if (typeof host.nativeModuleWindowReserve === 'function') {
        try {
          if (!await host.nativeModuleWindowReserve(name,entry.id)) {entries.delete(name);entry.resolve(false);return;}
        } catch (error) {entries.delete(name);entry.resolve(false);onError(error);return;}
      }
      if (entries.get(name)!==entry || entry.cancelled) {releaseReservation();return;}
      try { entry.snapshot = remove(name); }
      catch (error) { entries.delete(name); entry.resolve(false); releaseReservation(); onError(error); return; }
      if (!entry.snapshot) { entries.delete(name); entry.resolve(false); releaseReservation(); return; }
      entry.timer = host.setTimeout(() => void cancel(name), timeout);
      try {
        await entry.snapshot.removed;
        if (entries.get(name) !== entry || entry.cancelled) return;
        const accepted = await host.nativeModuleWindowOpen(name, entry.id);
        if (!accepted && entries.get(name) === entry && !entry.ready) finish(entry, false);
      } catch (error) { if (!entry.ready) {onError(error); await cancel(name);} }
    };
    void launch();
    return entry.outcome;
  }

  const ready = reconciled ? Promise.resolve() : Promise.resolve().then(() => host.nativeModuleWindowList()).then(async windows => {
    if (!Array.isArray(windows) || windows.length > 16) throw new Error('Native window inventory unavailable');
    const closing = [];
    for (const value of windows) {
      if (!/^[a-f0-9]{32}$/.test(value?.id || '') || !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(value.name || '') || !['ready','pending'].includes(value.state)) continue;
      const entry = {id:value.id, name:value.name, ready:value.state === 'ready', snapshot:{name:value.name,recovered:true}};
      entry.outcome = new Promise(resolve => {entry.resolve = resolve;});
      if (entry.ready) entry.resolve(true);
      entries.set(entry.name,entry);
      const buffered=pendingEvents.get(entry.id);
      if (buffered) {pendingEvents.delete(entry.id); receive({detail:buffered});}
      if (entries.get(entry.name)!==entry) closing.push(entry.outcome);
      else if (!entry.ready) closing.push(cancel(entry.name));
    }
    await Promise.all(closing); pendingEvents.clear(); reconciled = true;
  });
  return {ready, detach, cancel, has: name => entries.has(name),
    dispose() { for (const entry of entries.values()) { clear(entry); void host.nativeModuleWindowCancel?.(entry.id); } entries.clear(); host.removeEventListener('mdx:module-window', receive); },
  };
}
