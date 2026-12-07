# App calls, dependencies and host navigation

For user-directed drag and drop between module views, read the separate app-drag-drop topic. Tab docking belongs to the host; a module only registers its draggable content and receiving elements through mdx.dragDrop. A drop does not authorize an API call or grant access to another module's files.

## Main Multidex menu (sidebar)

Prefer the Multidex main-menu API for an embedded app's main navigation between sections when creating an app or adding/changing its navigation. Publish suitable top-level sections in the host sidebar and keep one consistent selected section. A single-view app needs no artificial menu; filters, editor tabs, paging, forms, actions and other page-specific controls stay in the app. Follow an explicit user preference for a local menu, and do not redesign unrelated existing navigation as a side effect of an ordinary edit. If the app needs more sections than the host supports, choose its top-level entries and keep secondary navigation in the app.

The existing window.postMessage contract below is the main-menu API. It does not need an api.uses declaration, an apps.call capability or a private HTTP endpoint. There is no mdx.nav SDK method. Avoid a duplicate primary sidebar in the embedded view when the host menu already represents those sections; a usable local fallback remains appropriate for standalone use. This separate instruction owns the protocol details for both create and edit workflows.

App to parent: {type:"multidex:nav:set",items:[{id:"overview",label:"Overview"},{id:"history",label:"History"}]}. Clear with {type:"multidex:nav:clear"}. Multidex accepts messages only from the active app iframe. The menu supports up to eight entries; IDs must be nonempty and unique (maximum 64 characters); labels must be nonempty (display limited to 28 characters). Labels are plain text and must use the app's current translations.

In Multidex 0.7.79+, include activeId:"overview" in nav:set to select the current item, and republish whenever local navigation changes. activeId:null clears selection; an unknown ID also clears it. Omitting activeId preserves the host's last selection while that ID remains in the menu, including language updates and switching back to the same app frame. Multidex owns the styling and uses the same active highlight as its main menu. Send plain labels without selection markers such as a leading bullet.

Each item can include icon:"<svg viewBox=\"0 0 24 24\">...</svg>" (0.7.79+). Use a simple monochrome SVG: path, circle, ellipse, rect, line, polyline, polygon and g are supported. The host renders it at 16 × 16 px with currentColor, preserving fill/stroke none, stroke width/caps/joins, fill rules and the viewBox. Shape geometry and group transforms are supported; CSS, scripts, events, links, external images, definitions, filters and animation are not. Limit the SVG to 8192 characters and 64 descendant elements. Missing or invalid icons use the host's standard menu icon. Do not add an icon glyph to label or inject CSS into the parent.

Parent to app: {type:"multidex:nav:click",id:"history"} when a section is selected; {type:"multidex:nav:request"} when the app becomes the active tab (Multidex 0.7.76+). Register the listener before publishing, verify event.source, publish once at startup and republish on activation and mdx.onContextChange language changes. Navigation stays inside the app; a menu click is not a request to build, install or open another module.

```js
let currentSection = 'overview';
function publishHostMenu() {
  window.parent.postMessage({type: 'multidex:nav:set', activeId: currentSection, items: [
    {id: 'overview', label: t('overview'), icon: '<svg viewBox="0 0 24 24"><path d="M10 20v-6h4v6h5v-8h3L12 3 2 12h3v8z"/></svg>'},
    {id: 'history', label: t('history')},
  ]}, '*');
}
window.addEventListener('message', event => {
  if (event.source !== window.parent || !event.data) return;
  if (event.data.type === 'multidex:nav:request') publishHostMenu();
  if (event.data.type === 'multidex:nav:click' && ['overview', 'history'].includes(event.data.id)) {
    showSection(event.data.id); // the app's own local navigation function
    currentSection = event.data.id;
    publishHostMenu();
  }
});
publishHostMenu();
// After applying the language from mdx.onContextChange, call publishHostMenu again.
```

Result review: follow the host Results review policy given with your session instructions; check navigation in the real host, including tab return or language changes when directly affected. A standalone browser preview has no Multidex parent menu; keep a usable local navigation fallback there if the app supports standalone use.

## Calls and dependencies

To discover the main agent's selected AI connection, use providers.current (apps.call app:"providers", tool:"current", args:{}) or await mdx.currentProvider() in a module declaring that read dependency. It returns one complete provider/model/effort selection, including cli: routes, with revision and updated_at. providers.list also includes it as optional current. Use those exact three fields with an app-owned agent instance; read app-agents for the full dialog API. This metadata does not expose or resume the main chat, and reading it does not run inference.

Declare dependencies in api[0].uses: {"app":"exact-alias","tools":["exact_capability"],"why":"Purpose of this dependency"}. Discover actual contracts first. Browser code uses await mdx.call(app, tool, args); check reply.ok before reply.result, and inspect reply.error. Dependencies do not bypass consent/grants. install permission_diff shows changed dependencies. Do not embed provider secrets or private module ports.

An authorized capability call automatically starts an installed stopped target and waits for its native listener or exact frame handler before sending the API request. Startup shares the call's time budget. If the target's process exits while starting, the call fails at once with error.code:"start_failed" (error.retryable:false), its exit error and, for an app this Multidex built, its last output lines: fix the app before calling again. If that wait expires, the platform returns error.code:"repeat" with error.retryable:true and explains that the API request was not sent. Pause, then repeat the same target, tool and arguments; preserve the operation's dedup key with mdx.call(app, tool, args, {meta:{dedup_key:operationKey}}). Reuse operationKey for retries of that operation, not for different operations. Do not add a tight retry loop or treat a generic timeout as this pre-dispatch signal. A handler timeout or other uncertain mutation may already have taken effect: reconcile state or the saved receipt before repeating it. Agent receipts with may_have_executed:true or state:"uncertain" are not safe startup retries; retryable alone does not establish certainty. Raw app-private URLs do not gain these bus guarantees.

Multidex's own HTTP endpoints use /api/v1/... (registry /api/v1/bus/registry, calls /api/v1/bus/call, provider proxy /api/v1/providers/{id}/...). Use the injected SDK for browser apps instead of constructing admin requests. App-private handlers such as POST /mdx/<tool> and native UI paths belong to the receiving app. They do not become host management APIs. The host enforces declaration dependencies, grants and argument/result validation for both apps and agents.

Callers and receiving apps use the same published capability contract. The host derives the initiator; never accept caller-supplied identity as authority. Data transfer is an ordinary tool with an input schema: read app-tools for a batch example. Read app-events only for notifications, app-skills only for composition, and app-agents only for a module-owned agent.

## Supported languages

Read the current supported languages from the platform before choosing translation targets; do not ask the user to enumerate Multidex languages or assume a fixed list. The agent discovers and calls the built-in read capability through the existing app tools:
```json
{"type":"tool_call","tool":"apps.describe","args":{"app":"mdx","tool":"languages"}}
```
Wait for the contract receipt, then call it in a separate response:
```json
{"type":"tool_call","tool":"apps.call","args":{"app":"mdx","tool":"languages","args":{}}}
```
Use the returned languages[].code and languages[].native_name; when the user requests all Multidex languages, cover every returned code. That agent/server result has selection_scope:"client" and current_locale:null because the selected language belongs to the client; default_locale is a fallback, not evidence of the current selection. At runtime an app reads the same catalogue with await mdx.languages(): this read-only SDK method uses GET /api/v1/ui/languages, needs no api.uses dependency and returns version:"1.0", languages:[{code,native_name}], count, default_locale, selection_scope:"client" and current_locale from the frame's mdx.context.lang (null until known). The catalogue supplies language metadata, not translations: keep app translations bundled with a fallback and follow mdx.context and mdx.onContextChange as the bootstrap in app-popups describes.
