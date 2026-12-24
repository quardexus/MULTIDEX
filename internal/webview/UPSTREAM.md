# Pinned webview wrapper

This package is an app-owned copy of `github.com/webview/webview_go` at commit
`6173450d4dd61511002d897d55e4d0b6e75aeb96` (2024-08-31). It contains
`webview/webview` core commit `fb6b17d826041411e6346cd9a785a5ceba7987c4`
and Microsoft WebView2 SDK `1.0.1150.38`. The applicable upstream license files
are retained in this directory and under `libs/`.
Generated source whitespace is normalized for repository hygiene; declarations
and license text are unchanged.

The Go wrapper and `webview/webview` core use the MIT licenses retained at
`LICENSE` and `libs/webview/LICENSE`. The Microsoft WebView2 SDK redistribution
license is retained separately at `libs/mswebview2/LICENSE`; its binary notice
is also reproduced in the published Multidex release notes.

Vendored native headers are declared as compile-time inputs through a blank
`go:embed` variable in `native_headers.go`. The Go build cache otherwise does
not track included headers outside the package directory, so it can reuse old
C/C++ objects after a pinned header changes. This adds no runtime API or header
lookup; keep both header-directory patterns aligned with the vendored includes.

Multidex adds explicit creation options through `NewWithOptions`, whose Windows
`UserDataFolder` is passed directly to `CreateCoreWebView2EnvironmentWithOptions`.
The upstream wrapper otherwise derives the folder from the executable basename;
that couples the management GUI and hidden WaveCut engine to the same browser
and GPU process collection and also changes the cache root when an executable is
renamed. Keep this delta explicit when updating the pinned upstream source.

Bound functions answer the top frame only. WebView2 delivers messages of other
frames elsewhere, but WebKit shows the message handler to every frame of the
page, and installed modules are such frames. The Cocoa handler therefore checks
`frameInfo.isMainFrame` and that the message is a string. WebKitGTK does not name
the sending frame, so its start script, which runs in the top frame only, puts
a random key of the window before every message. `on_message` also accepts only
decimal ids, because `resolve` writes the id into script. Keep all three when
updating the pinned upstream source. The Windows handler ignores messages that
are not strings.

Destroying a Windows window runs what is still in its queue, for example the
answer to the call that asked to quit. The browser is released by then, so the
Windows engine ignores script and navigation from that point on.

The existing Windows `PermissionRequested` callback also records permission
kind, user initiation and a sanitized origin through the host log. An explicit
native browser click can arm one download permission request for its exact
window and installed module origin, for at most five seconds from that action.
The optional Args3 declaration comes from Microsoft.Web.WebView2 1.0.1661.34;
it must successfully disable profile persistence before ALLOW. Unsupported
runtimes retain their previous behavior. This does not guarantee one downloaded
file, change paths, or change the upstream clipboard-read rule.

The app-owned `download_diagnostics.cc` observer uses the existing native
controller accessor and the bundled SDK's DownloadStarting/StateChanged
interfaces. Diagnostic capture is bounded and disabled with the debug listener;
Destroy detaches its COM subscriptions before releasing the native window.
It observes final paths and states without changing download policy or paths.

The owned Win32 window forwards `WM_SIZE` minimize/restore transitions to the
WebView2 controller's `IsVisible` property. Minimize preserves the last viewport
bounds; restore (including a return to maximized) updates widget/controller
bounds and notifies parent position before showing the retained page. Normal
resizing does not toggle visibility. Initialization checks `IsIconic`, not
`IsWindowVisible`, so a deliberately hidden engine host keeps its existing
behavior. This is a tentative mitigation for the intermittent black iframe
observed after restoring the desktop window; it does not reload or navigate
pages, switch application tabs, or explicitly suspend the browser. External
host windows remain responsible for their own message/visibility lifecycle.
Keep this delta when updating the pinned wrapper. It follows Microsoft's
[WebView2 controller visibility guidance](https://learn.microsoft.com/en-us/microsoft-edge/webview2/reference/win32/icorewebview2controller#put_isvisible).

For mixed-DPI multi-monitor resizing on Windows, the owned Win32 window lets
`DefWindowProcW` handle `WM_GETDPISCALEDSIZE` under Per-Monitor V2 instead of
returning an unframed client size, applies the system-suggested anchor-preserving
`RECT` in `WM_DPICHANGED` (updating `m_dpi` before `SetWindowPos` and guarding
against re-entrant `WM_DPICHANGED`), refreshes widget/controller bounds, and
forwards `WM_MOVE` to `NotifyParentWindowPositionChanged()`. Keep this delta
when updating the pinned wrapper.

The desktop tray bridge adds an optional user-close handler to the existing
owned-window delegates. `Terminate` and `Destroy` bypass that policy; Win32
termination posts `WM_QUIT` to the owning thread. `ConfigureTray`,
`SetTrayLabels`, `RestoreWindow` and `RemoveTray` run on that UI thread. Destroy
detaches the tray and releases its Go callbacks before freeing the webview.
Close-to-tray preserves the document and host runtime. If there is no usable
tray, it minimizes into the taskbar/Dock instead of hiding an inaccessible
window. Removing the tray during teardown does not flash the window back open.

Windows uses `Shell_NotifyIconW` with the executable's existing window icon.
A hidden top-level callback window receives `TaskbarCreated`; it reinstalls the
icon after Explorer restarts. Lost registration restores a hidden main window.
The status menu and activation restore the same retained WebView2 document;
Quit invokes the host's explicit shutdown path. See Microsoft's
[notification-area lifecycle](https://learn.microsoft.com/en-us/windows/win32/shell/notification-area).

The Cocoa engine owns its `WKUIDelegate` with a retained member because
`WKWebView.UIDelegate` is weak. This keeps the existing file-upload panel
callback alive after the setup autorelease pool drains. Destruction detaches
the delegate from a live webview before releasing the view and the owned
delegate. Keep this lifetime fix when updating the pinned core; it does not
change the upstream versions, file-picker policy or script-message handler.

The Cocoa UI delegate also implements JavaScript alert, confirm and prompt
with native sheets attached to a visible parent window. Hidden, closing or
unavailable owners and concurrent dialog requests complete with cancellation.
Copied WebKit completion blocks are resolved exactly once; teardown moves the
active dialog out before invoking callbacks, and shared lifetime state prevents
reentrant callbacks or queued window-close work from using a destroyed engine.
Prompt cancellation remains distinct from an accepted empty string, and text
stays UTF-8. Keep these local delegate and teardown changes when updating the
pinned core.

Native Cocoa unit regressions exercise retention and completion/teardown state
without displaying sheets. They do not replace live validation of picker
actions, dialog buttons, focus or appearance.

The desktop host explicitly installs a native application/Edit main menu after
its graceful application-Quit callback is registered. If AppKit already supplied
a main menu, the bridge retains that menu and appends only an owned Edit submenu.
It preserves existing items, labels, targets, actions and order; any existing edit
action or standard edit shortcut blocks augmentation instead of taking over that
command. No Quit/Application item is added to an existing menu. Hidden workers,
external windows and foreign application delegates remain excluded. Edit actions
use nil-target responder selectors and standard Command key equivalents;
validation remains AppKit's responsibility. Teardown removes only the appended
item from the retained original menu, before clearing the Quit handler, and does
not change a foreign replacement menu. The original full-menu path remains for
an initially nil main menu. This local opt-in bridge and its Cocoa eligibility
check must survive upstream updates. Native fixtures cover the actual initial
AppKit menu without clearing it, an Application-only menu, conflicts, detached
items and replacement ownership, plus deferred termination without visible
windows. A prohibited raw helper can have a nil initial menu; its receipt states
that explicitly. Installed keyboard focus and text editing still require live
acceptance.

Cocoa uses `NSStatusItem` and a native menu, leaving the pinned window and
application delegates in place. The added Dock reopen callback restores the
window; application Quit and status-menu Quit share host shutdown. AppKit's
system Quit/logout returns `NSTerminateLater`, then delivers a copied callback
explicitly in `NSModalPanelRunLoopMode`. The host drains its services and updates
without destroying the active native `Run` stack, and only then calls
`AcknowledgeApplicationTermination` to reply YES. The deferred reply state is
independent of the window; stale callbacks after tray removal do nothing. This
avoids both cancelling system logout and waiting for an outer run loop that
cannot return before the acknowledgment. Ordinary status-menu Quit still stops
`Run` and destroys the window afterward. See Apple's
[deferred termination contract](https://developer.apple.com/documentation/appkit/nsapplication/terminatereply/terminatelater).
The embedded
32px mark is copied from `internal/web/webapp/assets/icon-32.png`; keep it in sync
when updating the application icon.

GTK first tries the installed `libayatana-appindicator3.so.1` or
`libappindicator3.so.1` through `dlopen`, with no new build dependency. Its
`connection-changed` callback reports a successfully registered modern indicator.
The optional library remains loaded because its registered GTypes retain code
pointers. The fallback uses GTK3's existing `GtkStatusIcon`; availability is
checked using `is_embedded` on every close, never inferred from object creation.
The first check may be false before the GTK event loop connects to a panel, so
that result does not uninstall the tray. A lost panel restores a hidden window.
See [GTK's availability requirement](https://docs.gtk.org/gtk3/class.StatusIcon.html)
and [Ayatana's public signal contract](https://github.com/AyatanaIndicators/libayatana-appindicator/blob/main/src/app-indicator.h).
GNOME/Wayland without an indicator extension takes the taskbar/Dock minimization
fallback; it does not silently keep an unreachable hidden window alive.

The same-process module-window host keys Go Bind closures by native view and
JavaScript name. Unbind and Destroy release only that view's callbacks; identical
names in another live view continue working. The owned child-close interception
in `module_windows.h` defers destruction through the main view's dispatcher;
it never posts thread-wide WM_QUIT. Windows tear-off checks physical cursor
release outside the whole HWND rectangle, including non-client chrome, instead
of mixing CSS pixels with OS DPI coordinates. Other OS hosts do not advertise
native tear-off until their native interaction path is validated.

Runtime WebView availability (`webview.Available` / `CgoWebViewAvailable`)
probes WebView2 on Windows, `DISPLAY`/`WAYLAND_DISPLAY` + `gtk_init_check` on
Linux, and `WKWebView` + `CGSessionCopyCurrentDictionary` (via `dlsym`) on
macOS before window creation so the desktop host can fall back cleanly to the
system default browser when native WebView is unavailable. `webview.h` guards
`deplete_run_loop_event_queue` in `~win32_edge_engine` (requires a live
`m_message_window` and stops on `GetMessageW <= 0`) and `~gtk_webkit_engine`
(requires `m_gtk_initialized`, plus a null guard around `webkit_web_view_new`),
and `CgoWebViewCreateWithUserDataFolder` requires both a non-null window and
widget on Unix so failed creation returns `nil` without hanging or crashing.
