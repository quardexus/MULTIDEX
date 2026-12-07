# Shell UI diagnostics

The debug server exposes window-scoped UI actions. Read `/api/v1/debug/ui/windows`
for the current window ID; IDs and generations belong to that running window.
Send an action to `POST /api/v1/debug/ui/actions`, then read its returned action ID
through `GET /api/v1/debug/ui/actions/{id}` until terminal. An accepted action is not
yet a completed UI observation. Preserve the action ID instead of repeating an
uncertain request. Use the debug server's normal instance identity checks.

Module-scoped `snapshot` and `query` call `app.open`, activate the target iframe,
and may reload it to attach debug instrumentation. This behavior also applies
to 0.7.54 and earlier. Do not use these actions on a live black-screen or restore
failure: capture screenshot/UI Automation evidence first, without activating
or reloading the app. The observation itself can remove the symptom.

Shell actions use `scope: "shell"` and do not accept `module`. They operate on
the shell document without opening or reloading a mini-app. For example:

```json
{
  "window_id": "<current window ID>",
  "scope": "shell",
  "action": "query",
  "args": {"selector": "#agent-panel"}
}
```

Queries support these shell elements:

| Selector | Element |
| --- | --- |
| `#agent-panel` | Conversation panel and its observed outer dimensions |
| `#agentMessages` | Conversation messages viewport |
| `#agentHistory` | Conversation history section |
| `#agentStatus` | Current generation status |
| `#agentSettings` | Provider settings viewport inside the conversation panel |
| `#agentProviderDisplay` | Selected provider label |
| `#agentModelSelect` | Model selector labels; input values are not exported |
| `#agentBuiltinDownload` | Native model operation label and progress state |
| `#providerSettings` | Shared provider configuration controls |
| `#providerBuiltin` | Compatibility query for the former settings native panel; absent in the rebuilt UI |
| `#section-settings` | General platform settings section |
| `.main-content` | The shell's scrollable main viewport |

Results include observed visibility, bounded text, spinners, checkbox state
when applicable, and `scroll_height`, `client_height`, `scroll_top`, and
`scroll_max`. `settings_active` reports the existing `#section-settings.active`
class state; `panel_open` reports `#agent-panel.open`. Both are null if the
corresponding element is absent. A missing element is distinct from a hidden
one; an active panel can still be waiting for its provider controls to render.

`rect` contains observed `x`, `y`, `width`, and `height` in CSS pixels, preserving
fractional values. `rect_observed` distinguishes a measured zero-sized element
from missing geometry (`rect: null`). `computed_style` contains only fixed
presentation fields: `font_size`, `font_family`, `line_height`, `padding`, and
`border_radius`; it is null when computed styles are unavailable. These fields
allow panel size and typography comparisons without screenshots. No arbitrary
style names, HTML, form values, credential fields, or scripts are accepted.
Visibility and the panel's open class remain separate from its measured box.

`action: "scroll"` supports `#agentMessages`, `#agentHistoryList`,
`#agentSettings`, and `.main-content`, which own their scrollbars. The history
section and provider settings container are not scroll targets themselves.
Arguments are `selector` and `position: "top" | "bottom"`, or
`position: "offset"` with integer `offset` from 0 through 10485760 pixels.
The target is clamped to current content geometry. The result reports before/
after scroll metrics, `programmatic: true`, and `scroll_event_dispatched`.
The normal scroll event lets existing listeners observe the new position;
it is not evidence of a physical mouse gesture.

`action: "click"` accepts only `selector` and dispatches the control's existing
handler. Its exact allowed controls are:

| Selector | Action |
| --- | --- |
| `#agent-fab` | Open conversation panel |
| `#agent-close` | Close conversation panel |
| `#agent-history-toggle` | Toggle conversation history |
| `#agent-gear` | Toggle conversation provider settings |
| `.nav-item[data-section="settings"]` | Open general platform settings |

The result reports `programmatic: true` and immediate before/after
`target_visible`, `panel_open`, `aria_expanded`, and `settings_active` readouts.
Asynchronous rendering can finish later; query the relevant controls separately.
These actions do not open or reload a mini-app.

Sending, stopping or creating a conversation uses the conversation API, not
shell clicks. Provider/model selection and native inference commands are also
outside this click vocabulary. Smart Memory selectors remain retired. Other
selectors and shell actions such as typing or application lifecycle changes
are rejected. Mini-app DOM actions continue to use their existing module-scoped
contract, with the same FIFO, window-generation ownership and uncertain-action
handling as before.

## Pinning an observation to its window

New callers may include `expected_window` on either a shell or module action:

```json
{
  "action_id": "<persisted caller action ID>",
  "window_id": "<observed window ID>",
  "expected_window": {"generation_epoch": "<observed epoch>", "generation": 1},
  "module": "counter",
  "action": "click",
  "args": {"selector": "#increment"}
}
```

Copy both fields from the same `/api/v1/debug/ui/windows` observation. The generation
above is an example, not a constant. Admission compares them under the existing
broker lock before changing its sequence, history or queue. A changed tuple is
HTTP409; an incomplete or malformed object is HTTP400. Omitted/null keeps the
previous behavior for established clients. Positive uint64 generations decode
exactly; fractional, negative, string and overflow values are rejected.

Preserve the expectation together with `action_id`. Looking up that ID with
GET remains the preferred reconciliation after a lost response. An identical
POST can also return its original receipt after reconnect, without dispatching
again. Reusing the ID with a successor generation is a conflict, not a retry.
This option does not change DOM deadlines or permit replay of uncertain clicks.
