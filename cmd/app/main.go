// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Command app is the Multidex desktop application: it starts the embedded HTTP
// server and opens a native webview window onto the management UI (or, in
// single-app builds, directly onto the wrapped module).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/api"
	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/consoleui"
	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/enginewindow"
	"github.com/quardexus/multidex/internal/hostlog"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/selfupdate"
	"github.com/quardexus/multidex/internal/web"
	webview "github.com/quardexus/multidex/internal/webview"
	"gopkg.in/yaml.v3"
)

// ── Main ─────────────────────────────────────────────────────────────────────

// Only Windows supplies the session transport probe.
var desktopRDP func() bool

func main() {
	os.Exit(run())
}

func run() int {
	startupArgs := append([]string(nil), os.Args[1:]...)
	earlyMode, _, earlyModeErr := extractHostMode(os.Args[1:])
	if earlyModeErr != nil {
		fmt.Fprintln(os.Stderr, "Multidex:", earlyModeErr)
		return 2
	}
	prepareProcessConsole(terminalHostMode(earlyMode))
	if handled, exitCode := runUpdateHelperIfRequested(); handled {
		return exitCode
	}
	// Dedicated built-in AI engine window: a webview subprocess hosting the
	// WebGPU engine relay page (see internal/inference/builtinhost.go). Hidden by
	// default via STARTUPINFO on Windows and native creation options on Unix;
	// MULTIDEX_ENGINE_WINDOW=visible shows it for debugging.
	if engineURL, engineProfile, handled, err := engineprofile.ParseHostArgs(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "Multidex:", err)
			return 2
		}
		if err := prepareEngineHostPortableRuntime(engineProfile); err != nil {
			fmt.Fprintln(os.Stderr, "Multidex: prepare built-in engine portable runtime:", err)
			return 2
		}
		engineURL = engineprofile.PageURL(engineURL, os.Getenv(engineprofile.BootEnv))
		_ = os.Unsetenv(engineprofile.BootEnv)
		enginewindow.Run(engineURL, "Multidex — Built-in AI", engineProfile, true)
		return 0
	}
	mode, remainingArgs, modeErr := extractHostMode(os.Args[1:])
	if modeErr != nil {
		fmt.Fprintln(os.Stderr, "Multidex:", modeErr)
		return 2
	}
	authOptions, remainingArgs, authErr := extractHostAuthOptions(remainingArgs)
	if authErr != nil {
		fmt.Fprintln(os.Stderr, "Multidex:", authErr)
		return 2
	}
	// Preserve canonical host flags (--server/--console/--daemon-child,
	// --auth-test/--auth-url) separately from os.Args before stripping them
	// from module arguments so self-update restarts keep the exact host config.
	setHostRestartArgs(buildHostRestartArgs(mode, authOptions, remainingArgs))
	os.Args = append([]string{os.Args[0]}, remainingArgs...)
	consoleMode := mode == hostConsole
	serverMode := mode == hostServer || mode == hostDaemonChild
	if consoleMode {
		consoleui.EnableModuleEnvironment()
	}
	// This binary handles the flag above, so it may spawn the engine window;
	// the headless server must not (it would just start another server). On
	// Windows that child additionally refuses to start outside the isolated
	// engine WebView2 profile, which only the desktop host exports, so the
	// terminal and headless modes there must not advertise a spawn that always
	// fails — and fails only after the engine relay port was reserved.
	if (!consoleMode && !serverMode) || runtime.GOOS != "windows" {
		inference.EnableEngineWindowSpawner()
	}

	executablePath, err := os.Executable()
	if err != nil {
		// The portable contract is tied to the actual executable directory.
		// Falling back to an inherited CWD would create a second multistor tree
		// outside the installation and make update/rollback state ambiguous.
		fmt.Fprintln(os.Stderr, "Multidex: resolve executable path:", err)
		return 1
	}
	hostLocation, err := resolveHostRuntimeLocation(executablePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: resolve installation storage:", err)
		return 1
	}
	if err := preparePackagedInstallation(hostLocation); err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: prepare packaged storage:", err)
		return 1
	}
	installationDirectory := hostLocation.Installation
	// Raw executables retain portable storage. Installed .app/deb packages use
	// one private user directory, independent of bundle location or caller CWD.
	if err := os.Chdir(installationDirectory); err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: enter installation root:", err)
		return 1
	}
	portableRuntime, err := resolvePortableRuntimeLayout(installationDirectory)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: resolve portable runtime:", err)
		return 1
	}
	if err := preparePortableRuntime(portableRuntime); err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: prepare portable runtime:", err)
		return 1
	}
	if mode == hostDaemon {
		daemonArgs := append(authOptions.forwardCLIArgs(), remainingArgs...)
		pid, logPath, err := startDetachedDaemon(daemonArgs)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Multidex:", err)
			return 1
		}
		fmt.Printf("Multidex daemon started (PID %d). Log: %s\n", pid, logPath)
		return 0
	}
	// Capture the one-shot health hand-off synchronously. Cleanup and health
	// reporting must agree on the same value; letting a cleanup goroutine read
	// the environment after signalUpdateHealthy unset it could misclassify an
	// update child as a normal launch and delete its rollback backup on POSIX.
	updateHealthPath := os.Getenv(selfupdate.HealthEnv)
	// A replacement listener is not final success: its native watchdog can
	// still roll back until the accepted marker reaches the cleanup hook.
	var updateAccepted atomic.Bool
	updateAccepted.Store(updateHealthPath == "")
	maintenance := newStartupMaintenance(updateHealthPath == "")
	_ = os.Unsetenv(selfupdate.HealthEnv)
	restartGateBypass := consumeHostRestartGateBypass()
	updateHTTPPort, err := consumeUpdateHTTPPort(restartGateBypass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Multidex:", err)
		return 1
	}

	// Logs live under the private runtime boundary: they travel with the
	// installation without inheriting a shared install folder's broad ACL.
	var hostLog *hostlog.Writer
	if f, err := hostlog.Open(filepath.Join(portableRuntime.Logs, "multidex-app.log")); err == nil {
		hostLog = f
		// api.DebugLogWriter mirrors host logs into RAM only while the
		// diagnostic debug port is open; otherwise it discards every write.
		if serverMode && mode != hostDaemonChild {
			log.SetOutput(io.MultiWriter(f, os.Stdout, api.DebugLogWriter()))
		} else {
			log.SetOutput(io.MultiWriter(f, api.DebugLogWriter()))
		}
		defer f.Close()
	}
	var hostInstance *hostFileLock
	releaseHostInstance := func() {
		if hostInstance == nil {
			return
		}
		if err := hostInstance.Close(); err != nil {
			log.Printf("Host instance lock release failed: %v", err)
		}
		hostInstance = nil
	}
	if hostModeOwnsInstallation(mode) {
		logHostStartup("attempt", mode, installationDirectory, executablePath, startupArgs, restartGateBypass)
		var err error
		var activated bool
		if mode == hostGUI {
			hostInstance, activated, err = acquireOrActivateGUIHost(
				func() (*hostFileLock, error) { return acquireHostInstance(installationDirectory, restartGateBypass) },
				func() error { return requestDesktopActivation(portableRuntime.Locks) },
				30*time.Second,
				200*time.Millisecond,
			)
			if activated {
				return 0
			}
		} else {
			hostInstance, err = acquireHostInstance(installationDirectory, restartGateBypass)
		}
		if err != nil {
			logHostStartup("rejected", mode, installationDirectory, executablePath, startupArgs, restartGateBypass)
			if errors.Is(err, errHostAlreadyRunning) || errors.Is(err, errHostRestartInProgress) {
				log.Printf("Host startup rejected: %v", err)
				if consoleMode || serverMode {
					fmt.Fprintln(os.Stderr, "Multidex:", err)
				}
				return 0
			}
			log.Printf("Host startup failed: %v", err)
			fmt.Fprintln(os.Stderr, "Multidex:", err)
			return 1
		}
		logHostStartup("admitted", mode, installationDirectory, executablePath, startupArgs, restartGateBypass)
		// A second instance writes here until it is rejected; only the owner
		// of the installation may rename the log.
		hostLog.EnableRotation()
		defer releaseHostInstance()
	}
	// Recheck the private roots of transcripts, browser profiles and runtime
	// files now that this process owns the installation. Only the roots are
	// read; new files inherit their boundary. Existing files are checked once
	// per policy version by runPrivateStateRepair behind the startup gate, so
	// no launch, and no rejected second instance, walks the data on the way
	// to the window.
	if err := hardenPortablePrivateState(portableRuntime); err != nil {
		log.Printf("Portable private-state protection failed: %v", err)
		fmt.Fprintln(os.Stderr, "Multidex: protect portable private state:", err)
		return 1
	}
	legacyMigrationAuthority, err := preparePortableLegacyMigrationAuthority(
		portableRuntime,
		executablePath,
		updateHealthPath,
	)
	if err != nil {
		log.Printf("Portable legacy-migration authority failed: %v", err)
		fmt.Fprintln(os.Stderr, "Multidex: prepare portable state migration:", err)
		return 1
	}
	legacySecurityRoot, err := securematerial.LegacyDefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: locate previous protected storage:", err)
		return 1
	}
	if err := securematerial.ImportLegacyStore(
		legacySecurityRoot,
		portableRuntime.Security,
		installationDirectory,
		legacyMigrationAuthority.LegacySourcesAuthoritative(),
	); err != nil {
		fmt.Fprintln(os.Stderr, "Multidex: import previous protected storage:", err)
		return 1
	}
	desktopWebView2UserDataFolder := ""
	desktopWebView2Roles := webView2UDFRoles{}
	if !consoleMode && !serverMode {
		roles, err := configureDesktopWebView2UDFRoles(legacyMigrationAuthority.LegacySourcesAuthoritative())
		if err != nil {
			// Falling back to WebView2's default would create profile and model-cache
			// files in AppData, violating the portable multistor contract.
			log.Printf("Portable WebView2 profile setup failed: %v", err)
			message := fmt.Sprintf("Multidex cannot prepare its portable browser data inside multistor:\n\n%v", err)
			fmt.Fprintln(os.Stderr, message)
			showDesktopStartupError(message)
			return 1
		} else if roles.Configured {
			desktopWebView2Roles = roles
			desktopWebView2UserDataFolder = roles.GUIFolder
			if roles.MarkerWarning != "" {
				log.Printf("WebView2 UDF role selection completed with a bounded migration warning")
			}
			log.Printf(
				"WebView2 UDF roles isolated (engine=%s gui=%s)",
				roles.EngineFingerprint,
				roles.GUIFingerprint,
			)
			protectDesktopWebView2Profiles(portableRuntime, roles)
		}
	}

	hostCtx, hostCancel := consoleui.NotifyContext(context.Background())
	defer hostCancel()
	var consoleStartup *consoleui.Startup
	if consoleMode {
		consoleStartup = consoleui.Begin(consoleui.Options{
			Title: "Multidex", AltScreen: true, Context: hostCtx,
		})
		consoleStartup.Report("Loading Multidex configuration")
	}
	failConsoleStartup := func(err error) bool {
		if consoleStartup == nil {
			return false
		}
		_ = consoleStartup.Fail(err)
		log.Printf("Console startup failed: %v", err)
		return true
	}

	// Sweep leftovers of finished or interrupted updates (stale staged
	// downloads, health markers, the previous version's ".old" image).
	if exe, err := os.Executable(); err == nil && hostLocation.PackageType == "" {
		cleanupCompletedUpdateHelper(exe)
		go selfupdate.CleanupArtifactsWithAcceptedHook(exe, updateHealthPath, func() error {
			updateAccepted.Store(true)
			if err := legacyMigrationAuthority.MarkAcceptedUpdateAdopted(); err != nil {
				return err
			}
			maintenance.accept()
			return nil
		})
	} else if err == nil && hostLocation.PackageType == "app" && updateHealthPath != "" {
		go func() {
			if err := selfupdate.CompleteAcceptedBundleUpdate(exe, updateHealthPath, func() error {
				if err := legacyMigrationAuthority.MarkAcceptedUpdateAdopted(); err != nil {
					return err
				}
				updateAccepted.Store(true)
				maintenance.accept()
				return nil
			}); err != nil {
				log.Printf("Application bundle update acceptance failed: %v", err)
			}
		}()
	}

	// singleAppCommandIsBinary is true once the command has been rewritten to a
	// single extracted binary path (which may contain spaces and therefore must
	// be emitted as one argv element, never split on whitespace).
	singleAppCommandIsBinary := false
	singleAppStorageDir := ""
	if isSingleAppMode() {
		singleAppStorageDir = filepath.Join(portableRuntime.Root, "apps", singleAppStorageDirectoryName(singleApp))
		if err := os.MkdirAll(singleAppStorageDir, 0755); err != nil {
			startupErr := fmt.Errorf("create single-app storage: %w", err)
			if failConsoleStartup(startupErr) {
				return 1
			}
			log.Printf("Failed to create single-app storage: %v", err)
			return 1
		}
		// A wrapped app must never fall back to the executable directory. Keeping
		// its CWD here also makes relative module state portable with multistor.
		singleAppWorkdir = singleAppStorageDir
	}

	// Extract embedded module binary if present (single-app mode with -tags single).
	if isSingleAppMode() && len(embeddedModule) > 0 && singleAppBin != "" {
		binPath := filepath.Join(singleAppStorageDir, singleAppBin)
		// Always re-extract: compare by size AND content hash to catch same-size rebuilds.
		needExtract := true
		if info, err := os.Stat(binPath); err == nil && info.Size() == int64(len(embeddedModule)) {
			if existing, err := os.ReadFile(binPath); err == nil {
				h1 := sha256.Sum256(existing)
				h2 := sha256.Sum256(embeddedModule)
				needExtract = h1 != h2
			}
		}
		if needExtract {
			log.Printf("Extracting embedded module to %s (%d bytes)", binPath, len(embeddedModule))
			// Retry: old server process may still be releasing the file lock
			var extractErr error
			for i := 0; i < 10; i++ {
				if extractErr = os.WriteFile(binPath, embeddedModule, 0755); extractErr == nil {
					break
				}
				log.Printf("Extract attempt %d failed: %v, retrying...", i+1, extractErr)
				time.Sleep(500 * time.Millisecond)
			}
			if extractErr != nil {
				log.Printf("Warning: failed to extract module binary after retries: %v", extractErr)
			}
		}
		// Rewrite command/workdir to point to extracted binary.
		singleAppCommand = binPath
		singleAppCommandIsBinary = true
	}

	var cfg *config.Config
	if isSingleAppMode() {
		// Build the module command as a list of argv elements. The dexus config
		// understands a YAML sequence for `command`, so emitting a list keeps a
		// binary path with spaces (e.g. C:\Program Files\...) as ONE argument
		// instead of being split on whitespace.
		var commandParts []string
		if singleAppCommandIsBinary {
			// Single extracted binary: the whole path is one element.
			commandParts = []string{singleAppCommand}
		} else {
			// A shell-style command string (e.g. "php -S 0.0.0.0:${PORT} index.php"):
			// split into separate argv elements on whitespace.
			commandParts = strings.Fields(singleAppCommand)
		}
		// Forward CLI args to the module command (e.g. --port, --db-type, etc.)
		// as separate list elements so each is preserved verbatim.
		if len(os.Args) > 1 {
			commandParts = append(commandParts, os.Args[1:]...)
		}

		// Single-app: write a temporary dexus.yml with the baked-in module.
		cfg, err = newPortableDefaultConfig(portableRuntime)
		if err != nil {
			if failConsoleStartup(fmt.Errorf("prepare protected single-app configuration: %w", err)) {
				return 1
			}
			log.Printf("Failed to prepare protected single-app configuration: %v", err)
			return 1
		}
		if err := restoreSingleAppDesktopPreferences(cfg); err != nil {
			log.Printf("Could not restore single-app desktop preferences; using defaults: %v", err)
		}
		tmpYml := buildSingleAppYAML(
			singleApp,
			commandParts,
			singleAppWorkdir,
			portableRuntime.Root,
			filepath.Join(singleAppStorageDir, mediaManagerDB),
		)
		tmpFile, err := os.CreateTemp(portableRuntime.Temp, "dexus-single-*.yml")
		if err != nil {
			if failConsoleStartup(fmt.Errorf("create temporary Dexus config: %w", err)) {
				return 1
			}
			log.Fatalf("Failed to create temp dexus config: %v", err)
		}
		if _, err := tmpFile.WriteString(tmpYml); err != nil {
			tmpFile.Close()
			os.Remove(tmpFile.Name())
			if failConsoleStartup(fmt.Errorf("write temporary Dexus config: %w", err)) {
				return 1
			}
			log.Fatalf("Failed to write temp dexus config: %v", err)
		}
		if err := tmpFile.Close(); err != nil {
			os.Remove(tmpFile.Name())
			if failConsoleStartup(fmt.Errorf("close temporary Dexus config: %w", err)) {
				return 1
			}
			log.Fatalf("Failed to close temp dexus config: %v", err)
		}
		cfg.DexusConfigPath = tmpFile.Name()
		if singleAppUpdateProduct != "" {
			cfg.UpdateProduct = singleAppUpdateProduct
		}
		if singleAppVersion != "" {
			cfg.Version = singleAppVersion
		}
		defer os.Remove(tmpFile.Name())
	} else {
		var err error
		cfg, err = config.Load()
		if err != nil {
			// Load returns a usable configuration on every failure, and it already
			// carries the protected-store path discovered for this installation.
			// Replacing it with a bare Default() empties that path, so every later
			// Save would land in an executable-adjacent file that Load deliberately
			// ignores — the user's settings would silently stop persisting. When
			// the saved settings could not be read at all, it keeps them unchanged
			// and refuses to save until the reset is confirmed.
			log.Printf("Warning: could not fully load config (%v), using defaults for the rest", err)
			if cfg == nil {
				cfg = config.Default()
			}
		}
		// Full app: shortcut args of the form --<alias>-<flag>[=value] are
		// routed to that app for this run only (see api.applySessionCLIArgs).
		// Single-app builds instead forward all args verbatim (above).
		cfg.SessionCLIArgs = os.Args[1:]
	}
	if err := validateDesktopExposure(cfg); err != nil {
		if failConsoleStartup(err) {
			return 1
		}
		log.Printf("Configuration error: %v", err)
		return 1
	}
	if consoleStartup != nil {
		consoleStartup.Report("Preparing the embedded web interface")
	}

	host := "0.0.0.0"
	if cfg.OnlyLocalhost {
		host = "127.0.0.1"
	}
	var listener net.Listener
	var port int
	if updateHTTPPort != 0 {
		listener, port, err = reserveUpdateHTTPListener(hostCtx, host, updateHTTPPort, updateHTTPPortWait)
	} else {
		// A legacy updater has no proof of the former actual port. Keep its
		// compatibility path explicit; do not infer that port from cfg.Port.
		if updateHealthPath != "" {
			log.Printf("Legacy update handoff has no actual HTTP port; exact-origin recovery is unavailable")
		}
		listener, port, err = reserveConfiguredHTTPListener(hostCtx, host, cfg.Port, cfg.DebugPort)
	}
	if err != nil {
		if failConsoleStartup(err) {
			return 1
		}
		log.Printf("Failed to reserve local Multidex port: %v", err)
		return 1
	}
	// Keep the selected address bound while NewServer scans the portable state.
	// Serve takes ownership below; every earlier return closes it here.
	defer func() {
		if listener != nil {
			_ = listener.Close()
		}
	}()
	if updateHTTPPort != 0 && port != cfg.Port {
		log.Printf("Managed restart retained actual HTTP port %d", port)
	} else if port != cfg.Port {
		log.Printf("Port %d in use, using %d instead", cfg.Port, port)
	}
	cfg.Port = port
	// Use the loopback IP literal, never the "localhost" hostname: on Windows
	// "localhost" can resolve to IPv6 ::1 first, but the server only binds IPv4
	// (127.0.0.1 / 0.0.0.0). Probing the exact bound family also keeps the
	// deliberate 5s-per-probe / 60s-overall readiness budget meaningful.
	url := fmt.Sprintf("http://127.0.0.1:%d", port)

	webFS, err := web.FS()
	if err != nil {
		if failConsoleStartup(fmt.Errorf("load embedded webapp: %w", err)) {
			return 1
		}
		log.Fatalf("Failed to load embedded webapp: %v", err)
	}

	if consoleStartup != nil {
		consoleStartup.Report("Discovering modules and providers")
	}
	var serverOptions []api.ServerOption
	var archiveMaintenanceReady chan struct{}
	if !consoleMode && !serverMode {
		archiveMaintenanceReady = make(chan struct{})
		serverOptions = append(serverOptions, api.WithArchiveMaintenanceReady(archiveMaintenanceReady))
	}
	serverOptions = append(serverOptions, api.WithPreserveLegacySources(
		legacyMigrationAuthority.LegacySourcesAuthoritative(),
	))
	serverOptions = append(serverOptions, api.WithAuthService(authOptions.BaseURL, authOptions.TestMode))
	if gate := newWebView2EngineStartGate(
		desktopWebView2Roles,
		legacyMigrationAuthority.LegacySourcesAuthoritative(),
	); gate != nil {
		serverOptions = append(serverOptions, api.WithBuiltinEngineStartGate(gate))
	}
	srv, err := api.NewServer(cfg, webFS, serverOptions...)
	if err != nil {
		if failConsoleStartup(fmt.Errorf("start server: %w", err)) {
			return 1
		}
		log.Fatalf("Failed to start server: %v", err)
	}

	// The diagnostic debug port is off unless the user set one in settings. It
	// survives a restart (including a self-update restart) because it lives in
	// the persisted config; a bind failure is reported and never fatal.
	srv.SetDebugUpdateAccepted(updateAccepted.Load)
	// Leftovers of earlier runs are removed in the background once the window
	// (or headless readiness) reported in and any update was accepted. The
	// one-time migration of the secrets to the new files comes first: like the
	// cleanup it waits for an accepted update, so a version that is rolled back
	// never converted anything. The one-time
	// permission check of existing private files follows.
	go maintenance.run(hostCtx, func(ctx context.Context) {
		_ = srv.MigrateSecretStorage()
		runStartupDataMaintenance(ctx, portableRuntime.Temp, processStarted, srv)
		runPrivateStateRepair(ctx, portableRuntime)
	})
	// Register host lifecycle before exposing HTTP. In GUI mode WebView
	// construction itself can stall, while a remote browser can already update.
	srv.SetDebugStopper(func() { hostCancel() })
	var desktopExit *desktopShutdown
	if !consoleMode && !serverMode {
		desktopExit = newDesktopShutdown(func() int {
			return finishHostShutdown(srv.Shutdown, srv.ShutdownTimeout(), installationDirectory, releaseHostInstance, srv.StopAcceptingHTTP)
		})
		go desktopExit.watch(hostCtx, desktopExitGrace, func(code int) {
			log.Printf("Desktop did not leave its native loop within %s after shutdown was requested; host cleanup completed, exiting process", desktopExitGrace)
			os.Exit(code)
		})
	}
	runUpdater := func(manifestJSON string, observe func(string, string)) string {
		return runHostUpdater(hostCancel, srv.PublishSelfUpdate, manifestJSON, cfg.UpdateProduct, cfg.Version, observe)
	}
	srv.SetSelfUpdatePackage(hostLocation.PackageType)
	if hostLocation.PackageType == "" || hostLocation.PackageType == "app" || hostLocation.PackageType == "deb" {
		srv.SetSelfUpdater(runUpdater, nativeCancelUpdater)
	} else {
		srv.SetSelfUpdater(nil, nil)
	}
	if cfg.DebugPort != 0 {
		if err := srv.ApplyDebugPort(cfg.DebugPort); err != nil {
			log.Printf("Debug port not opened: %v", err)
		}
	}

	errCh := make(chan error, 1)
	go func(ln net.Listener) {
		errCh <- srv.Serve(ln)
	}(listener)
	listener = nil
	// Antigravity takes seconds to list its models; warm the list now so the
	// first model picker shows it at once. A single-app build shows only its
	// module, never that picker, so it starts no agent CLI for it.
	if !isSingleAppMode() {
		srv.PrefetchAgentModels()
		srv.ProbeDevelopmentEnvironmentsInBackground()
	}
	if consoleStartup != nil {
		consoleStartup.Report("Starting the local Multidex service")
	}

	// Probe the cheap version endpoint: /api/v1/status walks the module list and
	// can be slow right after start (disk scans, antivirus), which used to
	// blow the readiness deadline even though the server was fine.
	//
	// The local 60s probe must allow a new version to
	// become healthy: the same work happens here — engine autostart spawning
	// module executables, which off a network share is tens of seconds — and a
	// shorter deadline made the application kill its own healthy server. A
	// server that genuinely fails still reports through errCh immediately, so
	// nothing waits the full minute for a real failure.
	if err := waitForServer(url+"/api/v1/version", 60*time.Second, errCh); err != nil {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		log.Printf("Server did not become ready: %v — goroutine dump:\n%s", err, buf[:n])
		if failConsoleStartup(fmt.Errorf("server did not become ready: %w", err)) {
			return 1
		}
		log.Fatalf("Server did not become ready: %v", err)
	}
	log.Printf("Multidex App listening on %s", url)

	// In single-app mode: wait for module to be ready, navigate directly to its port.
	navigateURL := url
	windowTitle := cfg.AppName
	if isSingleAppMode() {
		log.Printf("Single-app mode: %s", singleApp)
		// Poll /api/v1/status to find the module's port once it's running.
		moduleDirectURL := ""
		deadline := time.Now().Add(30 * time.Second)
		client := &http.Client{Timeout: 500 * time.Millisecond}
		for time.Now().Before(deadline) {
			resp, err := client.Get(url + "/api/v1/status")
			if err == nil {
				var status struct {
					Modules []struct {
						Name   string `json:"name"`
						Status string `json:"status"`
						Port   int    `json:"port"`
					} `json:"modules"`
				}
				if json.NewDecoder(resp.Body).Decode(&status) == nil {
					for _, m := range status.Modules {
						if m.Name == singleApp && m.Status == "running" && m.Port > 0 {
							moduleDirectURL = fmt.Sprintf("http://127.0.0.1:%d", m.Port)
							break
						}
					}
				}
				resp.Body.Close()
				if moduleDirectURL != "" {
					break
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		if moduleDirectURL != "" {
			navigateURL = moduleDirectURL
			log.Printf("Module port found: %s", navigateURL)
		} else {
			log.Printf("Warning: module %s not ready, falling back to proxy", singleApp)
			navigateURL = url + "/v1/" + singleApp + "/"
		}
		windowTitle = singleAppTitle
		if windowTitle == "" {
			windowTitle = moduleDisplayTitle(singleApp)
		}
	}

	if consoleMode {
		if updateHealthPath == "" {
			if err := legacyMigrationAuthority.MarkDirectLaunchAdopted(); err != nil {
				log.Printf("Portable migration adoption failed: %v", err)
				return 1
			}
		}
		if err := signalHeadlessUpdateReady(hostCtx, updateHealthPath, cfg.Version); err != nil {
			log.Printf("Console update readiness failed: %v", err)
			hostCancel()
			_ = finishHostShutdown(srv.Shutdown, srv.ShutdownTimeout(), installationDirectory, releaseHostInstance, srv.StopAcceptingHTTP)
			return 1
		}
		maintenance.ready()
		exitCode := 0
		if err := consoleStartup.Complete(consoleui.LoadedHost{
			Engine: srv.DexusEngine(), Version: cfg.Version, Workspace: srv.ConsoleWorkspace(),
		}); err != nil && hostCtx.Err() == nil {
			log.Printf("Console UI error: %v", err)
			exitCode = 1
		}
		hostCancel()
		log.Println("Shutting down console runtime...")
		if code := finishHostShutdown(srv.Shutdown, srv.ShutdownTimeout(), installationDirectory, releaseHostInstance, srv.StopAcceptingHTTP); code != 0 {
			return code
		}
		return exitCode
	}
	if serverMode {
		if updateHealthPath == "" {
			if err := legacyMigrationAuthority.MarkDirectLaunchAdopted(); err != nil {
				log.Printf("Portable migration adoption failed: %v", err)
				return 1
			}
		}
		log.Printf("Multidex server listening on %s", url)
		if err := signalHeadlessUpdateReady(hostCtx, updateHealthPath, cfg.Version); err != nil {
			log.Printf("Server update readiness failed: %v", err)
			hostCancel()
			_ = finishHostShutdown(srv.Shutdown, srv.ShutdownTimeout(), installationDirectory, releaseHostInstance, srv.StopAcceptingHTTP)
			return 1
		}
		maintenance.ready()
		<-hostCtx.Done()
		log.Println("Shutting down server runtime...")
		return finishHostShutdown(srv.Shutdown, srv.ShutdownTimeout(), installationDirectory, releaseHostInstance, srv.StopAcceptingHTTP)
	}

	log.Println("Desktop window: checking native WebView availability")
	var w webview.WebView
	fallbackReason := ""
	if !webview.Available() {
		fallbackReason = "native WebView runtime or graphical session is not available"
	} else {
		log.Println("Desktop window: initializing native WebView")
		w = webview.NewWithOptions(webview.Options{
			Debug:          false,
			UserDataFolder: desktopWebView2UserDataFolder,
		})
		if w == nil {
			fallbackReason = "native WebView window creation failed"
		}
	}
	if w == nil {
		return runDesktopBrowserFallback(browserFallbackConfig{
			URL:                    url,
			NavigateURL:            navigateURL,
			WindowTitle:            windowTitle,
			Version:                cfg.Version,
			UpdateHealthPath:       updateHealthPath,
			LocksDir:               portableRuntime.Locks,
			Reason:                 fallbackReason,
			HostCtx:                hostCtx,
			HostCancel:             hostCancel,
			ServerErrCh:            errCh,
			DesktopExit:            desktopExit,
			MarkDirectLaunch:       legacyMigrationAuthority.MarkDirectLaunchAdopted,
			SignalUpdateReady:      signalHeadlessUpdateReady,
			ArchiveMaintenanceDone: archiveMaintenanceReady,
			MaintenanceReady:       maintenance.ready,
			DisableBuiltinEngine:   inference.DisableEngineWindowSpawner,
			OpenBrowser:            openURLInDefaultBrowser,
			StartActivation:        startDesktopActivation,
			StartTray:              startBrowserFallbackTray,
		})
	}
	log.Println("Desktop window: native WebView initialized")
	if !isSingleAppMode() {
		if err := webview.EnablePackageDownloads(w, url); err != nil {
			log.Printf("Native package saving unavailable: %v", err)
		}
	}
	if hostCtx.Err() != nil {
		code, _ := desktopExit.complete(w.Destroy)
		return code
	}
	var moduleWindowsClose = func() {}
	if !isSingleAppMode() && runtime.GOOS == "windows" {
		moduleWindowsClose = startModuleWindows(w, srv, url, desktopWebView2UserDataFolder)
	}
	// Terminate stops the message pump. Destroy releases the native window only
	// after every background user of the WebView has been stopped and joined.
	var destroyOnce sync.Once
	destroyWindow := func() {
		destroyOnce.Do(func() {
			moduleWindowsClose()
			webview.RemoveTray(w)
			w.Destroy()
		})
	}

	w.SetTitle(windowTitle)
	w.SetSize(1280, 800, webview.HintNone)
	// The exe resource covers Explorer only; the title bar and taskbar button
	// need the icon attached to the window itself (see windowicon_windows.go).
	setWindowIcon(w.Window())
	trayPolicy := &desktopTrayPolicy{ctx: hostCtx, enabled: srv.CloseToTrayEnabled, cancel: hostCancel, terminate: w.Terminate}
	activation, err := startDesktopActivation(portableRuntime.Locks, func() {
		w.Dispatch(func() {
			if hostCtx.Err() == nil {
				webview.RestoreWindow(w)
			}
		})
	})
	if err != nil {
		log.Printf("Desktop restore channel unavailable: %v", err)
	}
	// Native download receipts exist only while the diagnostic listener is on.
	// Values are copied before leaving the COM callback; the API owns bounded
	// file capture and never accepts filesystem paths from a request.
	srv.SetDebugDownloadControl(func(generation uint64) {
		webview.SetDownloadCapture(w, generation, func(event webview.DownloadEvent) {
			srv.ObserveDebugDownload(event.Generation, event.Window, event.ID, event.State,
				event.Reason, event.Received, event.URI, event.Path)
		})
	})

	if runtime.GOOS == "darwin" {
		_ = w.Bind("nativeSetDesktopMenuLabels", func(labels webview.DesktopMenuLabels) bool {
			labels.Application = windowTitle
			return webview.SetDesktopMenuLabels(w, labels)
		})
	}
	if desktopRDP != nil {
		_ = w.Bind("nativeRemoteDesktop", desktopRDP)
	}
	_ = w.Bind("nativeQuit", trayPolicy.requestQuit)
	_ = w.Bind("nativeSetTrayLabels", func(show, quit string) {
		if show, quit, valid := desktopTrayLabels(show, quit); valid {
			webview.SetTrayLabels(w, show, quit)
		}
	})
	// Bound functions answer the top frame only, on every system: installed
	// modules run in frames (see internal/webview/UPSTREAM.md).
	_ = w.Bind("nativeArmDownloadPermission", func(app, origin string, requestedAtMillis int64) string {
		if !srv.IsInstalledModuleOrigin(app, origin) {
			return ""
		}
		return webview.ArmDownloadPermission(w, origin, requestedAtMillis)
	})
	_ = w.Bind("nativeRevokeDownloadPermission", func(id string) {
		if id != "" {
			webview.RevokeDownloadPermission(w, id)
		}
	})
	if isSingleAppMode() {
		// The page belongs to the embedded module and its private /api/version reports the
		// module release. Self-update replaces this wrapper executable, so expose
		// that separate, read-only identity to the module's update watcher.
		_ = w.Bind("nativeGetUpdateIdentity", func() nativeUpdateIdentity {
			return makeNativeUpdateIdentity(cfg.UpdateProduct, cfg.Version)
		})
	}

	// Native update trigger — validates the manifest synchronously, then
	// downloads in the background; progress reaches the UI as "self_update"
	// SSE events so the window never freezes. After the window closes, Windows
	// delegates replacement to a detached helper; POSIX keeps the old process as
	// the health/rollback watchdog (see applyPendingUpdate).
	_ = w.Bind("nativeRunUpdater", func(manifestJSON string) string {
		return runUpdater(manifestJSON, nil)
	})
	_ = w.Bind("nativeCancelUpdater", nativeCancelUpdater)
	var updateReadyOnce sync.Once
	_ = w.Bind("nativeUpdateReady", func() {
		// A replacement is accepted only after its actual frontend has loaded
		// and executed far enough to call this bridge. A server socket and an
		// empty WebView alone are not proof that the installed release works.
		updateReadyOnce.Do(func() {
			markReady := func() {
				if updateHealthPath == "" {
					if err := legacyMigrationAuthority.MarkDirectLaunchAdopted(); err != nil {
						log.Printf("Portable migration adoption failed: %v", err)
						return
					}
				}
				signalUpdateHealthy(updateHealthPath, cfg.Version)
				close(archiveMaintenanceReady)
				maintenance.ready()
				// Old copy-based WebView2 migrations can leave very large staging
				// directories when the updater terminates a child at its health
				// deadline. Cleanup is intentionally launched only after the exact
				// frontend-ready signal above; disk enumeration and deletion must
				// never delay update acceptance or make the watchdog repeat the
				// failed migration.
				go func() {
					if err := cleanupStaleWebView2ImportDirectories(portableRuntime.WebView); err != nil {
						log.Printf("Stale WebView2 import cleanup failed: %v", err)
					}
				}()
			}
			markReady()
		})
	})

	if isSingleAppMode() {
		// Show a loader page that polls the module and redirects when ready.
		loader := fmt.Sprintf(`data:text/html,<!DOCTYPE html>
<html><head><meta charset="utf-8">
<style>
body{margin:0;height:100vh;display:flex;align-items:center;justify-content:center;
background:%%23030509;color:%%2300f7ff;font-family:sans-serif;flex-direction:column}
.spin{width:40px;height:40px;border:3px solid rgba(0,247,255,.15);
border-top-color:%%2300f7ff;border-radius:50%%;animation:s .8s linear infinite}
@keyframes s{to{transform:rotate(360deg)}}
p{margin-top:18px;font-size:13px;letter-spacing:2px;opacity:.7}
</style></head><body>
<div class="spin"></div><p>LOADING %s...</p>
<script>
(function poll(){
  fetch("%s/").then(function(r){
    if(r.ok) window.location.replace("%s/");
    else setTimeout(poll,500);
  }).catch(function(){setTimeout(poll,500)});
})();
</script></body></html>`, strings.ToUpper(windowTitle), navigateURL, navigateURL)
		w.Navigate(loader)
	} else {
		w.Navigate(navigateURL)
	}
	watcherStop := make(chan struct{})
	var watcherWG sync.WaitGroup
	watcherWG.Add(1)
	go func() {
		defer watcherWG.Done()
		select {
		case err := <-errCh:
			if err != nil {
				log.Printf("Server error: %v", err)
			}
			w.Dispatch(trayPolicy.requestQuit)
		case <-hostCtx.Done():
			w.Dispatch(trayPolicy.requestQuit)
		case <-watcherStop:
			return
		}
	}()
	finishDesktopApplication := func(destroyNative bool) int {
		return desktopExit.completeApplication(func() {
			// Cancel package writes before either deferred AppKit Quit or ordinary
			// shutdown drains the host. Destroy may occur later, or not before ack.
			if !webview.StopPackageDownloads(w) {
				log.Println("Native package save cleanup_unknown: a private stage may remain after shutdown")
			}
			activation.Close()
			// Stop and join every goroutine that can touch the native WebView before
			// Destroy frees its handle. The old ordering (Destroy, then cancel) allowed
			// the signal watcher to call Terminate on freed native memory and could kill
			// the process exactly as an update entered applyPendingUpdate.
			close(watcherStop)
			watcherWG.Wait()
			beginUpdateShutdown()
			if !waitActiveUpdateDownload(15 * time.Second) {
				log.Printf("Update downloader is still stopping; waiting before desktop shutdown")
				waitActiveUpdateDownload(0)
			}
			if destroyNative {
				destroyWindow()
			} else {
				moduleWindowsClose()
				// AppKit is still running its deferred termination event. Keep the
				// active engine alive until acknowledgement lets AppKit exit; only
				// detach its tray and callbacks while host shutdown completes.
				webview.RemoveTray(w)
			}

			hostCancel()
			log.Println("Shutting down...")
		}, webview.AcknowledgeApplicationTermination)
	}
	desktopMenuReady := false
	if available, err := webview.ConfigureTray(w, webview.TrayOptions{
		Tooltip: windowTitle, ShowLabel: "Open", QuitLabel: "Exit",
		ShouldHideOnClose: trayPolicy.shouldHideOnClose, OnQuit: trayPolicy.requestQuit,
		OnApplicationQuit: func() {
			trayPolicy.requestQuit()
			finishDesktopApplication(false)
		},
	}); err != nil {
		log.Printf("Desktop tray unavailable: %v", err)
	} else {
		desktopMenuReady = true // graceful Quit callback is installed even without a visible tray
		if !available {
			log.Println("Desktop tray is not currently available; window close will minimize while background work continues")
		}
	}
	if runtime.GOOS == "darwin" && desktopMenuReady {
		status, err := webview.ConfigureDesktopMenu(w, webview.DefaultDesktopMenuLabels(windowTitle))
		if err != nil {
			log.Printf("Desktop main menu unavailable: %v", err)
		} else {
			log.Printf("Desktop main menu: %s", status)
		}
	}
	w.Run()
	return finishDesktopApplication(true)
}

// validateDesktopExposure validates the configuration before opening a port.
// Anonymous LAN access is an explicit user choice, so it remains enabled while
// the desktop host emits a prominent warning about the missing token.
func validateDesktopExposure(cfg *config.Config) error {
	if err := cfg.ValidateExposure(); err != nil {
		return fmt.Errorf("invalid network settings: %w", err)
	}
	if cfg.ExposureIsUnauthenticated() {
		log.Printf("SECURITY WARNING: only_localhost=false exposes the Multidex API to the local network without MULTIDEX_ADMIN_TOKEN")
	}
	return nil
}

// buildSingleAppYAML renders a dexus.yml for single-app mode. The module
// command is emitted as a YAML sequence (list of argv elements) so that a path
// containing spaces is preserved as a single argument instead of being split on
// whitespace by the dexus process manager. yaml.Marshal handles quoting of each
// element, so the result round-trips cleanly through the dexus config loader.
func buildSingleAppYAML(name string, command []string, workdir, multistorRoot, dbPath string) string {
	type ymlPortRange struct {
		Start int `yaml:"start"`
		End   int `yaml:"end"`
	}
	type ymlServer struct {
		Port              int          `yaml:"port"`
		InternalPortRange ymlPortRange `yaml:"internal_port_range"`
	}
	type ymlModule struct {
		Name      string   `yaml:"name"`
		Command   []string `yaml:"command"`
		WorkDir   string   `yaml:"workdir"`
		Autostart bool     `yaml:"autostart"`
		Frontend  bool     `yaml:"frontend"`
	}
	type ymlLaunchProfile struct {
		Env map[string]string `yaml:"env,omitempty"`
	}
	type ymlConfig struct {
		Server         ymlServer                   `yaml:"server"`
		Modules        []ymlModule                 `yaml:"modules"`
		LaunchProfiles map[string]ymlLaunchProfile `yaml:"launch_profiles,omitempty"`
	}

	doc := ymlConfig{
		Server: ymlServer{
			Port:              33787,
			InternalPortRange: ymlPortRange{Start: 34000, End: 34999},
		},
		Modules: []ymlModule{{
			Name:      name,
			Command:   command,
			WorkDir:   workdir,
			Autostart: true,
			Frontend:  true,
		}},
	}
	if name == "media-manager" {
		doc.LaunchProfiles = map[string]ymlLaunchProfile{
			name: {Env: map[string]string{
				"MULTISTOR_ROOT": filepath.Clean(multistorRoot),
				"DB_PATH":        filepath.Clean(dbPath),
			}},
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		// Should never happen for these plain types; fail loudly if it does.
		log.Fatalf("Failed to marshal single-app dexus config: %v", err)
	}
	return string(out)
}

func singleAppStorageDirectoryName(name string) string {
	var result strings.Builder
	separator := false
	for _, char := range strings.ToLower(strings.TrimSpace(name)) {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			result.WriteRune(char)
			separator = false
			continue
		}
		if result.Len() > 0 && !separator {
			result.WriteByte('-')
			separator = true
		}
	}
	cleaned := strings.Trim(result.String(), "-")
	if cleaned == "" {
		return "single-app"
	}
	return cleaned
}

func reserveHTTPListenerContext(ctx context.Context, host string, start, end int) (net.Listener, int, error) {
	ports := make([]int, 0, max(end-start+1, 1))
	if start == 0 && end == 0 {
		// An ephemeral IPv4 port can still collide with an IPv6-only listener.
		// Retry a bounded number of kernel choices instead of failing startup on
		// that unrelated collision.
		ports = make([]int, 16)
	} else {
		for p := start; p <= end; p++ {
			ports = append(ports, p)
		}
	}
	var lastErr error
	for _, p := range ports {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		network := "tcp"
		if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
			network = "tcp4"
		}
		ln, err := listenHTTP(network, net.JoinHostPort(host, fmt.Sprintf("%d", p)))
		if err == nil {
			tcpAddr, ok := ln.Addr().(*net.TCPAddr)
			if !ok {
				_ = ln.Close()
				return nil, 0, fmt.Errorf("reserved listener has unexpected address %T", ln.Addr())
			}
			if host == "127.0.0.1" {
				// Chromium resolves a-<hash>.localhost independently of the shell's
				// literal 127.0.0.1 URL and may prefer ::1. Own both loopback
				// families so a second local Multidex cannot receive this instance's
				// isolated module navigation and frame capability.
				v6, v6Err := listenHTTP("tcp6", net.JoinHostPort("::1", fmt.Sprintf("%d", tcpAddr.Port)))
				if v6Err != nil {
					_ = ln.Close()
					lastErr = fmt.Errorf("reserve IPv6 loopback port %d: %w", tcpAddr.Port, v6Err)
					continue
				}
				// Reserve both families before creating any TCP probe state. A
				// partial IPv6 collision must not poison a successful IPv4 bind.
				if !listenerRouteUncontended("tcp4", tcpAddr.Port) || !listenerOwnsLoopbackRouteContext(ctx, ln, "tcp4", "127.0.0.1", tcpAddr.Port) {
					_ = v6.Close()
					_ = ln.Close()
					lastErr = fmt.Errorf("IPv4 loopback port %d is shared with another listener", tcpAddr.Port)
					continue
				}
				if !listenerRouteUncontended("tcp6", tcpAddr.Port) || !listenerOwnsLoopbackRouteContext(ctx, v6, "tcp6", "::1", tcpAddr.Port) {
					_ = v6.Close()
					_ = ln.Close()
					lastErr = fmt.Errorf("IPv6 loopback port %d is shared with another listener", tcpAddr.Port)
					continue
				}
				return joinHTTPListeners(ln, v6), tcpAddr.Port, nil
			}
			return ln, tcpAddr.Port, nil
		}
		lastErr = err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if lastErr == nil {
		return nil, 0, fmt.Errorf("invalid port range %d-%d", start, end)
	}
	return nil, 0, fmt.Errorf("no free port found in range %d-%d: %w", start, end, lastErr)
}

// Winsock can permit a specific loopback bind beside an older wildcard bind,
// even when the new socket requests exclusive address use. Binding alone then
// proves nothing: the kernel may still route *.localhost traffic to the older
// process. Probe the exact route while startup owns no HTTP traffic and accept
// the port only when every connection reaches the newly bound listener.
func listenerOwnsLoopbackRouteContext(ctx context.Context, listener net.Listener, network, host string, port int) bool {
	const (
		attempts = 12
		wait     = 750 * time.Millisecond
	)
	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		return false
	}
	seen, stop, acceptDone := make(chan string), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := tcp.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				// The owned dialer sends no bytes and closes first. Waiting for its
				// EOF keeps the server port out of TIME_WAIT under Darwin's exclusive
				// socket policy.
				_ = conn.SetReadDeadline(time.Now().Add(wait))
				var one [1]byte
				n, readErr := conn.Read(one[:])
				if n != 0 || !errors.Is(readErr, io.EOF) {
					// Another client, such as a browser tab reconnecting during an
					// update. It says nothing about the route.
					_ = conn.SetLinger(0)
					_ = conn.Close()
					return
				}
				_ = conn.Close()
				select {
				case seen <- conn.RemoteAddr().String():
				case <-stop:
				}
			}()
		}
	}()
	defer func() {
		close(stop)
		// Ends Accept and keeps the listener.
		_ = tcp.SetDeadline(time.Unix(1, 0))
		<-acceptDone
		_ = tcp.SetDeadline(time.Time{})
	}()
	address := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	dialer := &net.Dialer{Timeout: 250 * time.Millisecond}
	probes := make(map[string]bool, attempts)
	for range attempts {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return false
		}
		probes[conn.LocalAddr().String()] = true
		_ = conn.Close()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for len(probes) > 0 {
		select {
		case probe := <-seen:
			delete(probes, probe)
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

type joinedHTTPAccept struct {
	conn net.Conn
	err  error
}

// joinedHTTPListener presents the IPv4 and IPv6 loopback sockets as one
// listener to http.Server. Closing it releases both families atomically from
// the server's point of view.
type joinedHTTPListener struct {
	primary   net.Listener
	listeners []net.Listener
	accepts   chan joinedHTTPAccept
	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func joinHTTPListeners(primary net.Listener, others ...net.Listener) net.Listener {
	listeners := append([]net.Listener{primary}, others...)
	joined := &joinedHTTPListener{
		primary: primary, listeners: listeners,
		accepts: make(chan joinedHTTPAccept), closed: make(chan struct{}),
	}
	for _, listener := range listeners {
		go joined.acceptFrom(listener)
	}
	return joined
}

func (l *joinedHTTPListener) acceptFrom(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		select {
		case l.accepts <- joinedHTTPAccept{conn: conn, err: err}:
		case <-l.closed:
			if conn != nil {
				_ = conn.Close()
			}
			return
		}
		if err != nil {
			return
		}
	}
}

func (l *joinedHTTPListener) Accept() (net.Conn, error) {
	select {
	case accepted := <-l.accepts:
		return accepted.conn, accepted.err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *joinedHTTPListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		for _, listener := range l.listeners {
			if err := listener.Close(); err != nil && l.closeErr == nil {
				l.closeErr = err
			}
		}
	})
	return l.closeErr
}

func (l *joinedHTTPListener) Addr() net.Addr { return l.primary.Addr() }

func waitForServer(url string, timeout time.Duration, errCh <-chan error) error {
	deadline := time.Now().Add(timeout)
	// A generous per-probe budget on purpose. The server is already accepting
	// while the engine autostarts modules, and spawning those off a network
	// share competes for the same process for whole seconds — a half-second
	// probe then times out over and over and the deadline kills a server that
	// was never unhealthy. errCh below is what reports a server that actually
	// failed, so a slow answer is only ever waited for, never punished.
	client := &http.Client{Timeout: 5 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			return fmt.Errorf("server error: %w", err)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 400 {
				return nil
			}
			log.Printf("readiness probe: HTTP %d from %s", resp.StatusCode, url)
		} else {
			log.Printf("readiness probe: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s", timeout)
}

// acquireOrActivateGUIHost retries while a closing desktop host finishes
// releasing its lock, or returns activated=true once an existing window responds.
func acquireOrActivateGUIHost(acquire func() (*hostFileLock, error), activate func() error, timeout, interval time.Duration) (*hostFileLock, bool, error) {
	lock, err := acquire()
	if err == nil || !errors.Is(err, errHostAlreadyRunning) {
		return lock, false, err
	}
	deadline := time.Now().Add(timeout)
	for {
		if activate() == nil {
			return nil, true, nil
		}
		if lock, retryErr := acquire(); retryErr == nil || !errors.Is(retryErr, errHostAlreadyRunning) {
			return lock, false, retryErr
		}
		if !time.Now().Before(deadline) {
			return nil, false, errHostAlreadyRunning
		}
		if interval > 0 {
			time.Sleep(interval)
		}
	}
}
