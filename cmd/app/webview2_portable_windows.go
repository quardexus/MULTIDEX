// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/portableruntime"
	"golang.org/x/sys/windows"
)

func portableWebView2UDFRoles(executable string) (webView2UDFRoles, error) {
	absExecutable, err := filepath.Abs(executable)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("make executable path absolute: %w", err)
	}
	root := filepath.Join(filepath.Dir(absExecutable), "multistor", "webview2")
	engine := filepath.Join(root, "engine")
	gui := filepath.Join(root, "gui")
	engine, err = engineprofile.ValidateUserDataFolder(engine)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("portable engine UDF: %w", err)
	}
	gui, err = engineprofile.ValidateUserDataFolder(gui)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("portable GUI UDF: %w", err)
	}
	return webView2UDFRoles{
		Configured:        true,
		EngineFolder:      engine,
		GUIFolder:         gui,
		EngineSelection:   webView2EngineSelectionPortable,
		EngineFingerprint: webView2UDFFingerprint(engine),
		GUIFingerprint:    webView2UDFFingerprint(gui),
	}, nil
}

type webView2FastRelocationDependencies struct {
	ProfileOwned func(string) (bool, error)
	Rename       func(string, string) error
	Sleep        func(time.Duration)
	Now          func() time.Time
}

const (
	staleWebView2ImportPrefix         = ".webview2-import-"
	staleWebView2ImportRootEntryLimit = 256
	staleWebView2ImportTreeEntryLimit = 100000

	// The old desktop and hidden engine can take a short time to release their
	// WebView2 profiles after an update hand-off. Retry only the constant-time
	// ownership check and atomic rename. The two roles together remain bounded
	// to about three seconds in the worst case; no profile entry is enumerated.
	webView2FastRelocationAttemptBudget = 40
	webView2FastRelocationTimeBudget    = 3 * time.Second
	webView2FastRelocationDelay         = 75 * time.Millisecond
)

type webView2FastRelocationBudget struct {
	remaining int
	deadline  time.Time
	sleep     func(time.Duration)
	now       func() time.Time
}

func newWebView2FastRelocationBudget(dependencies webView2FastRelocationDependencies) *webView2FastRelocationBudget {
	now := dependencies.Now
	if now == nil {
		now = time.Now
	}
	return &webView2FastRelocationBudget{
		remaining: webView2FastRelocationAttemptBudget,
		deadline:  now().Add(webView2FastRelocationTimeBudget),
		sleep:     dependencies.Sleep,
		now:       now,
	}
}

func (budget *webView2FastRelocationBudget) takeAttempt(firstForRole bool) bool {
	if firstForRole {
		// Each role gets one immediate inspection even if the other role used the
		// shared retry budget or deadline. This adds no delay and cannot widen the
		// deadline.
		if budget.remaining > 0 {
			budget.remaining--
		}
		return true
	}
	if budget.remaining <= 0 || !budget.now().Before(budget.deadline) {
		return false
	}
	budget.remaining--
	return true
}

func (budget *webView2FastRelocationBudget) pauseBeforeRetry() bool {
	if budget.remaining <= 0 {
		return false
	}
	remaining := budget.deadline.Sub(budget.now())
	if remaining <= 0 {
		return false
	}
	delay := webView2FastRelocationDelay
	if remaining < delay {
		delay = remaining
	}
	budget.sleep(delay)
	return true
}

// relocateDesktopWebView2ProfilesFast selects the portable UDF for each role
// without ever reading or copying the profile payload. If a verified legacy
// directory exists and the portable destination does not, Rename is the only
// data-plane operation. os.Rename is atomic on the supported same-volume case
// and fails without copying on a cross-volume installation.
//
// A destination left by an earlier completed relocation wins over a legacy
// path recreated during rollback. Both trees are preserved; this function does
// not merge or delete either one. A failed engine relocation stays retryable
// and the engine start gate prevents that destination from becoming active. A
// failed GUI relocation must draw the app, so its new portable destination is
// authoritative and the old tree becomes preserved, non-retryable evidence.
func relocateDesktopWebView2ProfilesFast(
	legacyRoles, portableRoles webView2UDFRoles,
	dependencies webView2FastRelocationDependencies,
) (webView2UDFRoles, error) {
	if dependencies.ProfileOwned == nil || dependencies.Rename == nil {
		return webView2UDFRoles{}, errors.New("WebView2 fast relocation dependencies are incomplete")
	}
	if dependencies.Sleep == nil {
		dependencies.Sleep = time.Sleep
	}
	budget := newWebView2FastRelocationBudget(dependencies)

	engine, enginePortable, engineWarning, enginePending, err := relocateWebView2ProfileFast(
		"built-in engine",
		legacyRoles.EngineFolder,
		portableRoles.EngineFolder,
		legacyRoles.PendingEngineRelocation,
		true,
		dependencies,
		budget,
	)
	if err != nil {
		return webView2UDFRoles{}, err
	}
	gui, _, guiWarning, guiPending, err := relocateWebView2ProfileFast(
		"desktop",
		legacyRoles.GUIFolder,
		portableRoles.GUIFolder,
		legacyRoles.PendingGUIRelocation,
		false,
		dependencies,
		budget,
	)
	if err != nil {
		return webView2UDFRoles{}, err
	}

	roles := portableRoles
	roles.Configured = true
	roles.EngineFolder = engine
	roles.GUIFolder = gui
	roles.EngineFingerprint = webView2UDFFingerprint(engine)
	roles.GUIFingerprint = webView2UDFFingerprint(gui)
	roles.MarkerWarning = joinWebView2MarkerWarnings(engineWarning, guiWarning)
	roles.PendingEngineRelocation = enginePending
	roles.PendingGUIRelocation = guiPending
	if enginePortable {
		roles.EngineSelection = webView2EngineSelectionPortable
	} else {
		roles.EngineSelection = legacyRoles.EngineSelection
		if !validWebView2EngineSelection(roles.EngineSelection) {
			roles.EngineSelection = webView2EngineSelectionAutoCurrent
		}
	}
	return roles, nil
}

func relocateWebView2ProfileFast(
	label, source, destination string,
	pending *webView2PendingRelocationRole,
	retryable bool,
	dependencies webView2FastRelocationDependencies,
	budget *webView2FastRelocationBudget,
) (selected string, portable bool, warning string, retained *webView2PendingRelocationRole, err error) {
	if strings.TrimSpace(source) == "" {
		return filepath.Clean(destination), true, "", nil, nil
	}
	source = filepath.Clean(source)
	destination = filepath.Clean(destination)
	if webView2PathsEqual(source, destination) &&
		(pending == nil || pending.State != webView2PendingRelocationPreserved) {
		return destination, true, "", nil, nil
	}
	deferImport := func(reason error) (string, bool, string, *webView2PendingRelocationRole, error) {
		state := webView2PendingRelocationPreserved
		if retryable {
			state = webView2PendingRelocationRetry
		}
		return destination, true, fmt.Sprintf(
			"portable %s WebView2 relocation is %s; preserved legacy data is not selected for new writes: %v",
			label,
			state,
			reason,
		), &webView2PendingRelocationRole{Source: source, Destination: destination, State: state}, nil
	}
	// The portable destination is trusted write authority. Unlike legacy-source
	// inspection failures, an unsafe or unavailable destination must fail closed;
	// silently selecting it would recreate the path-escape this migration is
	// intended to eliminate.
	if err := validateLocalWebView2Folder(destination); err != nil {
		return "", false, "", nil, fmt.Errorf("portable %s WebView2 destination: %w", label, err)
	}
	if webView2PathWithin(source, destination) || webView2PathWithin(destination, source) {
		return deferImport(errors.New("legacy and portable paths overlap"))
	}
	destinationExists, err := webView2RequireOrdinaryPath(destination, true)
	if err != nil {
		return "", false, "", nil, fmt.Errorf("inspect portable %s WebView2 profile: %w", label, err)
	}
	if pending != nil && pending.State == webView2PendingRelocationPreserved {
		return destination, true, fmt.Sprintf(
			"portable %s WebView2 profile is authoritative; preserved legacy data will not be retried, merged or deleted",
			label,
		), cloneWebView2PendingRelocationRole(pending), nil
	}
	if destinationExists {
		if pending != nil && pending.State == webView2PendingRelocationRetry {
			sourceExists, sourceErr := webView2RequireOrdinaryPath(source, true)
			if sourceErr == nil && !sourceExists {
				// Rename completed before an earlier process could clear its pending
				// marker. The exact source vanished and the exact destination exists.
				return destination, true, "", nil, nil
			}
			converted := cloneWebView2PendingRelocationRole(pending)
			converted.State = webView2PendingRelocationPreserved
			return destination, true, fmt.Sprintf(
				"portable %s WebView2 destination already exists; preserved legacy data will not overwrite or merge with the active profile",
				label,
			), converted, nil
		}
		// A destination is published only by an atomic rename after a complete
		// copy in older code, or by the rename-only path here. Never overwrite
		// it with a legacy path that rollback may have recreated later.
		// A previously deferred source remains recorded as recovery evidence.
		// Once WebView2 has created the portable destination, silently merging or
		// overwriting it would corrupt the new live profile.
		return destination, true, "", nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return "", false, "", nil, fmt.Errorf("prepare portable %s WebView2 profile parent: %w", label, err)
	}
	if err := validateLocalWebView2Folder(source); err != nil {
		return deferImport(fmt.Errorf("source path: %w", err))
	}
	sourceExists, err := webView2RequireOrdinaryPath(source, true)
	if err != nil {
		return deferImport(fmt.Errorf("inspect legacy profile: %w", err))
	}
	if !sourceExists {
		// A new installation has no cache to carry forward. Select the portable
		// path directly so WebView2's first write is inside multistor.
		return destination, true, "", nil, nil
	}
	var lastErr error
	for attempt := 0; budget.takeAttempt(attempt == 0); attempt++ {
		owned, ownershipErr := dependencies.ProfileOwned(source)
		switch {
		case ownershipErr != nil:
			lastErr = fmt.Errorf("verify profile ownership: %w", ownershipErr)
		case owned:
			lastErr = errors.New("legacy profile is still owned by a browser process")
		default:
			renameErr := dependencies.Rename(source, destination)
			if renameErr == nil {
				return destination, true, "", nil, nil
			}
			lastErr = fmt.Errorf("rename profile: %w", renameErr)
			// A volume boundary can never become renameable after a delay. Stop
			// immediately and retain the exact source in the protected pending
			// marker; there is deliberately no copy fallback.
			if errors.Is(renameErr, windows.ERROR_NOT_SAME_DEVICE) {
				return deferImport(lastErr)
			}
		}
		if !budget.pauseBeforeRetry() {
			break
		}
	}
	return deferImport(lastErr)
}

func cloneWebView2PendingRelocationRole(role *webView2PendingRelocationRole) *webView2PendingRelocationRole {
	if role == nil {
		return nil
	}
	copy := *role
	return &copy
}

// cleanupStaleWebView2ImportDirectories removes only direct-child staging
// directories created by the earlier verified-copy path. It is called only
// after the frontend has reported update health, so neither enumeration nor a
// large RemoveAll can delay the watchdog handshake. The namespace and every
// candidate tree are bounded, and reparse points are rejected before removal.
func cleanupStaleWebView2ImportDirectories(root string) error {
	exists, err := webView2RequireOrdinaryPath(root, true)
	if err != nil || !exists {
		return err
	}
	entries, err := webView2ReadDirBounded(root, staleWebView2ImportRootEntryLimit)
	if err != nil {
		return fmt.Errorf("enumerate stale WebView2 imports: %w", err)
	}
	var cleanupErrors []error
	for _, entry := range entries {
		if !isStaleWebView2ImportName(entry.Name()) {
			continue
		}
		candidate := filepath.Join(root, entry.Name())
		ordinary, ordinaryErr := webView2RequireOrdinaryPath(candidate, true)
		if ordinaryErr != nil || !ordinary {
			// A lookalike file, junction or symlink is not an artifact created by
			// the old MkdirTemp path and must remain untouched.
			continue
		}
		if err := validateWebView2OrdinaryTreeBounded(candidate, staleWebView2ImportTreeEntryLimit); err != nil {
			continue
		}
		if err := os.RemoveAll(candidate); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove stale WebView2 import %q: %w", entry.Name(), err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func isStaleWebView2ImportName(name string) bool {
	if !strings.HasPrefix(name, staleWebView2ImportPrefix) {
		return false
	}
	nonce := strings.TrimPrefix(name, staleWebView2ImportPrefix)
	if nonce == "" {
		return false
	}
	for _, character := range nonce {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func validateWebView2OrdinaryTreeBounded(root string, maxEntries int) error {
	if maxEntries <= 0 {
		return errors.New("WebView2 tree entry cap is invalid")
	}
	seen := 0
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		seen++
		if seen > maxEntries {
			return errors.New("WebView2 import tree exceeds its entry cap")
		}
		ordinary, err := webView2RequireOrdinaryPath(path, entry.IsDir())
		if err != nil {
			return err
		}
		if !ordinary {
			return errors.New("WebView2 import contains a non-ordinary entry")
		}
		return nil
	})
}

func webView2PathWithin(parent, child string) bool {
	parent = filepath.Clean(parent)
	child = filepath.Clean(child)
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// protectDesktopWebView2Profiles checks the roots of the WebView2 profiles
// that live inside multistor, without touching their content. The role
// migration renames a profile in from its old folder, and a renamed tree keeps
// that folder's ACL; rewriting such a root also makes the background pass
// check the profile's files once. Profiles still outside multistor are left as
// they are.
func protectDesktopWebView2Profiles(layout portableRuntimeLayout, roles webView2UDFRoles) {
	for _, folder := range []string{roles.GUIFolder, roles.EngineFolder} {
		if folder == "" || !webView2PathWithin(layout.WebView, folder) {
			continue
		}
		if _, err := os.Lstat(folder); errors.Is(err, os.ErrNotExist) {
			// WebView2 creates it later, under the protected webview2 root.
			continue
		}
		if err := portableruntime.ProtectPrivateSubroot(layout, folder); err != nil {
			log.Printf("WebView2 profile root protection failed: %v", err)
		}
	}
}
