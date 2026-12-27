// A click is a request, not a saved-file receipt. Native messages are correlated
// to one blob and retained until the native operation reaches a known outcome.
const MAX_BYTES = 100 * 1024 * 1024;
const MAX_CONTAINER_BYTES = 32 * 1024 ** 3 + 512 * 1024 ** 2;
const NATIVE_WAIT_MS = 120000;
const MAX_BROWSER_BLOBS = 4;

// What the native save of the macOS shell takes: an explicit list of kinds,
// never a free extension. The bridge (internal/webview/package_download_darwin.m,
// MDXSaveKinds) keeps the same list and checks it again; the file name's
// extension names the kind there, so a request carries no kind field.
export const SAVE_KINDS = Object.freeze({
  qbox: Object.freeze({ extension: 'qbox', minBytes: 22, maxBytes: MAX_BYTES }),
  // A secrets transfer file (multidex-secrets-transfer-v1, maxTransferFileBytes).
  mdxsecrets: Object.freeze({ extension: 'mdxsecrets', minBytes: 1, maxBytes: 4 * 1024 * 1024 }),
});

function nativeSaveHandler(env) {
  const handler = env.webkit?.messageHandlers?.mdxPackageSave;
  return handler && typeof handler.postMessage === 'function' ? handler : null;
}

export function createPackageSaver(env = window) {
  let pending = null;
  const browserBlobs = new Map();
  let browserBytes = 0;
  const fail = code => Object.assign(new Error(code), { code });
  const release = url => env.URL.revokeObjectURL(url);
  env.addEventListener('pagehide', () => {
    // Native owner teardown cancels its pending operation. Do not revoke a blob
    // merely because the document was temporarily hidden/backgrounded.
    for (const url of browserBlobs.keys()) release(url);
    browserBlobs.clear(); browserBytes = 0;
    if (pending?.handler && !pending.terminal) {
      try { pending.handler.postMessage({ action: 'cancel', id: pending.id }); } catch { /* Native owner teardown already owns cancellation. */ }
    }
  });

  async function nativeSave(handler, blob, filename, sha256, onState) {
    const id = env.crypto.randomUUID();
    const blobURL = env.URL.createObjectURL(blob);
    let resolveResult, rejectResult;
    const result = new Promise((resolve, reject) => { resolveResult = resolve; rejectResult = reject; });
    const op = { id, blobURL, handler, clicked: false, resolved: false, unknown: false,
      terminal: false, seq: 0, cancelRequested: false, statusProbed: false, released: false,
      timer: null, onReceipt: null, snapshot: null, requestStatus: null };
    pending = op;
    const resolveOnce = value => { if (!op.resolved) { op.resolved = true; resolveResult(value); } };
    const publish = value => {
      op.snapshot = Object.freeze({ id, blocked: true, ...value, late: op.resolved });
      try { onState?.(op.snapshot); } catch { /* UI failures cannot change the native outcome. */ }
      return op.snapshot;
    };
    const releaseBlob = () => { if (!op.released) { op.released = true; release(blobURL); } };
    const cleanup = () => {
      env.clearTimeout(op.timer);
      env.removeEventListener('mdx-package-save', op.onReceipt);
      releaseBlob();
      if (pending === op) pending = null;
    };
    const requestCancellation = () => {
      if (op.terminal || op.cancelRequested) return;
      op.cancelRequested = true;
      try { handler.postMessage({ action: 'cancel', id }); } catch { /* Outcome remains unknown. */ }
    };
    op.requestStatus = () => {
      try { handler.postMessage({ action: 'status', id }); } catch { /* A failed read is not cancellation. */ }
    };
    const unknown = (code, metadata = {}) => {
      op.unknown = true;
      op.terminal ||= metadata.operation_state === 'terminal';
      const value = publish({ state: 'unknown', code, operation_state: op.terminal ? 'terminal' : 'pending', ...metadata });
      resolveOnce(value);
      if (op.terminal) {
        env.clearTimeout(op.timer);
        releaseBlob(); // terminal proves no future native use, not a saved/cancelled file
        // Keep the uncertainty guard and status listener. Never silently permit resubmission.
      } else {
        requestCancellation();
        if (!op.statusProbed) { op.statusProbed = true; op.requestStatus(); }
      }
    };
    op.onReceipt = event => {
      const receipt = event.detail;
      if (!receipt || receipt.id !== id || typeof receipt.state !== 'string') return;
      const modern = receipt.kind !== undefined || receipt.seq !== undefined || receipt.operation_state !== undefined;
      if (modern) {
        if (!['event', 'status'].includes(receipt.kind) || !Number.isSafeInteger(receipt.seq) ||
            !['pending', 'terminal', 'not_found'].includes(receipt.operation_state) ||
            !['ready', 'pending', 'completed', 'cancelled', 'failed', 'unknown'].includes(receipt.state)) return;
        if (receipt.operation_state === 'not_found') {
          if (receipt.kind === 'status' && receipt.seq === 0 && !op.terminal)
            unknown('operation_not_found', { operation_state: 'not_found', phase: 'unknown' });
          return;
        }
        // An observational ready snapshot neither clicks nor consumes the
        // original ready event's sequence if that event is still in flight.
        if (receipt.kind === 'status' && receipt.state === 'ready') return;
        if (receipt.seq <= op.seq || receipt.seq < 1) return;
        if (op.terminal && receipt.operation_state !== 'terminal') return;
        if (['completed', 'cancelled', 'failed'].includes(receipt.state) && receipt.operation_state !== 'terminal') return;
        if (['ready', 'pending'].includes(receipt.state) && receipt.operation_state !== 'pending') return;
        op.seq = receipt.seq;
      } else if (op.seq) return; // Never downgrade a sequenced operation to legacy events.
      const metadata = { seq: op.seq, phase: receipt.phase || '',
        operation_state: receipt.operation_state || (['completed', 'cancelled', 'failed'].includes(receipt.state) ? 'terminal' : 'pending') };
      if (receipt.state === 'ready') {
        if (receipt.kind === 'status' || op.clicked || op.unknown) return;
        op.clicked = true;
        publish({ state: 'pending', ...metadata });
        try {
          const anchor = env.document.createElement('a');
          anchor.href = blobURL; anchor.download = filename;
          anchor.click();
        } catch { unknown('download_request_failed'); }
        return;
      }
      if (receipt.state === 'pending') {
        env.clearTimeout(op.timer);
        if (receipt.phase !== 'choosing_destination' && !op.unknown) {
          op.timer = env.setTimeout(() => unknown('receipt_timeout'), NATIVE_WAIT_MS);
        }
        publish({ state: op.unknown ? 'unknown' : 'pending', code: op.snapshot?.code || '', ...metadata });
        return;
      }
      if (receipt.state === 'unknown') { unknown(typeof receipt.code === 'string' ? receipt.code : 'native_unknown', metadata); return; }
      if (!['completed', 'cancelled', 'failed'].includes(receipt.state)) return;
      if (receipt.state === 'completed' && (!op.clicked || receipt.bytes !== blob.size || receipt.sha256 !== sha256 ||
          typeof receipt.basename !== 'string' || !receipt.basename || /[\\/\0\r\n]/.test(receipt.basename))) {
        unknown('invalid_completion_receipt'); return;
      }
      op.terminal = true;
      cleanup();
      const value = publish({ state: receipt.state, code: receipt.code || '', blocked: false, ...metadata,
        bytes: receipt.bytes, sha256: receipt.sha256, basename: receipt.basename });
      if (receipt.state === 'failed') {
        if (!op.resolved) { op.resolved = true; rejectResult(fail(typeof receipt.code === 'string' ? receipt.code : 'native_failed')); }
      } else resolveOnce(value);
    };
    env.addEventListener('mdx-package-save', op.onReceipt);
    op.timer = env.setTimeout(() => unknown('receipt_timeout'), NATIVE_WAIT_MS);
    publish({ state: 'pending', operation_state: 'pending', phase: 'registering', seq: 0 });
    try { handler.postMessage({ action: 'prepare', id, blobURL, filename, bytes: blob.size, sha256 }); }
    catch { unknown('native_request_unknown'); }
    return result;
  }

  async function savePackageResponse(response, filename, { onState, exportURL } = {}) {
    if (pending) throw fail('save_busy');
    if (typeof filename !== 'string' || filename.length > 180 || !/\.qbox$/i.test(filename) || /[\\/:\0\r\n]/.test(filename)) throw fail('filename_invalid');
    const handler = nativeSaveHandler(env);
    const picker = typeof env.showSaveFilePicker === 'function';
    if (exportURL && !/^\/api\/v1\/sharing\/export\/[a-z0-9][a-z0-9-]*$/.test(exportURL) &&
        !/^\/api\/v1\/modules\/[a-z0-9][a-z0-9-]*\/versions\/[a-zA-Z0-9_+.%~-]+\/download(?:\?channel=[a-zA-Z0-9._%-]+)?$/.test(exportURL)) throw fail('export_url_invalid');
    const reading = {};
    pending = reading;
    try {
      if (exportURL && !picker && !handler) {
        // Let the browser stream the attachment. A request is not a receipt.
        const link = env.document.createElement('a');
        link.href = exportURL; link.download = filename; link.click();
        return { state: 'requested' };
      }
      let handle;
      if (picker) {
        try {
          // Keep user activation. The archive may take minutes to produce.
          handle = await env.showSaveFilePicker({ suggestedName: filename,
            types: [{ description: 'QBOX', accept: { 'application/octet-stream': ['.qbox'] } }] });
        } catch (error) {
          if (error?.name === 'AbortError') return { state: 'cancelled' };
          throw error;
        }
      }
      if (exportURL) response = await env.fetch(exportURL, {cache: 'no-store'});
      if (!response?.ok) {
        const error = fail('response_failed');
        if (exportURL && response?.headers?.get?.('content-type')?.includes('application/json')) {
          try {
            const reason = (await response.json())?.error;
            if (typeof reason === 'string' && reason.trim()) error.message = reason.trim().slice(0, 512);
          } catch { /* Preserve a generic error on a broken refusal. */ }
        }
        throw error;
      }
      const rawSize = response.headers.get('X-Multidex-Package-Size');
      const expectedBytes = /^\d+$/.test(rawSize || '') ? Number(rawSize) : NaN;
      const digest = response.headers.get('X-Multidex-Package-SHA256');
      const stream = handle && response.body?.getReader;
      if (!Number.isSafeInteger(expectedBytes) || expectedBytes < 22 ||
          expectedBytes > (stream ? MAX_CONTAINER_BYTES : MAX_BYTES) || !/^[a-f0-9]{64}$/.test(digest || '')) throw fail('package_metadata_invalid');
      if (stream) {
        const writable = await handle.createWritable();
        let reader, bytes = 0;
        try {
          reader = response.body.getReader();
          for (;;) {
            const { done, value } = await reader.read();
            if (done) break;
            bytes += value.byteLength;
            if (bytes > expectedBytes) throw fail('package_size_mismatch');
            await writable.write(value);
          }
          if (bytes !== expectedBytes) throw fail('package_size_mismatch');
          await writable.close();
          return { state: 'completed', bytes };
        } catch (error) {
          try { await reader?.cancel(); } catch {}
          try { await writable.abort(); } catch {}
          throw error;
        } finally { reader?.releaseLock?.(); }
      }
      const blob = await response.blob();
      if (blob.size !== expectedBytes) throw fail('package_size_mismatch');
      if (handle) {
        const writable = await handle.createWritable();
        try { await writable.write(blob); await writable.close(); }
        catch (error) { try { await writable.abort?.(); } catch {} throw error; }
        return { state: 'completed', bytes: blob.size };
      }
      if (handler) return await nativeSave(handler, blob, filename, digest, onState);
      if (browserBlobs.size >= MAX_BROWSER_BLOBS || browserBytes + blob.size > MAX_BYTES) throw fail('save_busy');
      const url = env.URL.createObjectURL(blob);
      const anchor = env.document.createElement('a');
      anchor.href = url; anchor.download = filename;
      browserBlobs.set(url, blob.size); browserBytes += blob.size;
      try { anchor.click(); }
      catch (error) { browserBlobs.delete(url); browserBytes -= blob.size; release(url); throw error; }
      return { state: 'requested' };
    } finally {
      if (pending === reading) pending = null;
    }
  }

  // Saves bytes the page already holds through the same native operation as a
  // package: the save panel, a private stage, then size and SHA-256 checked
  // before the file appears under the chosen name. Native only, and only a
  // kind of SAVE_KINDS within its bounds; one operation at a time for both.
  // Resolves completed, cancelled or unknown; a refusal or failure rejects
  // with its code, and nothing was written.
  async function saveFile(blob, filename, { kind, onState } = {}) {
    if (pending) throw fail('save_busy');
    const spec = Object.prototype.hasOwnProperty.call(SAVE_KINDS, kind) ? SAVE_KINDS[kind] : null;
    if (!spec) throw fail('kind_invalid');
    const extension = `.${spec.extension}`;
    if (typeof filename !== 'string' || filename.length > 180 || filename.length <= extension.length ||
        !filename.toLowerCase().endsWith(extension) || /[\\/:\0\r\n]/.test(filename)) throw fail('filename_invalid');
    if (typeof blob?.arrayBuffer !== 'function') throw fail('file_invalid');
    if (!Number.isSafeInteger(blob.size) || blob.size < spec.minBytes || blob.size > spec.maxBytes) throw fail('size_invalid');
    const handler = nativeSaveHandler(env);
    if (!handler) throw fail('native_save_unavailable');
    if (typeof env.crypto?.subtle?.digest !== 'function') throw fail('digest_unavailable');
    // Reserved before the asynchronous digest, as a package's body read is.
    const reading = {};
    pending = reading;
    try {
      const digest = new Uint8Array(await env.crypto.subtle.digest('SHA-256', await blob.arrayBuffer()));
      const sha256 = Array.from(digest, byte => byte.toString(16).padStart(2, '0')).join('');
      return await nativeSave(handler, blob, filename, sha256, onState);
    } finally {
      if (pending === reading) pending = null;
    }
  }
  savePackageResponse.saveFile = saveFile;
  savePackageResponse.nativeAvailable = () => nativeSaveHandler(env) !== null;
  savePackageResponse.getState = () => pending ? (pending.snapshot || { state: 'pending', blocked: true, operation_state: 'pending' }) : null;
  savePackageResponse.requestStatus = () => { pending?.requestStatus?.(); return savePackageResponse.getState(); };
  return savePackageResponse;
}

let defaultSaver;
export function savePackageResponse(response, filename, options) {
  defaultSaver ||= createPackageSaver(window);
  return defaultSaver(response, filename, options);
}
// Another kind of file through the same saver, so a package and, say, a
// secrets transfer file never run at once (the native owner allows one).
export function saveNativeFile(blob, filename, options) {
  defaultSaver ||= createPackageSaver(window);
  return defaultSaver.saveFile(blob, filename, options);
}
export function nativeFileSaveAvailable() { return nativeSaveHandler(window) !== null; }
export function getPackageSaveState() { return defaultSaver?.getState() || null; }
export function requestPackageSaveStatus() { return defaultSaver?.requestStatus() || null; }

// Both export surfaces use the same operation. A timeout changes its presentation,
// not permission to click Save again. Refresh only reads that operation's ID.
export function createPackageSaveFeedback(button, { setBusy, onLateResult, refreshLabel, unknownLabel,
  requestStatus = requestPackageSaveStatus }) {
  let blocked = false, refresh = null;
  return {
    onState(state) {
      blocked = state.blocked;
      setBusy(blocked && state.operation_state !== 'terminal', state.state === 'unknown' ? unknownLabel : '');
      button.disabled = blocked;
      if (state.state === 'unknown' && blocked) {
        if (!refresh) {
          refresh = button.ownerDocument.createElement('button');
          refresh.type = 'button'; refresh.className = button.className;
          refresh.classList.add('package-save-status');
          refresh.textContent = refreshLabel; refresh.title = unknownLabel;
          refresh.addEventListener('click', () => requestStatus());
          button.after(refresh);
        }
      } else { refresh?.remove(); refresh = null; }
      if (state.late && state.operation_state === 'terminal') onLateResult(state);
    },
    finish() {
      if (!blocked) { setBusy(false); button.disabled = false; }
    },
  };
}
