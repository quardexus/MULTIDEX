# Multidex module design, themes, language and dialogs

## Theme and language bootstrap (every app with an interface)

Unless the user explicitly requests otherwise, follow the Multidex theme and language: use the injected `mdx.context` (`mdx.theme`/`mdx.lang`), provide local CSS palettes for the html `data-mdx-theme` values quardex, dark and light, and localize visible text from bundled translations with a fallback. Subscribe during bootstrap with `mdx.onContextChange(({theme,lang}) => ...)` and explicitly apply the initial `mdx.context` before mounting views. Update application state and any app-owned theme attributes directly in the callback, including hidden or inactive frames and when no components are mounted; do not wait for focus, visibilitychange, a render pass or requestAnimationFrame. Later rendering and newly mounted views must read the latest state. Keep the subscription for the document lifetime; do not pin an independent palette or language. The SDK sets `data-mdx-theme` and `html.lang` before the callback; it does not supply app translations or CSS palettes. Discover the supported languages as app-integration describes instead of assuming a fixed list. Keep button surfaces dark or neutral; use neon accents only for borders, text and a subtle glow, never a solid neon background over a whole button.

## Visual hierarchy for every module view

Honor the user's brief and fit the host. Pick one focal point per view that answers the user's first question. A monitor leads with live status and readings, an editor with its document. Give this area the strongest contrast and space. Use one accent per theme across the module for the primary action, selection, focus and live data. Keep peer panels on the same surface. Separate rows with spacing or hairlines instead of tinted boxes inside boxes. Reserve extra colors for meaningful data, warnings and errors. Pair status color with text or a recognizable symbol.

Use the local RGB tokens below for the full interface, including charts and empty states. Keep the layout stable across themes. Redraw canvas marks on context changes.

- Quardex uses a near-black canvas and cyan accents. Give related panels the same translucent glass, thin cyan rim and soft static top reflection. Let the focal area catch a little more light. Keep background and panel cyan washes restrained (shine .02-.035 over a deep near-black surface) so wide tables and dense views never look over-lit. Avoid wallpaper grids, multicolored frames and continuous blur effects.
- Dark uses matte graphite surfaces, neutral dividers and restrained cyan controls. Omit decorative gradients and glow.
- Light uses a soft grey canvas, raised light surfaces, slate accents and dark readable text. Check subtle labels, fields and focus rings against the light background.

Start with 16px between groups, including after the first block, and 12px in compact views. Align content edges. Use Inter or system sans for reading, Orbitron sparingly for short display headings, tabular numerals for changing values and currentColor icons. At 320px stack in task order, wrap long text and keep scrolling local to wide tables. Keep actions reachable during loading, on error and by keyboard. Leave unrelated UI intact on edits.

Optical alignment matters. Balance the space above a panel heading and below it to the divider. Use even line heights, symmetric padding and even icon and dot sizes. Align the visible letters to the icon or control center. Adjust only the text span if needed. At 1×, Inter and Orbitron often need a 1px lift and uppercase Rajdhani a 1px drop. Check the actual font, fallback, numbers and translated labels when a rendered view is available. Allow wrapped headings to grow.

The shared CSS example below starts with local palettes and optional panel styles. For a dashboard, put sibling sections with class `module-panel` in a `module-view` container. Add `is-primary` to the section with the main task. Group related controls inside it. A list, canvas or editor can use one continuous surface. Use the dialog rules only for dialogs.

## Popups

Use native HTML `<dialog>` and `showModal()` for module confirmations, forms and detail popups. This means a themed web dialog like the Multidex shell, not an operating-system window. The dialog belongs to the module document: its top layer and inert background do not cover the parent shell or another module. Do not access `window.parent.document`, create an OS window, or impersonate a host permission/author-trust confirmation.

The shell's own confirmation, `confirmDialog({title,message,confirmLabel,cancelLabel,destructive,opener,checkbox})`, is an internal shell function, not an injected module SDK method. There is no `mdx.dialog`, `mdx.confirm` or `mdx.prompt` API. Do not import the shell's private JS/CSS from an app; bundle the small local template below. `window.alert` is forwarded to a shell notification by the injected SDK; it is not a modal decision. Avoid browser `confirm()`/`prompt()` for app UI.

## Appearance and context

Popups follow the bootstrap above. The SDK sets `html[data-mdx-theme]` and `html.lang`; CSS variables and translated strings are not inherited from the shell across an iframe. Bundle local palettes for quardex, dark and light. The RGB values and desktop geometry below match the existing confirmation component; do not substitute a fixed cyan palette in dark/light mode.

Use a 440px maximum dialog, 16px outer viewport clearance, 14px corner radius, 1px subtle border, subtle 2px semantic top highlight, 24px/64px shadow and a dimmed blurred backdrop. Body spacing is 22px/24px/20px with a split header when an icon is shown (40px rounded badge beside title and copy); title is 14px/20px at weight 700 in Orbitron with 0.1em letter-spacing (matching the shell's profile/registration dialog and modals), message is 13px/20px Inter at weight 400. Prefer bundled Orbitron/Inter faces with a sans-serif fallback. Optional icons use currentColor, a 20px drawing within a 40px rounded surface; choose a glyph appropriate to the action (never a trash bin for non-destructive unload/update actions). Optional checkboxes sit inside a full-width bordered option row. Action area has a faint divider and 10px gaps; Cancel precedes the action in DOM order. Buttons use neutral surfaces and restrained accent/danger tint, never a solid neon fill, with 500 13px/20px Inter and 7px/16px/9px padding inside a 38px height so labels sit optically centered vertically at 1x DPR (if a button mixes icons or spinners with text, keep symmetric container padding and apply a -1px vertical offset to the text span only). Destructive color is reserved for destructive actions. Keep focus outlines visible and disabled actions visually unavailable.

```css
:root, html[data-mdx-theme='quardex'] {
  --mdx-bg: 3, 5, 9;
  --mdx-surface: 6, 10, 18; --mdx-text: 222, 236, 255; --mdx-muted: 106, 120, 144;
  --mdx-hairline: 255, 255, 255; --mdx-recess: 0, 0, 0; --mdx-scrim: 0, 0, 0;
  --mdx-shadow: 0, 0, 0; --mdx-accent: 0, 247, 255; --mdx-danger: 255, 51, 85;
  color-scheme: dark;
}
html[data-mdx-theme='dark'] {
  --mdx-bg: 9, 9, 10;
  --mdx-surface: 24, 24, 26; --mdx-text: 238, 238, 240; --mdx-muted: 148, 148, 154;
  --mdx-hairline: 255, 255, 255; --mdx-recess: 0, 0, 0; --mdx-scrim: 0, 0, 0;
  --mdx-shadow: 0, 0, 0; --mdx-accent: 0, 214, 255; --mdx-danger: 255, 79, 101;
  color-scheme: dark;
}
html[data-mdx-theme='light'] {
  --mdx-bg: 229, 231, 234;
  --mdx-surface: 240, 241, 243; --mdx-text: 52, 56, 63; --mdx-muted: 107, 112, 121;
  --mdx-hairline: 45, 49, 56; --mdx-recess: 210, 214, 219; --mdx-scrim: 31, 34, 39;
  --mdx-shadow: 45, 49, 56; --mdx-accent: 78, 91, 108; --mdx-danger: 177, 70, 76;
  color-scheme: light;
}
:root {
  --text: rgb(var(--mdx-text)); --muted: rgb(var(--mdx-muted));
  --neon-1: rgb(var(--mdx-accent)); --danger: rgb(var(--mdx-danger));
}
/* Module content. Keep a single accent within each theme. */
.module-view {
  display: grid; gap: 16px; padding: 16px; grid-template-columns: minmax(0, 1fr);
  background: rgb(var(--mdx-bg)); color: var(--text);
}
.module-panel {
  min-width: 0; padding: 14px 18px; overflow-wrap: anywhere;
  background: rgb(var(--mdx-surface)); border-radius: 10px;
  border: 1px solid rgba(var(--mdx-hairline), .13);
}
.module-panel.is-primary { border-color: rgba(var(--mdx-accent), .48); }
.module-panel > h2 {
  display: flex; align-items: center; gap: 8px; margin: 0 0 14px;
  padding-bottom: 14px; border-bottom: 1px solid rgba(var(--mdx-hairline), .1);
  font: 600 14px/20px Inter, sans-serif;
}
[data-mdx-theme='quardex'] .module-view {
  background: radial-gradient(ellipse 72% 420px at 30% 0%, rgba(var(--mdx-accent), .032), transparent), rgb(var(--mdx-bg));
}
[data-mdx-theme='quardex'] .module-panel {
  position: relative; --edge: .24; --shine: .018; --reflection: .36;
  border-color: rgba(var(--mdx-accent), var(--edge));
  background: linear-gradient(175deg, rgba(var(--mdx-accent), var(--shine)), transparent 68px),
    linear-gradient(145deg, rgba(5, 11, 17, .92), rgba(4, 7, 12, .97));
  box-shadow: inset 0 1px 1px rgba(var(--mdx-hairline), .055),
    inset 0 0 10px rgba(var(--mdx-accent), var(--shine)), 0 6px 22px rgba(var(--mdx-shadow), .28);
}
[data-mdx-theme='quardex'] .module-panel::before {
  content: ''; position: absolute; top: -1px; inset-inline-start: 3%; width: 67%; height: 1px;
  pointer-events: none; background: linear-gradient(90deg, transparent, rgba(var(--mdx-accent), var(--reflection)) 32%, transparent);
}
[data-mdx-theme='quardex'] .module-panel > h2 {
  color: color-mix(in srgb, var(--text) 74%, rgb(var(--mdx-accent)));
}
[data-mdx-theme='quardex'] .module-panel.is-primary { --edge: .32; --shine: .028; --reflection: .42; }
[data-mdx-theme='light'] .module-panel { box-shadow: 0 2px 5px rgba(var(--mdx-shadow), .05); }
@media (max-width: 700px) { .module-view { gap: 12px; padding: 12px; } }

.mdx-confirm-dialog {
  --mdx-confirm-tone: var(--mdx-accent);
  box-sizing: border-box; width: min(440px, calc(100vw - 32px));
  max-height: calc(100dvh - 32px); margin: auto; padding: 0; overflow: auto;
  color: var(--text); background: rgb(var(--mdx-surface));
  background-image: linear-gradient(90deg, rgba(var(--mdx-confirm-tone), 0) 0%, rgba(var(--mdx-confirm-tone), .72) 50%, rgba(var(--mdx-confirm-tone), 0) 100%);
  background-size: 100% 2px; background-repeat: no-repeat; background-position: top;
  border: 1px solid rgba(var(--mdx-hairline), .16); border-radius: 14px;
  box-shadow: inset 0 1px 0 rgba(var(--mdx-hairline), .07), 0 24px 64px rgba(var(--mdx-shadow), .55);
  font: 400 14px 'Inter', sans-serif; text-align: start;
}
.mdx-confirm-dialog--danger { --mdx-confirm-tone: var(--mdx-danger); }
.mdx-confirm-dialog::backdrop { background: rgba(var(--mdx-scrim), .68); backdrop-filter: blur(4px); }
.mdx-confirm-body { padding: 22px 24px 20px; }
.mdx-confirm-title { margin: 0 0 6px; font: 700 14px/20px 'Orbitron', sans-serif; letter-spacing: .1em; text-transform: none; overflow-wrap: anywhere; }
.mdx-confirm-message { margin: 0; font: 400 13px/20px 'Inter', sans-serif; color: var(--muted); white-space: pre-wrap; overflow-wrap: anywhere; }
.mdx-confirm-actions { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 10px; padding: 14px 24px; border-top: 1px solid rgba(var(--mdx-hairline), .09); background: rgba(var(--mdx-recess), .22); }
.mdx-confirm-actions button { display: inline-flex; align-items: center; justify-content: center; min-height: 38px; padding: 7px 16px 9px; border: 1px solid rgba(var(--mdx-hairline), .16); border-radius: 8px; background: rgba(var(--mdx-hairline), .03); color: var(--text); font: 500 13px/20px 'Inter', sans-serif; letter-spacing: 0; text-transform: none; cursor: pointer; }
.mdx-confirm-actions button:hover { background: rgba(var(--mdx-hairline), .08); border-color: rgba(var(--mdx-hairline), .28); }
.mdx-confirm-actions button:focus-visible { outline: 2px solid var(--neon-1); outline-offset: 3px; }
.mdx-confirm-actions .mdx-confirm-accept { color: var(--neon-1); background: rgba(var(--mdx-accent), .1); border-color: rgba(var(--mdx-accent), .42); }
.mdx-confirm-actions .mdx-confirm-accept:hover { background: rgba(var(--mdx-accent), .18); border-color: rgba(var(--mdx-accent), .68); box-shadow: 0 0 14px rgba(var(--mdx-accent), .16); }
.mdx-confirm-dialog--danger .mdx-confirm-accept { color: var(--danger); background: rgba(var(--mdx-danger), .1); border-color: rgba(var(--mdx-danger), .44); }
.mdx-confirm-dialog--danger .mdx-confirm-accept:hover { background: rgba(var(--mdx-danger), .18); border-color: rgba(var(--mdx-danger), .7); box-shadow: 0 0 14px rgba(var(--mdx-danger), .18); }
.mdx-confirm-actions button:disabled { opacity: .45; cursor: default; box-shadow: none; }
@media (max-width: 420px) {
  .mdx-confirm-body { padding: 18px 18px 16px; }
  .mdx-confirm-actions { padding: 12px 18px; }
  .mdx-confirm-actions button { flex: 1; min-height: 44px; }
}
```

The phone-only touch-height improvement must not change the desktop layout. Keep content scrollable and controls reachable at 320px width, short landscape heights and browser zoom; long words and translations must wrap. For long forms prefer a scrollable body with reachable actions, without trapping the whole app in overflow:hidden. Handle RTL text with logical alignment and direction appropriate to the selected locale.

## Minimal local confirmation helper

This is app-owned code, not a new host API. `labels(context)` returns localized `{title,message,cancel,accept}` strings from the app's bundled dictionary. Read `await mdx.languages()` for the current supported catalogue (20 languages in this build); support every returned language, including dialog actions, validation/errors, accessible names and optional checkbox text. Keep a fallback, and repaint an already-open popup when language changes. Do not ship English-only buttons inside an otherwise translated app. The host supplies language metadata, not translations.

```js
let activeAppPopup = null, popupSerial = 0;
function confirmAppAction(labels, {destructive = false, opener = document.activeElement} = {}) {
  activeAppPopup?.(); // replace an older popup with a cancelled result
  return new Promise(resolve => {
    const dialog = document.createElement('dialog');
    dialog.className = 'mdx-confirm-dialog';
    dialog.classList.toggle('mdx-confirm-dialog--danger', destructive);
    const body = document.createElement('div'); body.className = 'mdx-confirm-body';
    const title = document.createElement('h2'); title.className = 'mdx-confirm-title';
    const message = document.createElement('p'); message.className = 'mdx-confirm-message';
    const actions = document.createElement('div'); actions.className = 'mdx-confirm-actions';
    const cancel = document.createElement('button'); cancel.type = 'button'; cancel.className = 'mdx-confirm-cancel';
    const accept = document.createElement('button'); accept.type = 'button'; accept.className = 'mdx-confirm-accept';
    title.id = `app-popup-title-${++popupSerial}`; message.id = `app-popup-message-${popupSerial}`;
    dialog.setAttribute('aria-labelledby', title.id); dialog.setAttribute('aria-describedby', message.id);
    body.append(title, message); actions.append(cancel, accept); dialog.append(body, actions);
    let settled = false, backdropPressed = false, unsubscribe;
    const paint = context => {
      const text = labels(context || window.mdx?.context || {theme:'quardex', lang:'en'});
      title.textContent = text.title; message.textContent = text.message;
      cancel.textContent = text.cancel; accept.textContent = text.accept;
    };
    const finish = value => {
      if (settled) return;
      settled = true;
      if (activeAppPopup === dismiss) activeAppPopup = null;
      window.removeEventListener('pagehide', dismiss); unsubscribe?.();
      if (dialog.open) dialog.close();
      dialog.remove();
      if (opener?.isConnected) opener.focus({preventScroll:true});
      resolve(value);
    };
    const dismiss = () => finish(false);
    activeAppPopup = dismiss;
    cancel.addEventListener('click', dismiss);
    accept.addEventListener('click', () => finish(true));
    dialog.addEventListener('cancel', event => { event.preventDefault(); dismiss(); });
    dialog.addEventListener('close', dismiss);
    dialog.addEventListener('keydown', event => {
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); dismiss(); }
      if (event.key === 'Tab') {
        event.preventDefault();
        const targets = [cancel, accept].filter(button => !button.disabled);
        if (targets.length) {
          const index = targets.indexOf(document.activeElement);
          const next = index < 0 ? (event.shiftKey ? targets.length - 1 : 0)
            : (index + (event.shiftKey ? targets.length - 1 : 1)) % targets.length;
          targets[next].focus({preventScroll:true});
        }
      }
    });
    dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
    dialog.addEventListener('click', event => {
      if (backdropPressed && event.target === dialog) dismiss();
      backdropPressed = false;
    });
    window.addEventListener('pagehide', dismiss);
    unsubscribe = window.mdx?.onContextChange(paint);
    try {
      paint(window.mdx?.context); document.body.append(dialog);
      dialog.showModal(); cancel.focus({preventScroll:true});
    } catch { finish(false); } // inability to show the dialog is never approval
  });
}
```

Call `await confirmAppAction(context => translatedDeleteLabels(context.lang), {destructive:true, opener:button})`; `translatedDeleteLabels` is your own bundled translator. Perform the operation only when the result is exactly `true`. Cancellation, Escape, backdrop, pagehide or another popup resolve `false` once. Do not treat closing the popup as approval, automatically click Accept, or submit again after an unknown API result.

Keep the safe Cancel action initially focused for destructive confirmations. Tab/Shift+Tab stay in the modal, Escape cancels, and closing restores the initiating control when it still exists. The two-button example's Tab loop must be extended to every enabled focusable control when adding inputs or a checkbox. A data-erasure checkbox starts unchecked. For rich structured content, label the dialog with its heading and omit a single aria-describedby that would flatten a whole table/form; place initial focus on a suitable heading or input. Form validation stays visible with associated field errors; keep pending actions disabled while the exact request is in flight. Use textContent for user text, not interpolated innerHTML.

Before building, check in the source that all three palettes, the bundled translations with a fallback, long and RTL strings, every dismiss path and replacement/pagehide cleanup are handled. Result review: follow the host Results review policy given with your session instructions. When it calls for live checks, use what ui.call can observe in the installed module: click the opener, query `dialog[open]` and `:focus` (with styles such as color and background-color to compare with the palette), press Tab and Shift+Tab on a dialog control to confirm the focus loop, press Escape, wait_for the dialog to close, then query that focus returned to the opener. These tools cannot switch browsers, viewport sizes, rotation or the host theme and language; report such checks as not performed instead of claiming them.

Standards: [HTML dialog](https://html.spec.whatwg.org/multipage/interactive-elements.html#the-dialog-element), [WAI modal dialog keyboard and focus pattern](https://www.w3.org/WAI/ARIA/apg/patterns/dialog-modal/).
