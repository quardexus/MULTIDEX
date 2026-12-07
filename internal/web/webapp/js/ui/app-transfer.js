// UI-only, user-directed transfers. Host-owned grips keep real pointer events
// in the shell without weakening the module iframe sandbox.
export const TRANSFER_LIMIT = 65536;
const TTL = 60000;
const TYPE = /^[a-z0-9][a-z0-9!#$&^_.+-]{0,63}\/[a-z0-9][a-z0-9!#$&^_.+-]{0,95}$/;
const ID = /^[a-f0-9]{32}$/;
const nonce = () => [...crypto.getRandomValues(new Uint8Array(16))].map(value => value.toString(16).padStart(2, '0')).join('');
export function transferPayload(type, value) {
  if (typeof type !== 'string' || !TYPE.test(type)) throw new TypeError('Invalid transfer type');
  const text = JSON.stringify(value);
  if (typeof text !== 'string' || new TextEncoder().encode(text).length > TRANSFER_LIMIT) throw new TypeError('Transfer exceeds 64 KiB');
  return {type, data: JSON.parse(text)};
}
export function initAppTransfer({getFrames, host = window, doc = document, overlayRoot = doc.getElementById?.('app-frames') || doc.body, label = () => 'Drag data', onDocumentReady}) {
  const registrations = new Map(), documents = new Map(), loads = new Map(), grips = new Map(), overlays = new Map();
  const layer = doc.createElement('div'); layer.className = 'app-transfer-layer';
  Object.assign(layer.style, {position: 'absolute', inset: '0', zIndex: '3', pointerEvents: 'none'});
  overlayRoot.appendChild(layer);
  let offer = null, timer = 0, disposed = false;
  let nativeSupported = false, nativeOffer = null, nativeHover = null, nativeSnapshot = '', nativeRevision = 0;
  const readyDocuments = new Map();
  const frames = () => [...getFrames()].filter(frame => frame.iframe?.isConnected && frame.session);
  const visible = frame => frame.visible !== false && frame.iframe.getBoundingClientRect().width > 0 && frame.iframe.getBoundingClientRect().height > 0;
  const current = frame => frames().some(item => item.iframe === frame.iframe && item.session === frame.session && visible(item));
  const send = (frame, value) => frame.iframe.contentWindow.postMessage({type: 'multidex:drag:host', session: frame.session, ...value}, '*');
  const identity = frame => documents.get(frame.iframe);
  function challenge(frame) {
    const generation = nonce(); documents.set(frame.iframe, {session: frame.session, generation});
    send(frame, {action: 'refresh', generation});
  }
  function clear(notifyNative = true) {
    const previous = offer; offer = null; clearTimeout(timer); timer = 0;
    nativeOffer = null; nativeHover = null;
    if (notifyNative && previous?.native) void host.nativeTransferCancel(previous.id).catch(() => {});
    if (previous) previous.grip.style.cursor = 'grab';
    try { if (previous?.grip.hasPointerCapture?.(previous.pointerId)) previous.grip.releasePointerCapture(previous.pointerId); }
    catch (_) { /* a closed document may already have retired native capture */ }
    for (const overlay of overlays.values()) overlay.remove(); overlays.clear();
    // Restore a prior host control only while this gesture still owns focus.
    // A frame's inner caret cannot be restored reliably across opaque browser
    // boundaries; leave focus on the handle instead of guessing or reloading.
    if (previous?.focus?.isConnected && doc.activeElement === previous.grip && doc.hasFocus?.() !== false) {
      try { previous.focus.focus?.({preventScroll: true}); } catch (_) { /* retired host control */ }
    }
  }
  function valid() {
    if (!offer || Date.now() - offer.at > TTL || !current(offer.source) || identity(offer.source)?.generation !== offer.generation ||
        !registrations.get(offer.source.iframe)?.sources.some(item => item.id === offer.sourceID && item.type === offer.type)) { clear(); return false; }
    return true;
  }
  function targetAt(event) {
    const hit = doc.elementFromPoint(event.clientX, event.clientY);
    const frame = frames().find(frame => frame.iframe !== offer.source.iframe && hit === overlays.get(frame.iframe) && current(frame));
    if (!frame) return null;
    const registration = registrations.get(frame.iframe);
    if (registration?.session !== frame.session || registration.generation !== identity(frame)?.generation) return null;
    const box = frame.iframe.getBoundingClientRect();
    const x = event.clientX - box.left - frame.iframe.clientLeft, y = event.clientY - box.top - frame.iframe.clientTop;
    const target = registration.targets.find(item => item.types.includes(offer.type) && x >= item.x && y >= item.y && x < item.x + item.width && y < item.y + item.height);
    return target ? {frame, target} : null;
  }
  function move(event) {
    if (!event.isTrusted || !valid() || event.pointerId !== offer.pointerId) return;
    if (offer.native) { event.preventDefault(); return; }
    if (!(event.buttons & 1)) { clear(); return; }
    if (Math.hypot(event.clientX - offer.x, event.clientY - offer.y) >= 6) offer.armed = true;
    const target = targetAt(event);
    offer.grip.style.cursor = target ? 'copy' : 'grabbing';
    for (const [iframe, overlay] of overlays) {
      const selected = target?.frame.iframe === iframe;
      overlay.style.background = selected ? 'rgba(var(--mdx-accent, 0, 247, 255), .14)' : 'transparent';
      overlay.style.outline = selected ? '2px solid rgb(var(--mdx-accent, 0, 247, 255))' : 'none';
      overlay.style.cursor = selected ? 'copy' : 'grabbing';
    }
    event.preventDefault();
  }
  function up(event) {
    if (!event.isTrusted || !valid() || event.pointerId !== offer.pointerId || event.button !== 0) return;
    // The native coordinator observes the real release and window under the
    // cursor; a captured source-window pointerup cannot select the recipient.
    if (offer.native) { event.preventDefault(); event.stopPropagation(); return; }
    const recipient = targetAt(event), completed = offer; clear();
    event.preventDefault(); event.stopPropagation();
    if (!completed.armed || !completed.payload || !recipient) return;
    send(recipient.frame, {action: 'drop', id: completed.id, target: recipient.target.id,
      generation: identity(recipient.frame)?.generation, from: completed.source.name,
      format: completed.type, data: completed.payload.data});
  }
  function begin(event, frame, sourceID, grip) {
    if (!event.isTrusted || event.isPrimary === false || event.button !== 0 || !Number.isInteger(event.pointerId) || event.pointerId < 0 || !current(frame)) return;
    if (offer && offer.pointerId !== event.pointerId) return;
    clear();
    const generation = identity(frame)?.generation;
    if (!generation || registrations.get(frame.iframe)?.generation !== generation) return;
    const source = registrations.get(frame.iframe).sources.find(item => item.id === sourceID);
    if (!source) return;
    offer = {id: nonce(), source: {...frame}, sourceID: source.id, generation, type: source.type,
      pointerId: event.pointerId, x: event.clientX, y: event.clientY, grip, at: Date.now(), armed: false, payload: null,
      native: nativeSupported, nativeReady: false, focus: doc.activeElement?.tagName === 'IFRAME' ? null : doc.activeElement};
    try { grip.setPointerCapture(event.pointerId); } catch (_) { clear(); return; }
    // Pointer capture alone leaves keyboard events inside a focused iframe.
    // This real press focuses its host handle so Escape cancels synchronously,
    // without changing the iframe document, input value or scroll position.
    try { grip.focus({preventScroll: true}); } catch (_) { clear(); return; }
    if (doc.activeElement !== grip) { clear(); return; }
    timer = setTimeout(clear, TTL); event.preventDefault(); event.stopPropagation();
    if (offer.native) {
      const started = offer;
      void host.nativeTransferBegin({id:started.id,name:frame.name,session:frame.session,generation,source:source.id}).then(accepted => {
        if (offer !== started) { if (accepted) void host.nativeTransferCancel(started.id).catch(() => {}); return; }
        if (!accepted) { clear(); return; }
        started.nativeReady = true;
        if (started.payload) prepareNative(started);
      }).catch(() => { if (offer === started) clear(); });
    }
    send(frame, {action: 'prepare', id: offer.id, source: source.id, generation});
    refresh();
  }
  const geometry = item => item && ID.test(item.id) && ['x', 'y', 'width', 'height'].every(key => Number.isFinite(item[key])) && item.width > 0 && item.height > 0;
  function prepareNative(selected) {
    if (selected.nativeSent || !selected.nativeReady || !selected.payload) return;
    selected.nativeSent = true;
    void host.nativeTransferPrepared({id:selected.id,data:selected.payload.data}).catch(() => { if (offer === selected) clear(); });
  }
  function publishNative() {
    if (typeof host.nativeTransferRegister !== 'function') return;
    const width = host.innerWidth, height = host.innerHeight, result = [];
    for (const frame of disposed ? [] : frames()) {
      const registration = registrations.get(frame.iframe), box = frame.iframe.getBoundingClientRect();
      if (!visible(frame) || registration?.session !== frame.session || registration.generation !== identity(frame)?.generation) continue;
      const clip = (item, source) => {
        const left = Math.max(0,box.left+frame.iframe.clientLeft,box.left+frame.iframe.clientLeft+item.x);
        const top = Math.max(0,box.top+frame.iframe.clientTop,box.top+frame.iframe.clientTop+item.y);
        const right = Math.min(width,box.right??box.left+box.width,box.left+frame.iframe.clientLeft+item.x+item.width);
        const bottom = Math.min(height,box.bottom??box.top+box.height,box.top+frame.iframe.clientTop+item.y+item.height);
        if (right<=left||bottom<=top||(source&&(right-left<16||bottom-top<16))) return null;
        return source ? {id:item.id,type:item.type,x:right-16,y:top,width:16,height:16} : {id:item.id,types:item.types,x:left,y:top,width:right-left,height:bottom-top};
      };
      result.push({name:frame.name,session:frame.session,generation:registration.generation,sources:registration.sources.map(s=>clip(s,true)).filter(Boolean),targets:registration.targets.map(t=>clip(t,false)).filter(Boolean)});
    }
    const snapshot = JSON.stringify({width,height,frames:result});
    if (snapshot === nativeSnapshot) return;
    nativeSnapshot = snapshot; const revision = ++nativeRevision;
    void host.nativeTransferRegister(JSON.parse(snapshot)).then(answer => { if (revision===nativeRevision&&!disposed) nativeSupported=answer?.supported===true; }).catch(() => { if (revision===nativeRevision) {nativeSupported=false;nativeSnapshot='';if(offer?.native)clear();} });
  }
  function nativeEvent(event) {
    const value = event.detail;
    if (!value || !ID.test(value.id) || disposed) return;
    if (value.action === 'offer') { nativeOffer=value; nativeHover=null; refresh(); return; }
    if (value.id !== nativeOffer?.id && value.id !== offer?.id) return;
    if (value.action === 'hover') { nativeHover=value; refresh(); return; }
    if (value.action === 'end') { clear(false); return; }
    if (value.action !== 'drop') return;
    const frame=frames().find(f=>f.name===value.name&&f.session===value.session&&identity(f)?.generation===value.generation&&current(f));
    const registration=frame&&registrations.get(frame.iframe);
    if (!frame||!registration?.targets.some(t=>t.id===value.target&&t.types.includes(value.format))) return;
    let payload;try { payload=transferPayload(value.format,value.data); } catch (_) { return; }
    send(frame,{action:'drop',id:value.id,target:value.target,generation:value.generation,from:value.from,format:payload.type,data:payload.data});
  }
  function refresh() {
    if (disposed) return;
    const live = frames(), wanted = new Set();
    const origin = layer.getBoundingClientRect();
    for (const frame of live) {
      if (identity(frame)?.session !== frame.session) challenge(frame);
      if (!loads.has(frame.iframe)) {
        const loaded = () => { registrations.delete(frame.iframe); if (offer?.source.iframe === frame.iframe) clear(); const next = frames().find(item => item.iframe === frame.iframe); if (next) challenge(next); refresh(); };
        loads.set(frame.iframe, loaded); frame.iframe.addEventListener('load', loaded);
      }
      const registration = registrations.get(frame.iframe), box = frame.iframe.getBoundingClientRect();
      if (!visible(frame) || registration?.session !== frame.session || registration.generation !== identity(frame)?.generation) continue;
      for (const source of registration.sources) {
        // Reserve a small explicit grip inside the source. Clipping never puts
        // a module-controlled overlay outside its own visible frame rectangle.
        const left = Math.max(box.left + frame.iframe.clientLeft, box.left + frame.iframe.clientLeft + source.x);
        const top = Math.max(box.top + frame.iframe.clientTop, box.top + frame.iframe.clientTop + source.y);
        const right = Math.min(box.right ?? box.left + box.width, box.left + frame.iframe.clientLeft + source.x + source.width);
        const bottom = Math.min(box.bottom ?? box.top + box.height, box.top + frame.iframe.clientTop + source.y + source.height);
        if (right - left < 16 || bottom - top < 16) continue;
        const key = frame.name + ':' + frame.session + ':' + registration.generation + ':' + source.id; wanted.add(key);
        let grip = grips.get(key);
        if (!grip) {
          grip = doc.createElement('span'); grip.className = 'app-transfer-grip'; grip.textContent = '⠿';
          grip.tabIndex = -1; grip.setAttribute('role', 'button'); grip.dataset.app = frame.name;
          Object.assign(grip.style, {position: 'absolute', width: '16px', height: '16px', zIndex: '2', display: 'grid', placeItems: 'center', pointerEvents: 'auto',
            font: '16px/1 sans-serif', color: 'rgb(var(--mdx-accent, 0, 247, 255))', background: 'rgb(var(--mdx-surface, 6, 10, 18))', borderRadius: '3px', cursor: 'grab', touchAction: 'none', userSelect: 'none'});
          grip.addEventListener('pointerdown', event => begin(event, frame, source.id, grip));
          grip.addEventListener('lostpointercapture', event => { if (offer?.grip === grip && offer.pointerId === event.pointerId && !offer.native) clear(); });
          layer.appendChild(grip); grips.set(key, grip);
        }
        grip.title = source.label || label();
        grip.setAttribute('aria-label', grip.title);
        Object.assign(grip.style, {left: `${right - 16 - origin.left}px`, top: `${top - origin.top}px`});
      }
    }
    for (const [key, grip] of grips) if (!wanted.has(key)) { if (offer?.grip === grip) clear(); grip.remove(); grips.delete(key); }
    for (const [iframe, loaded] of loads) if (!live.some(frame => frame.iframe === iframe)) {
      iframe.removeEventListener('load', loaded); loads.delete(iframe); documents.delete(iframe); registrations.delete(iframe); readyDocuments.delete(iframe);
    }
    publishNative();
    if (offer && !valid()) return;
    if (!offer && !nativeOffer) return;
    const visibleTargets = new Set();
    for (const frame of live) if (frame.iframe !== offer?.source.iframe && visible(frame)) {
      visibleTargets.add(frame.iframe); let overlay = overlays.get(frame.iframe);
      if (!overlay) {
        overlay = doc.createElement('div'); overlay.className = 'app-transfer-target'; overlay.setAttribute('aria-hidden', 'true');
        Object.assign(overlay.style, {position: 'absolute', zIndex: '1', boxSizing: 'border-box', pointerEvents: 'auto'});
        layer.appendChild(overlay); overlays.set(frame.iframe, overlay);
        send(frame, {action: 'refresh', generation: identity(frame)?.generation});
      }
      const box = frame.iframe.getBoundingClientRect();
      Object.assign(overlay.style, {left: `${box.left - origin.left}px`, top: `${box.top - origin.top}px`, width: `${box.width}px`, height: `${box.height}px`});
      if (nativeOffer || offer?.native) {
        const selected=nativeHover?.name===frame.name&&nativeHover.session===frame.session&&nativeHover.generation===identity(frame)?.generation&&nativeHover.target;
        overlay.style.background=selected?'rgba(var(--mdx-accent, 0, 247, 255), .14)':'transparent';
        overlay.style.outline=selected?'2px solid rgb(var(--mdx-accent, 0, 247, 255))':'none';overlay.style.cursor=selected?'copy':'grabbing';
      }
    }
    for (const [iframe, overlay] of overlays) if (!visibleTargets.has(iframe)) { overlay.remove(); overlays.delete(iframe); }
  }
  function receive(event) {
    const data = event.data;
    if (!data || data.type !== 'multidex:drag:frame') return;
    const frame = frames().find(frame => frame.iframe.contentWindow === event.source);
    if (!frame || data.session !== frame.session) return;
    if (identity(frame)?.session !== frame.session) { refresh(); return; }
    if (data.generation !== identity(frame).generation) return;
    if (data.action === 'register') {
      const targets = Array.isArray(data.targets) ? data.targets.slice(0, 64).filter(item => geometry(item) && Array.isArray(item.types) && item.types.length > 0 && item.types.length <= 16 && item.types.every(type => typeof type === 'string' && TYPE.test(type))) : [];
      const sources = Array.isArray(data.sources) ? data.sources.slice(0, 64).filter(item => geometry(item) && typeof item.type === 'string' && TYPE.test(item.type)) : [];
      registrations.set(frame.iframe, {session: frame.session, generation: data.generation,
        targets: targets.map(item => ({id: item.id, types: [...item.types], x: item.x, y: item.y, width: item.width, height: item.height})),
        sources: sources.map(item => ({id: item.id, type: item.type, label: String(item.label || '').slice(0, 80), x: item.x, y: item.y, width: item.width, height: item.height}))});
      if (readyDocuments.get(frame.iframe)!==data.generation) {readyDocuments.set(frame.iframe,data.generation);onDocumentReady?.({name:frame.name,session:frame.session});}
      refresh();
    } else if (data.action === 'prepared' && valid() && offer.source.iframe === frame.iframe && data.id === offer.id && data.source === offer.sourceID) {
      if (offer.payload) return;
      if (data.ok !== true) { clear(); return; }
      try { offer.payload = transferPayload(offer.type, data.data); if (offer.native) prepareNative(offer); } catch (_) { clear(); }
    }
  }
  function key(event) { if (event.key === 'Escape') clear(); }
  function newPress(event) { if (event.isTrusted && offer?.pointerId === event.pointerId) clear(); }
  const blur=()=>{if (!offer?.native&&!nativeOffer) clear();};
  host.addEventListener('message', receive); host.addEventListener('resize', refresh); host.addEventListener('scroll', refresh, true);
  host.addEventListener('pointermove', move, true); host.addEventListener('pointerup', up, true); host.addEventListener('pointercancel', clear, true);
  host.addEventListener('pointerdown', newPress, true);
  host.addEventListener('keydown', key, true); host.addEventListener('blur', blur);host.addEventListener('mdx:native-transfer',nativeEvent); refresh();
  return {refresh, cancel: clear, dispose() {
    disposed = true; clear(); publishNative();for (const grip of grips.values()) grip.remove(); grips.clear(); registrations.clear(); documents.clear();readyDocuments.clear(); layer.remove();
    for (const [iframe, loaded] of loads) iframe.removeEventListener('load', loaded); loads.clear();
    host.removeEventListener('message', receive); host.removeEventListener('resize', refresh); host.removeEventListener('scroll', refresh, true);
    host.removeEventListener('pointermove', move, true); host.removeEventListener('pointerup', up, true); host.removeEventListener('pointercancel', clear, true);
    host.removeEventListener('pointerdown', newPress, true);
    host.removeEventListener('keydown', key, true); host.removeEventListener('blur', blur);host.removeEventListener('mdx:native-transfer',nativeEvent);
  }};
}
