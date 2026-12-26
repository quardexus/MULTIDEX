import { t } from '../i18n.js';
import { openConversationImage, closeConversationImage } from './conversation-image-viewer.js';

// Files belong to a composer draft until a durable turn receipt acknowledges
// their exact IDs. Upload completion must never move them to another chat.
export function createConversationAttachments({composer, input, api, t, session, onChange, onError}) {
  const make = (tag, cls, parent) => { const node = document.createElement(tag); node.className = cls; parent?.appendChild(node); return node; };
  const strip = make('div', 'agent-attachments hidden'); strip.id = 'agentAttachments';
  composer.prepend(strip);
  const toolbar = make('div', 'agent-composer-toolbar', composer);
  const controls = make('div', 'agent-composer-actions', toolbar);
  const attach = make('button', 'agent-composer-action', controls); attach.type = 'button'; attach.id = 'agentAttach';
  const icon = document.createElementNS?.('http://www.w3.org/2000/svg', 'svg') || document.createElement('svg');
  icon.setAttribute('viewBox', '0 0 24 24'); icon.setAttribute('width', '18'); icon.setAttribute('height', '18'); icon.setAttribute('fill', 'none'); icon.setAttribute('stroke', 'currentColor'); icon.setAttribute('stroke-width', '1.6'); icon.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS?.('http://www.w3.org/2000/svg', 'path') || document.createElement('path');
  path.setAttribute('d', 'M8 12.5 14.5 6a3 3 0 0 1 4.25 4.25l-8 8a5 5 0 0 1-7.07-7.07l8-8M8 12.5l6-6a1 1 0 0 1 1.42 1.42l-6 6a2 2 0 0 1-2.84-2.84'); icon.appendChild(path); attach.appendChild(icon);
  const picker = make('input', 'hidden', composer); picker.type = 'file'; picker.multiple = true; picker.tabIndex = -1; picker.id = 'agentFilePicker';
  const memory = composer.querySelector('#agentMemoryToggle'); if (memory) controls.prepend(memory);
  const effort = composer.querySelector('#agentEffortControl'); if (effort) toolbar.appendChild(effort);
  const send = composer.querySelector('#agentSend'); if (send) toolbar.appendChild(send);
  const drop = make('div', 'agent-composer-drop hidden', composer);
  const drafts = new Map(), views = new Map(), restoring = new Map();
  let disposed = false, locked = false, dragDepth = 0, serial = 0, rendering = false, renderedSession = session() || '';
  const key = () => session() || '';
  const items = () => drafts.get(key()) || [];
  const size = bytes => bytes >= 1048576 ? `${(bytes / 1048576).toFixed(1)} MB` : `${Math.max(1, Math.ceil(bytes / 1024))} KB`;
  const release = item => { if (item.preview) { closeConversationImage(false, item.preview); URL.revokeObjectURL?.(item.preview); } };
  const fileURL = (id, fileID) => `/api/v1/agent/sessions/${encodeURIComponent(id)}/files/${encodeURIComponent(fileID)}/content`;

  function render() {
    if (disposed || rendering) return;
    rendering = true;
    try {
      if (renderedSession !== key()) { closeConversationImage(false); renderedSession = key(); }
      const active = items(), present = new Set(active.map(item => item.key));
      for (const [id, view] of views) if (!present.has(id)) { view.card.remove(); views.delete(id); }
      for (const item of active) {
        let view = views.get(item.key);
        if (!view) {
          const card = make('div', 'agent-attachment', strip);
          const open = make('button', 'agent-attachment-open hidden', card); open.type = 'button';
          const image = make('img', 'agent-attachment-preview', open); image.alt = '';
          open.addEventListener('click', () => openConversationImage(image.getAttribute('src'), open));
          const kind = make('span', 'agent-attachment-kind', card); kind.textContent = 'FILE';
          const body = make('div', 'agent-attachment-body', card);
          const name = make('span', 'agent-attachment-name', body);
          const detail = make('span', 'agent-attachment-detail', body);
          const remove = make('button', 'agent-attachment-remove', card); remove.type = 'button'; remove.textContent = '×';
          remove.addEventListener('click', () => { if (locked || item.uploading) return; drafts.set(key(), items().filter(value => value !== item)); release(item); render(); input.focus({preventScroll:true}); onChange(); });
          view = {card,open,image,kind,body,name,detail,remove}; views.set(item.key, view);
        }
        const preview = item.preview || (/^image\/(png|jpeg|gif|webp)$/.test(item.attachment?.media_type) ? fileURL(key(), item.attachment.id) : '');
        if (preview && view.image.getAttribute('src') !== preview) view.image.setAttribute('src', preview);
        if (!preview) view.image.removeAttribute('src');
        view.open.classList.toggle('hidden', !preview); view.kind.classList.toggle('hidden', !!preview);
        view.open.title = t('agent.image_view'); view.open.setAttribute('aria-label', view.open.title);
        view.name.textContent = item.name; view.name.title = item.name;
        view.name.classList.toggle('hidden', !!preview);
        view.body.classList.toggle('hidden', !!preview && !item.error && !item.uploading);
        view.detail.textContent = item.error || (item.uploading ? t('agent.files_uploading') : item.needsMetadata ? '' : size(item.bytes));
        view.card.classList.toggle('agent-attachment--error', !!item.error);
        view.remove.disabled = locked || !!item.uploading;
        view.remove.title = t('agent.file_remove') + ': ' + item.name; view.remove.setAttribute('aria-label', view.remove.title);
      }
      strip.classList.toggle('hidden', !active.length);
      attach.disabled = locked || active.length >= 8;
      attach.title = t('agent.files_attach'); attach.setAttribute('aria-label', attach.title);
      drop.textContent = t('agent.files_drop');
    } finally { rendering = false; }
  }

  function add(files) {
    if (disposed || locked) return;
    const active = [...items()];
    for (const file of Array.from(files || [])) {
      if (active.length >= 8 || file.size > 16*1048576 || active.reduce((sum,item) => sum+item.bytes,0)+file.size > 32*1048576) { onError(t('agent.files_limit')); break; }
      if (!file.name) continue;
      const preview = /^image\/(png|jpeg|gif|webp)$/.test(file.type) && URL.createObjectURL ? URL.createObjectURL(file) : '';
      active.push({key:++serial,file,name:file.name,bytes:file.size,preview});
    }
    drafts.set(key(),active); render(); onChange(); input.focus({preventScroll:true});
  }
  const onPick = () => { add(picker.files); picker.value = ''; };
  const onPaste = event => {
    const files = Array.from(event.clipboardData?.items || []).filter(item => item.kind === 'file').map(item => item.getAsFile()).filter(Boolean);
    if (!files.length || locked) return;
    event.preventDefault(); add(files);
  };
  const containsFiles = event => Array.from(event.dataTransfer?.types || []).includes('Files');
  const onDragEnter = event => { if (!containsFiles(event) || locked) return; event.preventDefault(); dragDepth++; drop.classList.remove('hidden'); };
  const onDragOver = event => { if (containsFiles(event)) event.preventDefault(); };
  const onDragLeave = event => { event.preventDefault(); if (--dragDepth <= 0) { dragDepth=0; drop.classList.add('hidden'); } };
  const onDrop = event => { if (!containsFiles(event)) return; event.preventDefault(); dragDepth=0; drop.classList.add('hidden'); add(event.dataTransfer.files); };
  const onWindowDragOver = event => { if (containsFiles(event)) event.preventDefault(); };
  const onWindowDrop = event => { if (containsFiles(event)) event.preventDefault(); };
  attach.addEventListener('click', () => picker.click()); picker.addEventListener('change', onPick);
  input.addEventListener('paste', onPaste);
  composer.addEventListener('dragenter', onDragEnter); composer.addEventListener('dragover', onDragOver); composer.addEventListener('dragleave', onDragLeave); composer.addEventListener('drop', onDrop);
  window.addEventListener('dragover', onWindowDragOver); window.addEventListener('drop', onWindowDrop);

  return {controls, add, hasFiles: () => items().length > 0,
    capture: () => [...items()],
    move(from,to) { if (from===to || !drafts.has(from)) return; drafts.set(to,drafts.get(from)); drafts.delete(from); render(); },
    forget(id) { for (const item of drafts.get(id) || []) release(item); drafts.delete(id); if (id === session()) render(); },
    accepted(id, ids) {
      const prior=drafts.get(id)||[], used=new Set(ids||[]);
      drafts.set(id,prior.filter(item=>{if(!used.has(item.attachment?.id))return true;release(item);return false;})); render();
    },
    async prepare(id, batch, current = () => true) {
      const ids=[];
      for (const item of batch) {
        if (disposed || !current()) return null;
        if (!item.attachment) {
          // Returning to this draft while its request is in flight must await
          // the same upload. Otherwise its late result can replace the file ID
          // already admitted by a newer Send and leave a duplicate draft.
          if (!item.uploadTask) {
            const form=new FormData(); form.append('file',item.file,item.name);
            item.uploading=true; item.error=''; render();
            item.uploadTask=(async()=>{
              try { item.attachment=await api('POST',`/api/v1/agent/sessions/${encodeURIComponent(id)}/files`,form,0); }
              catch(error) {item.error=error.message||String(error); throw error;}
              finally {item.uploading=false;item.uploadTask=null;render();}
            })();
          }
          await item.uploadTask;
        }
        ids.push(item.attachment.id);
      }
      return ids;
    },
    update({disabled=false}={}) {locked=disabled;render();},
    restorePending(id, attachments) {
      if (!attachments?.length || drafts.get(id)?.length) return;
      drafts.set(id,attachments.map(attachment=>({key:++serial,attachment,name:attachment.name,bytes:attachment.bytes})));render();
    },
    async restorePendingIDs(id, ids, current) {
      const identity = id + ':' + ids.join(',');
      if (!ids.length || disposed || !current()) return;
      // The saved request already owns these immutable IDs. Keep them usable
      // for a file-only retry before the optional display metadata arrives.
      if (!drafts.get(id)?.length) {
        drafts.set(id, ids.map(fileID => ({key:++serial,attachment:{id:fileID},name:t('home.loading'),bytes:0,needsMetadata:true})));
        render();
      }
      const unresolved = (drafts.get(id) || []).filter(item => item.needsMetadata && ids.includes(item.attachment.id));
      if (!unresolved.length || (restoring.get(identity) || 0) > Date.now()) return;
      restoring.set(identity, Infinity);
      let failed = false;
      try {
        const result = await api('GET', `/api/v1/agent/sessions/${encodeURIComponent(id)}/files`);
        if (disposed || !current()) return;
        const files = new Map((result.files || []).map(file => [file.id, file]));
        // Hydrate only the exact retained items. Acceptance/removal may have
        // deleted them while this GET was in flight; never recreate a draft.
        for (const item of unresolved) {
          const attachment = files.get(item.attachment.id);
          if (attachment && drafts.get(id)?.includes(item)) Object.assign(item,{attachment,name:attachment.name,bytes:attachment.bytes,needsMetadata:false});
        }
        render();
      } catch (error) { failed = true; if (current()) onError(error.message || String(error)); }
      finally {
        // A transient GET or a discarded selection must not permanently hide
        // the pending attachments. Back off failures during frequent deltas.
        if (failed) restoring.set(identity, Date.now() + 10000);
        else restoring.delete(identity);
      }
    },
    dispose() {disposed=true;closeConversationImage(false);for(const active of drafts.values())for(const item of active)release(item);drafts.clear();views.clear();input.removeEventListener('paste',onPaste);picker.removeEventListener('change',onPick);for(const [name,fn] of [['dragenter',onDragEnter],['dragover',onDragOver],['dragleave',onDragLeave],['drop',onDrop]])composer.removeEventListener(name,fn);window.removeEventListener('dragover',onWindowDragOver);window.removeEventListener('drop',onWindowDrop);}
  };
}

export function renderConversationFiles(container, sessionID, files) {
  const stamp = JSON.stringify([sessionID, t('agent.image_view'), files.map(file => [file.id, file.name, file.media_type, file.bytes])]);
  if (container._fileStamp === stamp) return;
  container._fileStamp = stamp;
  container._fileViews ||= new Map();
  const keep = new Set(files.map(file => file.id));
  for (const [id, node] of container._fileViews) if (!keep.has(id)) { node.remove(); container._fileViews.delete(id); }
  for (const file of files) {
    const isImage = /^image\/(png|jpeg|gif|webp)$/.test(file.media_type);
    let node = container._fileViews.get(file.id);
    if (node && node.dataset.image !== String(isImage)) { node.remove(); node = null; }
    if (!node) {
      node = document.createElement(isImage ? 'button' : 'a'); node.className = 'agent-message-file';
      node.dataset.image = String(isImage);
      if (isImage) {
        node.type = 'button';
        node.addEventListener('click', () => openConversationImage(node.dataset.source, node));
      } else { node.target = '_blank'; node.rel = 'noopener noreferrer'; }
      container.appendChild(node); container._fileViews.set(file.id, node);
    }
    const source = `/api/v1/agent/sessions/${encodeURIComponent(sessionID)}/files/${encodeURIComponent(file.id)}/content`;
    node.dataset.source = source;
    if (!isImage) node.href = source;
    if (node.dataset.name !== file.name) {
      node.textContent = ''; node.dataset.name = file.name;
      if (isImage) {
        const preview = document.createElement('img'); preview.alt = ''; preview.loading = 'lazy'; node.appendChild(preview);
      } else { const name = document.createElement('span'); name.textContent = file.name; node.appendChild(name); }
    }
    if (isImage) {
      const preview = node.querySelector('img');
      if (preview.getAttribute('src') !== source) preview.setAttribute('src', source);
      node.title = t('agent.image_view'); node.setAttribute('aria-label', node.title);
    } else { node.title = file.name; }
  }
  container.classList.toggle('hidden', !files.length);
}
