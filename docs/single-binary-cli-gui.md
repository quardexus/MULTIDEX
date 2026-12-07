# Unified GUI, Console, and Server Binary

Multidex ships a single executable (`multidex-app.exe` on Windows, `multidex-app` on macOS/Linux) supporting four runtime modes:

- no flags — native desktop GUI window;
- `--console` / `--tui` — interactive pseudographic console in the current terminal;
- `--server` — foreground HTTP server using standard `stdin`/`stdout`/`stderr`;
- `--daemon` / `-d` — detached background server process.

## Window Close Behavior and Background Operation

Closing the desktop window hides it to the system tray by default (`close_to_tray: true` in `GET/PUT /api/v1/settings`). The host process, scheduled tasks, running agents, and installed modules continue running in the background.

- The tray menu provides **Open** and **Exit** (localized to the active UI language without recreating the tray icon).
- Re-launching the same installation restores the existing window over a local activation channel without starting a second runtime or requiring the debug port.
- On macOS, the window can also be restored from the Dock.
- If no usable system tray is available (for example, a Linux desktop without AppIndicator/Ayatana or a connected GTK status icon), closing the window minimizes it to the taskbar/Dock instead of leaving an unreachable hidden process. If a tray panel disconnects later, a hidden window is automatically restored.
- Setting `close_to_tray` to `false` restores exit-on-close immediately and persists across restarts (including single-app builds).
- Explicit exit from the tray menu, `nativeQuit`, OS signals, debug shutdown, and self-update installation bypass close-to-tray and terminate the host cleanly. Console, server, daemon, and hidden built-in engine windows keep their own lifecycles.

## Why the Windows PE Remains a Console Subsystem

Windows shells (`cmd.exe`, PowerShell) only wait synchronously for `IMAGE_SUBSYSTEM_WINDOWS_CUI` executables. Building `multidex-app.exe` with subsystem `3` (without `-H=windowsgui`) ensures:

```cmd
multidex-app.exe --console
```

renders synchronously in the caller's terminal instead of immediately returning a shell prompt, and `--server` preserves piped/redirected `stdin`/`stdout`/`stderr` without reopening `CONIN$`/`CONOUT$`.

## Why Desktop GUI Launches Do Not Flash a Console Window

The Windows executable embeds an official Windows application manifest:

```xml
<consoleAllocationPolicy xmlns="http://schemas.microsoft.com/SMI/2024/WindowsSettings">detached</consoleAllocationPolicy>
```

- **Windows 11 24H2 (build 26100) / Windows Server 2025+**: honors the policy natively together with the CUI subsystem — terminal invocations wait synchronously while Explorer/shortcut launches do not allocate a console window.
- **Earlier Windows versions**: an early startup fallback inspects `GetConsoleProcessList` and hides/detaches (`FreeConsole`) **only** when Multidex is the sole client of a freshly allocated private console. A parent `cmd.exe` or PowerShell console is never hidden or detached.

## Build Resource Contract

`scripts/build-app.js` stamps Windows COFF resources before linking and verifies the resulting executable afterwards:

- PE subsystem equals `3` (CUI);
- icon and icon-group resources are embedded;
- version info resource has `OriginalFilename=multidex-app.exe` and matches the build version;
- embedded manifest includes `consoleAllocationPolicy=detached`.

## Cross-Platform Notes

Linux and macOS share the same Go entry point (`cmd/app`) and mode flags without Windows console policy handling. Because the desktop GUI embeds native WebView bindings via CGO (WebView2 on Windows, Cocoa/WebKit on macOS, GTK3/WebKitGTK 4.1 on Linux), production binaries must be compiled natively on each target OS (see [building.md](building.md)).
