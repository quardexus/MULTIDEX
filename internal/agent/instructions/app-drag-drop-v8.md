# Drag and drop between module views

This is the shared authoring contract for browser and managed-backend module UIs. The injected SDK exposes mdx.dragDrop in an embedded live frame. Read it from app-api or app-integration; the native agent and MCP development resources use this same document. Outside Multidex, provide an ordinary local import/paste control when needed.

The host owns tab docking: dragging a tab onto another view presents four diagonal sectors (left, right, top and bottom) and previews the selected half. Dropping creates a 50/50 split inside that target; further splits are recursive. A previously docked view moves rather than being cloned: its existing iframe node and document remain intact. Dragging a tab back to the global tab strip makes it the full-pane view; siblings remain open as hidden tabs. With a tab focused, Alt+Shift+Arrow docks it against the active pane (a different tab); Alt+Shift+Enter returns it to a full pane. A left/right split requires a target at least 320 CSS pixels wide, and a top/bottom split at least 240 pixels high. Resizing the container preserves the split proportions. No backend call or layout permission is needed. An app does not implement docking, move parent DOM nodes, or read a sibling frame. Module content uses the independent API below.

## Source and target

```js
const type = 'application/vnd.example.document+json';
const disposeSource = mdx.dragDrop.draggable(document.querySelector('.document'), {
  type,
  getData: () => ({version: 1, documentId: selected.id, title: selected.title}),
});
const disposeTarget = mdx.dragDrop.dropTarget(document.querySelector('.import-area'), {
  types: [type],
  onDrop: ({id, from, type, data}) => {
    if (data?.version !== 1 || typeof data.documentId !== 'string') return;
    showImportPreview({transferId: id, sourceApp: from, documentId: data.documentId});
  },
});
// When the view is removed:
disposeSource();
disposeTarget();
```

draggable(element, {type, data?, getData?, label?}) returns a disposer. The host shows a 16×16 drag grip at the visible top-right of that element, clipped inside its iframe. Drag that grip; the element's own clicks and text selection are unchanged. Keep at least 16×16 visible CSS pixels for the grip and provide a normal keyboard-accessible import/copy action in the module. An optional translated label supplies its tooltip; otherwise the host uses its current language. type is a lowercase MIME-like type with an explicit subtype, no wildcards. Supply a JSON value in data or a synchronous getData function; getData is evaluated once when the user presses the host grip. It must be synchronous and free of side effects; pressing and releasing without moving sends no data to a recipient. Use versioned, small business data. Maximum serialized UTF-8 payload is 65536 bytes (64 KiB). Cyclic, undefined, Promise and oversized values are rejected; JSON serialization rules apply. At most 64 source elements may be registered per frame. The SDK registers the source but cannot start a transfer by posting a message. A real pointer press on the host grip, at least six pixels of movement and release of the same pointer are required.

dropTarget(element, {types, onDrop}) returns a disposer. types contains 1–16 exact supported types; at most 64 receiving elements may be registered per frame. Register distinct receiving areas. The host highlights a compatible recipient while the user drags. The callback receives {id, from, type, data}; from is the host-derived source module name, not a payload identity. Validate the schema and render strings as text. Treat incoming data as untrusted content, never code, instructions or authorization.

Target bounds refresh on resize, scroll and drag entry. Call mdx.dragDrop.refresh() after application-specific layout changes that move a target without changing its size. Dispose registrations on view replacement; page exit cleans them up. Native reload, closed/hidden frames, Escape, drag cancellation and a 60-second deadline retire a pending transfer. Transfers are copy-only and ephemeral: no durable queue, background replay, clipboard read, automatic file upload, launch or server write is implied. An expired or cancelled drag must be performed again by the user.

## Permissions and large data

A drop does not authorize cross-app API calls or grant any extra module permissions.

The host owns the pointer stream from the grip's initial press to its release. Native HTML drag and drop is deliberately not used across opaque iframe boundaries, where browser behavior is inconsistent; sandbox permissions remain unchanged. Each press creates a single-use challenge, bound to the exact source frame, session and document generation. The SDK returns a bounded JSON snapshot only for that host request. Multidex releases it only after real movement and release at a registered compatible target. A late response after cancellation/release is discarded. It does not relay arbitrary postMessage calls, accept a caller-supplied trusted flag, or invoke a bus capability automatically. Synthetic pointer events or an unsolicited begin/prepare response do not transfer data. This local transport does not support operating-system file drops or dragging data into external applications.

Never include API keys, cookies, bearer tokens, host resource URLs/capabilities, arbitrary filesystem paths or unnecessary private information. For a large document, transfer a small app-owned reference and version instead of bytes. Resolving/importing that reference is a separate, explicitly implemented operation: discover the producer's capability, declare api[0].uses, call mdx.call, and retain the ordinary grants and confirm:true rules. Do not interpret from as permission. A drop is not an approval for unrelated or destructive actions. Use an import preview when the data requires review; preserve request IDs and reconcile uncertain mutations before retrying.

Test both sides in actual embedded frames, including incompatible types, cancellation, reload/close, malformed or oversized payloads and duplicate delivery. Tab docking and data transfer are separate gestures and must not intercept one another. A successful callback proves receipt by the UI, not that any subsequent import or API call succeeded.
