// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/securematerial"
	"golang.org/x/sys/windows"
)

const (
	webView2UserDataFolderEnv                   = "WEBVIEW2_USER_DATA_FOLDER"
	engineWebView2UserDataFolderEnv             = "MULTIDEX_ENGINE_WEBVIEW2_USER_DATA_FOLDER"
	webView2UDFMarkerName                       = "webview2-udf-roles.json"
	webView2UDFMarkerSchemaEnvOnly              = 1
	webView2UDFMarkerSchemaExplicit             = 2
	webView2UDFMarkerSchema                     = 3
	webView2UDFMarkerMaxBytes             int64 = 4096
	webView2PendingRelocationName               = "webview2-relocation.pending.json"
	webView2PendingRelocationSchemaLegacy       = 1
	webView2PendingRelocationSchema             = 2
	webView2PendingRelocationMaxBytes     int64 = 4096

	webView2PendingRelocationRetry     = "retry"
	webView2PendingRelocationPreserved = "preserved"

	webView2EngineSelectionAutoCurrent    = "auto_current"
	webView2EngineSelectionCanonicalCache = "canonical_cache"
	webView2EngineSelectionCanonicalOwned = "canonical_owned"
	webView2EngineSelectionOperator       = "operator"
	webView2EngineSelectionPortable       = "portable_multistor"

	webView2VersionInfoMaxBytes         uint32 = 1 << 20
	webView2VersionTranslationMaxBytes  uint32 = 64
	webView2VersionStringMaxUTF16              = 260
	webView2OriginsMaxFiles                    = 16
	webView2OriginsMaxBytes             int64  = 64 << 10
	webView2PathsMaxFiles                      = 32
	webView2PathsMaxBytes               int64  = 256 << 10
	webView2FileSystemMaxEntriesPerTier        = 64
)

const webView2HostedOriginKey = "ORIGIN:http_127.0.0.1_51987"

var webView2Q1ShardSizes = [...]int64{
	513622816,
	510783616,
	508528448,
	505855808,
	500922528,
	508783200,
	502653088,
	252303936,
}

var webView2Q1ShardNames = [...]string{
	"Bonsai-27B-Q1_0.gguf-00001-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00002-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00003-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00004-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00005-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00006-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00007-of-00008.gguf",
	"Bonsai-27B-Q1_0.gguf-00008-of-00008.gguf",
}

type webView2UDFRoles struct {
	Configured        bool
	EngineFolder      string
	GUIFolder         string
	EngineSelection   string
	EngineFingerprint string
	GUIFingerprint    string
	MarkerWarning     string

	// These fields never enter the rollback-compatible schema-3 role marker.
	// They preserve exact legacy sources in a separate protected marker when a
	// rename-only migration could not complete. State distinguishes the engine's
	// fail-closed pre-use retry from the GUI's already-active preserved source.
	PendingEngineRelocation *webView2PendingRelocationRole
	PendingGUIRelocation    *webView2PendingRelocationRole
}

type webView2PendingRelocationRole struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	State       string `json:"state"`
}

type webView2PendingRelocation struct {
	Schema int                            `json:"schema"`
	Engine *webView2PendingRelocationRole `json:"engine,omitempty"`
	GUI    *webView2PendingRelocationRole `json:"gui,omitempty"`
}

type webView2PendingRelocationAllowedSources struct {
	Engine []string
	GUI    []string
}

type webView2LegacyRoleCandidate struct {
	engine string
	gui    string
}

type webView2UDFMarker struct {
	Schema          int    `json:"schema"`
	EngineFolder    string `json:"engine_user_data_folder"`
	GUIFolder       string `json:"gui_user_data_folder"`
	EngineSelection string `json:"engine_selection,omitempty"`
	Warning         string `json:"-"`
}

type webView2UDFCacheState string

const (
	webView2UDFCacheEmpty    webView2UDFCacheState = "empty"
	webView2UDFCacheComplete webView2UDFCacheState = "complete"
	webView2UDFCachePartial  webView2UDFCacheState = "partial"
	webView2UDFCacheUnknown  webView2UDFCacheState = "unknown"
	webView2UDFCacheOwned    webView2UDFCacheState = "owned"
)

type webView2UDFCacheInspection struct {
	State      webView2UDFCacheState
	Provenance string
}

type webView2UDFReconcileDeps struct {
	OriginalFilename func(string) (string, error)
	InspectCache     func(string) (webView2UDFCacheInspection, error)
	LockOwned        func(string) (bool, error)
}

// configureDesktopWebView2UDFRoles adopts both WebView2 roles into the
// installation-local multistor namespace. Same-volume legacy profiles are
// renamed before WebView2 starts. A blocked engine role remains behind a
// process-wide pre-spawn retry gate; the GUI must draw, so its portable role
// becomes authoritative and the unmovable legacy GUI tree is retained as
// non-retryable recovery data. Neither case resumes writes in AppData, and exact
// updater acceptance never authorizes deletion of rollback-compatible data.
//
// The install-local marker is the continuity authority across an executable
// rename or cold launch. The private environment marker transports the
// selected engine role through an updater hand-off and to the hidden child.
func configureDesktopWebView2UDFRoles(legacySourcesAuthoritative bool) (webView2UDFRoles, error) {
	exe, err := os.Executable()
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("resolve executable: %w", err)
	}
	absExe, err := filepath.Abs(exe)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("make executable path absolute: %w", err)
	}
	markerPath, legacyMarkerPath, err := webView2UDFMarkerPaths(absExe)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("resolve WebView2 UDF role marker: %w", err)
	}
	saved, importedLegacyMarker, markerErr := readWebView2UDFMarkerForAuthority(
		markerPath,
		legacyMarkerPath,
		legacySourcesAuthoritative,
	)
	if markerErr != nil {
		return webView2UDFRoles{}, fmt.Errorf("read WebView2 UDF role marker: %w", markerErr)
	}

	appData, err := os.UserConfigDir()
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("resolve roaming app data: %w", err)
	}
	if saved != nil && (saved.Schema == webView2UDFMarkerSchemaEnvOnly || saved.Schema == webView2UDFMarkerSchemaExplicit) {
		saved, err = reconcileWebView2UDFMarker(absExe, appData, saved, webView2UDFReconcileDeps{
			OriginalFilename: executableOriginalFilename,
			InspectCache:     inspectWebView2UDFCache,
			LockOwned:        engineprofile.ProfileOwned,
		})
		if err != nil {
			return webView2UDFRoles{}, fmt.Errorf("reconcile WebView2 UDF roles: %w", err)
		}
	}
	legacyRoles, err := resolveWebView2UDFRoles(
		absExe,
		appData,
		os.Getenv(engineWebView2UserDataFolderEnv),
		os.Getenv(webView2UserDataFolderEnv),
		saved,
	)
	if err != nil {
		return webView2UDFRoles{}, err
	}
	if importedLegacyMarker {
		if err := validateImportedLegacyWebView2Roles(absExe, appData, legacyRoles); err != nil {
			return webView2UDFRoles{}, fmt.Errorf("reject untrusted legacy WebView2 marker: %w", err)
		}
	}
	portableRoles, err := portableWebView2UDFRoles(absExe)
	if err != nil {
		return webView2UDFRoles{}, err
	}
	allowedPendingSources, err := webView2AllowedPendingRelocationSources(absExe, appData, legacyRoles)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("resolve trusted WebView2 relocation sources: %w", err)
	}
	pendingPath := webView2PendingRelocationPath(markerPath)
	pending, err := readWebView2PendingRelocation(pendingPath, portableRoles, allowedPendingSources)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("read pending WebView2 relocation: %w", err)
	}
	legacyRoles = applyPendingWebView2Relocation(legacyRoles, pending)
	roles, err := migrateDesktopWebView2Profiles(legacyRoles, portableRoles, legacySourcesAuthoritative)
	if err != nil {
		return webView2UDFRoles{}, err
	}
	if saved != nil {
		roles.MarkerWarning = joinWebView2MarkerWarnings(legacyRoles.MarkerWarning, roles.MarkerWarning)
	}
	// Keep the legacy marker in sync with the protected marker. v0.6.65 reads
	// this exact schema-3 file, so a watchdog rollback continues to use a cache
	// that was moved into multistor instead of recreating the old AppData UDF.
	// Write it first: if the process stops between the two atomic writes, both
	// the rollback release and this release can still resolve the selected UDF.
	if err := writeWebView2RelocationState(markerPath, legacyMarkerPath, pendingPath, roles); err != nil {
		return webView2UDFRoles{}, err
	}
	if err := os.Setenv(engineWebView2UserDataFolderEnv, roles.EngineFolder); err != nil {
		return webView2UDFRoles{}, fmt.Errorf("export built-in engine UDF: %w", err)
	}
	if err := os.Setenv(webView2UserDataFolderEnv, roles.GUIFolder); err != nil {
		return webView2UDFRoles{}, fmt.Errorf("select GUI UDF: %w", err)
	}
	return roles, nil
}

func migrateDesktopWebView2Profiles(
	legacyRoles, portableRoles webView2UDFRoles,
	_ bool,
) (webView2UDFRoles, error) {
	// A WebView2 engine profile can contain tens of gigabytes of model shards.
	// Copying and hashing it synchronously here prevents the GUI from reaching
	// its update-health handshake and causes the watchdog to kill an otherwise
	// valid release. The production transition is therefore rename-only. A
	// same-volume rename preserves the complete cache in constant space. On an
	// ownership, path or cross-volume failure the old tree remains untouched.
	// The engine gate blocks use of an empty destination; the GUI destination is
	// authoritative because the desktop must report healthy. No new file is
	// created outside multistor in either case.
	return relocateDesktopWebView2ProfilesFast(legacyRoles, portableRoles, webView2FastRelocationDependencies{
		ProfileOwned: engineprofile.ProfileOwned,
		Rename:       os.Rename,
	})
}

func joinWebView2MarkerWarnings(warnings ...string) string {
	var present []string
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning != "" {
			present = append(present, warning)
		}
	}
	return strings.Join(present, "; ")
}

func writeWebView2UDFRoleMarkers(protectedPath, legacyPath string, roles webView2UDFRoles) error {
	if err := writeWebView2UDFMarker(legacyPath, roles); err != nil {
		return fmt.Errorf("persist rollback-compatible WebView2 UDF roles: %w", err)
	}
	// Persist before changing the process-wide GUI override. A cold/manual
	// successor can recover both roles from protected install-local state even
	// if the executable was renamed or updater environment was scrubbed.
	if err := writeWebView2UDFMarker(protectedPath, roles); err != nil {
		return fmt.Errorf("persist WebView2 UDF roles: %w", err)
	}
	return nil
}

func webView2PendingRelocationPath(protectedMarkerPath string) string {
	return filepath.Join(filepath.Dir(protectedMarkerPath), webView2PendingRelocationName)
}

func applyPendingWebView2Relocation(roles webView2UDFRoles, pending *webView2PendingRelocation) webView2UDFRoles {
	if pending == nil {
		return roles
	}
	if pending.Engine != nil {
		roles.PendingEngineRelocation = cloneWebView2PendingRelocationRole(pending.Engine)
		if pending.Engine.State == webView2PendingRelocationRetry {
			roles.EngineFolder = pending.Engine.Source
		}
	}
	if pending.GUI != nil {
		roles.PendingGUIRelocation = cloneWebView2PendingRelocationRole(pending.GUI)
		if pending.GUI.State == webView2PendingRelocationRetry {
			roles.GUIFolder = pending.GUI.Source
		}
	}
	return roles
}

func pendingWebView2RelocationFromRoles(roles webView2UDFRoles) *webView2PendingRelocation {
	pending := &webView2PendingRelocation{
		Schema: webView2PendingRelocationSchema,
		Engine: cloneWebView2PendingRelocationRole(roles.PendingEngineRelocation),
		GUI:    cloneWebView2PendingRelocationRole(roles.PendingGUIRelocation),
	}
	if pending.Engine == nil && pending.GUI == nil {
		return nil
	}
	return pending
}

// writeWebView2RelocationState preserves a deferred source before publishing
// portable schema-3 roles. On success the main markers are written first and a
// stale pending marker is removed only afterwards, so a crash cannot forget a
// legacy cache that has not been atomically relocated.
func writeWebView2RelocationState(protectedPath, legacyPath, pendingPath string, roles webView2UDFRoles) error {
	pending := pendingWebView2RelocationFromRoles(roles)
	if pending != nil {
		if err := writeWebView2PendingRelocation(pendingPath, pending); err != nil {
			return fmt.Errorf("persist pending WebView2 relocation: %w", err)
		}
	}
	if err := writeWebView2UDFRoleMarkers(protectedPath, legacyPath, roles); err != nil {
		return err
	}
	if pending == nil {
		if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove completed WebView2 relocation marker: %w", err)
		}
		if err := securematerial.SyncDirectory(filepath.Dir(pendingPath)); err != nil {
			return fmt.Errorf("sync completed WebView2 relocation marker: %w", err)
		}
	}
	return nil
}

func writeWebView2PendingRelocation(path string, pending *webView2PendingRelocation) error {
	if pending == nil || (pending.Engine == nil && pending.GUI == nil) {
		return errors.New("pending WebView2 relocation is empty")
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, webView2PendingRelocationMaxBytes)
}

func readWebView2PendingRelocation(
	path string,
	portable webView2UDFRoles,
	allowedSources webView2PendingRelocationAllowedSources,
) (*webView2PendingRelocation, error) {
	raw, err := securematerial.ReadBounded(path, webView2PendingRelocationMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending webView2PendingRelocation
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&pending); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("pending WebView2 relocation must contain one JSON object")
	}
	if (pending.Schema != webView2PendingRelocationSchemaLegacy && pending.Schema != webView2PendingRelocationSchema) ||
		(pending.Engine == nil && pending.GUI == nil) {
		return nil, errors.New("pending WebView2 relocation has an invalid schema")
	}
	if pending.Schema == webView2PendingRelocationSchemaLegacy {
		// Schema 1 can be left by an interrupted replacement from a pre-release
		// build. Its engine role retries before first use; its GUI role became
		// active as soon as the window drew, so it is preserved.
		if pending.Engine != nil {
			pending.Engine.State = webView2PendingRelocationRetry
		}
		if pending.GUI != nil {
			pending.GUI.State = webView2PendingRelocationPreserved
		}
		pending.Schema = webView2PendingRelocationSchema
	}
	for label, candidate := range map[string]struct {
		role        *webView2PendingRelocationRole
		destination string
		sources     []string
	}{
		"built-in engine": {
			role: pending.Engine, destination: portable.EngineFolder, sources: allowedSources.Engine,
		},
		"desktop": {
			role: pending.GUI, destination: portable.GUIFolder, sources: allowedSources.GUI,
		},
	} {
		if candidate.role == nil {
			continue
		}
		candidate.role.Source = filepath.Clean(candidate.role.Source)
		candidate.role.Destination = filepath.Clean(candidate.role.Destination)
		if err := validatePendingWebView2RelocationRole(candidate.role, candidate.destination, candidate.sources); err != nil {
			return nil, fmt.Errorf("%s pending relocation: %w", label, err)
		}
	}
	return &pending, nil
}

func validatePendingWebView2RelocationRole(
	role *webView2PendingRelocationRole,
	exactDestination string,
	allowedSources []string,
) error {
	if role == nil || strings.TrimSpace(role.Source) == "" || strings.TrimSpace(role.Destination) == "" ||
		!filepath.IsAbs(role.Source) || !filepath.IsAbs(role.Destination) {
		return errors.New("source and destination must be non-empty absolute paths")
	}
	if role.State != webView2PendingRelocationRetry && role.State != webView2PendingRelocationPreserved {
		return errors.New("state must be retry or preserved")
	}
	if !webView2PathsEqual(role.Destination, exactDestination) {
		return errors.New("destination is not the exact portable WebView2 role")
	}
	trustedSource := false
	for _, candidate := range allowedSources {
		if webView2PathsEqual(role.Source, candidate) {
			trustedSource = true
			break
		}
	}
	if !trustedSource {
		return errors.New("source is not an exact trusted legacy WebView2 role")
	}
	if webView2PathsEqual(role.Source, role.Destination) ||
		webView2PathWithin(role.Source, role.Destination) || webView2PathWithin(role.Destination, role.Source) {
		return errors.New("source and destination overlap")
	}
	if err := validateLocalWebView2Folder(role.Source); err != nil {
		return fmt.Errorf("source path: %w", err)
	}
	if err := validateLocalWebView2Folder(role.Destination); err != nil {
		return fmt.Errorf("destination path: %w", err)
	}
	return nil
}

type webView2EngineRelocationPendingError struct {
	State string
}

func (err *webView2EngineRelocationPendingError) Error() string {
	if err != nil && err.State == webView2PendingRelocationPreserved {
		return "WaveCut cannot start because its portable browser profile conflicts with a preserved legacy cache; close Multidex and resolve the recorded WebView2 relocation before trying again"
	}
	return "WaveCut cannot start while its legacy browser/model cache is still open; close the older Multidex or WaveCut process, then send the message again"
}

// newWebView2EngineStartGate serializes every first-engine intent behind the
// exact rename-only migration. A failed migration never spawns the engine,
// opens OPFS or gives the frontend a chance to download into an empty profile.
func newWebView2EngineStartGate(initial webView2UDFRoles, legacySourcesAuthoritative bool) func() error {
	return newWebView2EngineStartGateWithConfigure(
		initial,
		legacySourcesAuthoritative,
		configureDesktopWebView2UDFRoles,
	)
}

func newWebView2EngineStartGateWithConfigure(
	initial webView2UDFRoles,
	legacySourcesAuthoritative bool,
	configure func(bool) (webView2UDFRoles, error),
) func() error {
	if initial.PendingEngineRelocation == nil {
		return nil
	}
	var mutex sync.Mutex
	ready := false
	return func() error {
		mutex.Lock()
		defer mutex.Unlock()
		if ready {
			return nil
		}
		roles, err := configure(legacySourcesAuthoritative)
		if err != nil {
			return fmt.Errorf("retry WaveCut browser cache relocation: %w", err)
		}
		if pending := roles.PendingEngineRelocation; pending != nil {
			return &webView2EngineRelocationPendingError{State: pending.State}
		}
		ready = true
		return nil
	}
}

func webView2AllowedPendingRelocationSources(
	executable, appData string,
	resolved webView2UDFRoles,
) (webView2PendingRelocationAllowedSources, error) {
	allowed := webView2PendingRelocationAllowedSources{}
	if strings.TrimSpace(resolved.EngineFolder) != "" {
		allowed.Engine = append(allowed.Engine, filepath.Clean(resolved.EngineFolder))
	}
	if strings.TrimSpace(resolved.GUIFolder) != "" {
		allowed.GUI = append(allowed.GUI, filepath.Clean(resolved.GUIFolder))
	}
	candidates, err := deterministicLegacyWebView2RoleCandidates(executable, appData)
	if err != nil {
		return webView2PendingRelocationAllowedSources{}, err
	}
	for _, candidate := range candidates {
		allowed.Engine = appendUniqueWebView2Path(allowed.Engine, candidate.engine)
		allowed.GUI = appendUniqueWebView2Path(allowed.GUI, candidate.gui)
	}
	return allowed, nil
}

func appendUniqueWebView2Path(paths []string, candidate string) []string {
	for _, present := range paths {
		if webView2PathsEqual(present, candidate) {
			return paths
		}
	}
	return append(paths, filepath.Clean(candidate))
}

func deterministicLegacyWebView2RoleCandidates(executable, appData string) ([]webView2LegacyRoleCandidate, error) {
	current, err := legacyUpstreamWebView2Folder(executable, appData)
	if err != nil {
		return nil, err
	}
	candidates := []webView2LegacyRoleCandidate{{
		engine: current,
		gui:    installUniqueGUIFolder(current, filepath.Dir(executable)),
	}}
	if original, originalErr := executableOriginalFilename(executable); originalErr == nil {
		if original, validationErr := validateOriginalExecutableFilename(original); validationErr == nil {
			canonical, canonicalErr := legacyUpstreamWebView2Folder(
				filepath.Join(filepath.Dir(executable), original),
				appData,
			)
			if canonicalErr == nil {
				candidate := webView2LegacyRoleCandidate{
					engine: canonical,
					gui:    installUniqueGUIFolder(canonical, filepath.Dir(executable)),
				}
				duplicate := false
				for _, present := range candidates {
					if webView2PathsEqual(present.engine, candidate.engine) && webView2PathsEqual(present.gui, candidate.gui) {
						duplicate = true
						break
					}
				}
				if !duplicate {
					candidates = append(candidates, candidate)
				}
			}
		}
	}
	return candidates, nil
}

func webView2UDFMarkerPaths(executable string) (protected, legacy string, err error) {
	absExecutable, err := filepath.Abs(executable)
	if err != nil {
		return "", "", err
	}
	multistor := filepath.Join(filepath.Dir(absExecutable), "multistor")
	installationSecurity, err := securematerial.PortableInstallationDir(filepath.Join(multistor, "security"))
	if err != nil {
		return "", "", err
	}
	return filepath.Join(installationSecurity, webView2UDFMarkerName), filepath.Join(multistor, webView2UDFMarkerName), nil
}

func readWebView2UDFMarkerWithLegacy(protected, legacy string) (*webView2UDFMarker, bool, error) {
	marker, err := readWebView2UDFMarker(protected)
	if err != nil || marker != nil {
		return marker, false, err
	}
	marker, err = readWebView2UDFMarker(legacy)
	return marker, marker != nil && err == nil, err
}

func readWebView2UDFMarkerForAuthority(
	protected, legacy string,
	legacySourcesAuthoritative bool,
) (*webView2UDFMarker, bool, error) {
	if !legacySourcesAuthoritative {
		return readWebView2UDFMarkerWithLegacy(protected, legacy)
	}
	// A failed replacement can leave a protected portable marker behind while
	// the restored old version continues writing its AppData profile. Until the
	// updater's exact acceptance is durable, bypass that marker and resolve the
	// rollback source again. The source is copied, never deleted.
	marker, err := readWebView2UDFMarker(legacy)
	return marker, marker != nil && err == nil, err
}

func validateImportedLegacyWebView2Roles(executable, appData string, roles webView2UDFRoles) error {
	// The compatibility marker is intentionally updated to the exact portable
	// roles before an update child reports healthy. A v0.6.65 rollback reads it
	// and follows the atomically relocated cache. Engine paths remain exact. A
	// GUI path may also carry the 12-hex fingerprint of a previous installation
	// directory, because moving the portable pair does not rewrite a schema-3
	// marker before this import runs. That historical GUI form is still bounded
	// to one direct AppData sibling derived from a trusted engine basename;
	// arbitrary directories remain untrusted recursive filesystem input.
	portable, portableErr := portableWebView2UDFRoles(executable)
	if portableErr != nil {
		return portableErr
	}
	current, err := legacyUpstreamWebView2Folder(executable, appData)
	if err != nil {
		return err
	}
	type candidate struct{ engine, gui string }
	candidates := []candidate{{
		engine: current,
		gui:    installUniqueGUIFolder(current, filepath.Dir(executable)),
	}}
	if original, originalErr := executableOriginalFilename(executable); originalErr == nil {
		if original, validationErr := validateOriginalExecutableFilename(original); validationErr == nil {
			canonical, canonicalErr := legacyUpstreamWebView2Folder(
				filepath.Join(filepath.Dir(executable), original),
				appData,
			)
			if canonicalErr == nil {
				candidates = append(candidates, candidate{
					engine: canonical,
					gui:    installUniqueGUIFolder(canonical, filepath.Dir(executable)),
				})
			}
		}
	}
	for _, candidate := range candidates {
		engineLegacy := webView2PathsEqual(roles.EngineFolder, candidate.engine) &&
			webView2PathWithin(appData, roles.EngineFolder)
		guiLegacy := (webView2PathsEqual(roles.GUIFolder, candidate.gui) ||
			isHistoricalInstallUniqueGUIFolder(roles.GUIFolder, candidate.engine, appData)) &&
			webView2PathWithin(appData, roles.GUIFolder)
		enginePortable := webView2PathsEqual(roles.EngineFolder, portable.EngineFolder)
		guiPortable := webView2PathsEqual(roles.GUIFolder, portable.GUIFolder)
		// A crash or one-role rename failure can durably publish a safe
		// hybrid. Each component must still be one of the exact deterministic
		// legacy or install-derived portable paths; no arbitrary directory is
		// admitted as recursive filesystem input.
		if (engineLegacy || enginePortable) && (guiLegacy || guiPortable) {
			return nil
		}
	}
	return errors.New("legacy marker paths are not deterministic AppData WebView2 candidates")
}

func isHistoricalInstallUniqueGUIFolder(guiFolder, engineFolder, appData string) bool {
	guiFolder = filepath.Clean(guiFolder)
	engineFolder = filepath.Clean(engineFolder)
	appData = filepath.Clean(appData)
	if !filepath.IsAbs(guiFolder) || !filepath.IsAbs(engineFolder) || !filepath.IsAbs(appData) {
		return false
	}
	if !webView2PathsEqual(filepath.Dir(guiFolder), appData) ||
		!webView2PathsEqual(filepath.Dir(engineFolder), appData) {
		return false
	}
	prefix := filepath.Base(engineFolder) + ".ui-"
	name := filepath.Base(guiFolder)
	if len(name) != len(prefix)+12 || !strings.EqualFold(name[:len(prefix)], prefix) {
		return false
	}
	for _, char := range name[len(prefix):] {
		if !((char >= '0' && char <= '9') ||
			(char >= 'a' && char <= 'f') ||
			(char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
}

func reconcileWebView2UDFMarker(
	exe, appData string,
	saved *webView2UDFMarker,
	deps webView2UDFReconcileDeps,
) (*webView2UDFMarker, error) {
	if saved == nil || saved.Schema == webView2UDFMarkerSchema {
		return saved, nil
	}
	if saved.Schema != webView2UDFMarkerSchemaEnvOnly && saved.Schema != webView2UDFMarkerSchemaExplicit {
		return nil, fmt.Errorf("unsupported marker schema %d", saved.Schema)
	}
	if deps.OriginalFilename == nil || deps.InspectCache == nil || deps.LockOwned == nil {
		return nil, errors.New("WebView2 UDF reconciliation dependencies are incomplete")
	}
	absExe, err := filepath.Abs(exe)
	if err != nil {
		return nil, fmt.Errorf("make executable path absolute: %w", err)
	}
	installDir := filepath.Clean(filepath.Dir(absExe))
	current, err := legacyUpstreamWebView2Folder(absExe, appData)
	if err != nil {
		return nil, err
	}
	preserve := func(engineFolder, guiFolder, selection, warning string) *webView2UDFMarker {
		return &webView2UDFMarker{
			Schema:          webView2UDFMarkerSchema,
			EngineFolder:    engineFolder,
			GUIFolder:       guiFolder,
			EngineSelection: selection,
			Warning:         warning,
		}
	}
	guiFor := func(engineFolder string) string {
		if saved.Schema == webView2UDFMarkerSchemaExplicit {
			return saved.GUIFolder
		}
		return installUniqueGUIFolder(engineFolder, installDir)
	}

	preserveCurrent := func(warning string) *webView2UDFMarker {
		return preserve(current, guiFor(current), webView2EngineSelectionAutoCurrent, warning)
	}

	// OriginalFilename is the sole provenance that may name the canonical
	// alternative. A missing or malformed resource is migration uncertainty,
	// not a reason to prevent the desktop GUI from opening. Schema 2's selected
	// path is retained as operator authority; schema 1 retains the deterministic
	// current-basename path.
	originalFilename, originalErr := deps.OriginalFilename(absExe)
	if originalErr == nil {
		originalFilename, originalErr = validateOriginalExecutableFilename(originalFilename)
	}
	if originalErr != nil {
		warning := "schema3 reconciliation preserved the selected UDF: executable provenance is unavailable"
		if saved.Schema == webView2UDFMarkerSchemaExplicit && !webView2PathsEqual(saved.EngineFolder, current) {
			return preserve(saved.EngineFolder, saved.GUIFolder, webView2EngineSelectionOperator, warning), nil
		}
		return preserveCurrent(warning), nil
	}
	canonical, err := legacyUpstreamWebView2Folder(originalFilename, appData)
	if err != nil {
		return nil, err
	}

	// Schema 2 carried a real explicit path. Anything other than the two
	// deterministic auto-derived candidates is an operator authority and must
	// never be reclassified by inspecting neighboring profiles.
	if saved.Schema == webView2UDFMarkerSchemaExplicit {
		switch {
		case webView2PathsEqual(saved.EngineFolder, canonical) && !webView2PathsEqual(canonical, current):
			owned, lockErr := deps.LockOwned(canonical)
			if lockErr != nil {
				return preserve(canonical, saved.GUIFolder, webView2EngineSelectionCanonicalCache,
					"schema3 reconciliation preserved the canonical UDF: ownership could not be verified"), nil
			}
			selection := webView2EngineSelectionCanonicalCache
			if owned {
				selection = webView2EngineSelectionCanonicalOwned
			}
			return preserve(canonical, saved.GUIFolder, selection, ""), nil
		case !webView2PathsEqual(saved.EngineFolder, current):
			return preserve(saved.EngineFolder, saved.GUIFolder, webView2EngineSelectionOperator, ""), nil
		}
	}
	if webView2PathsEqual(current, canonical) {
		return preserveCurrent(""), nil
	}

	currentState, err := deps.InspectCache(current)
	if err != nil {
		return preserveCurrent("schema3 reconciliation preserved the current UDF: current cache evidence is unreadable"), nil
	}
	switch currentState.State {
	case webView2UDFCacheOwned, webView2UDFCacheComplete:
		// The deterministic current-basename profile is either proven complete or
		// presently authoritative. Preserve it and let the ordinary backend lock
		// gate block a second process when it is owned.
		return preserveCurrent(""), nil
	case webView2UDFCachePartial, webView2UDFCacheUnknown:
		return preserveCurrent("schema3 reconciliation preserved the current UDF: current cache evidence is incomplete"), nil
	case webView2UDFCacheEmpty:
		// Only this state may adopt the canonical OriginalFilename profile.
	default:
		return preserveCurrent("schema3 reconciliation preserved the current UDF: current cache evidence is invalid"), nil
	}

	// Ownership is checked before any canonical metadata. Selecting this exact
	// intent is safe: schema 3 becomes authoritative, while the existing backend
	// gate reports ENGINE_UDF_IN_USE and starts no child until the old cohort exits.
	canonicalOwned, err := deps.LockOwned(canonical)
	if err != nil {
		return preserveCurrent("schema3 reconciliation preserved the current UDF: canonical ownership is unknown"), nil
	}
	if canonicalOwned {
		return preserve(canonical, guiFor(canonical), webView2EngineSelectionCanonicalOwned, ""), nil
	}
	canonicalState, err := deps.InspectCache(canonical)
	if err != nil {
		return preserveCurrent("schema3 reconciliation preserved the current UDF: canonical cache evidence is unreadable"), nil
	}
	switch canonicalState.State {
	case webView2UDFCacheOwned:
		// The second ownership check inside InspectCache closes the race between
		// the first probe and metadata inspection.
		return preserve(canonical, guiFor(canonical), webView2EngineSelectionCanonicalOwned, ""), nil
	case webView2UDFCacheComplete:
		return preserve(canonical, guiFor(canonical), webView2EngineSelectionCanonicalCache, ""), nil
	case webView2UDFCacheEmpty:
		return preserveCurrent(""), nil
	case webView2UDFCachePartial, webView2UDFCacheUnknown:
		return preserveCurrent("schema3 reconciliation preserved the current UDF: canonical cache evidence is incomplete"), nil
	default:
		return preserveCurrent("schema3 reconciliation preserved the current UDF: canonical cache evidence is invalid"), nil
	}
}

func validateOriginalExecutableFilename(value string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || len(value) > webView2VersionStringMaxUTF16 {
		return "", errors.New("executable OriginalFilename is empty, padded, or oversized")
	}
	if filepath.Base(value) != value || filepath.VolumeName(value) != "" || strings.ContainsAny(value, `/\\:`) ||
		value == "." || value == ".." || !strings.EqualFold(filepath.Ext(value), ".exe") {
		return "", fmt.Errorf("executable OriginalFilename %q is not one local executable basename", value)
	}
	return value, nil
}

// executableOriginalFilename reads only the executable's bounded
// version resource. There is deliberately no hard-coded or directory-scan
// fallback: without this provenance the migration cannot name a canonical UDF.
func executableOriginalFilename(path string) (string, error) {
	var zero windows.Handle
	size, err := windows.GetFileVersionInfoSize(path, &zero)
	if err != nil {
		return "", err
	}
	if size == 0 || size > webView2VersionInfoMaxBytes {
		return "", fmt.Errorf("version resource size %d is outside the bounded contract", size)
	}
	info := make([]byte, size)
	if err := windows.GetFileVersionInfo(path, 0, size, unsafe.Pointer(&info[0])); err != nil {
		return "", err
	}
	defer runtime.KeepAlive(info)

	var translationsPtr unsafe.Pointer
	var translationBytes uint32
	if err := windows.VerQueryValue(
		unsafe.Pointer(&info[0]),
		`\VarFileInfo\Translation`,
		unsafe.Pointer(&translationsPtr),
		&translationBytes,
	); err != nil {
		return "", fmt.Errorf("query version translations: %w", err)
	}
	if translationBytes == 0 || translationBytes%4 != 0 || translationBytes > webView2VersionTranslationMaxBytes ||
		!pointerRangeInside(info, translationsPtr, uintptr(translationBytes)) {
		return "", errors.New("version translation table is invalid or oversized")
	}
	translations := unsafe.Slice((*uint16)(translationsPtr), int(translationBytes/2))
	originalFilename := ""
	for index := 0; index < len(translations); index += 2 {
		query := fmt.Sprintf(`\StringFileInfo\%04x%04x\OriginalFilename`, translations[index], translations[index+1])
		var valuePtr unsafe.Pointer
		var valueChars uint32
		if err := windows.VerQueryValue(
			unsafe.Pointer(&info[0]), query, unsafe.Pointer(&valuePtr), &valueChars,
		); err != nil {
			continue
		}
		if valueChars == 0 || valueChars > webView2VersionStringMaxUTF16 ||
			!pointerRangeInside(info, valuePtr, uintptr(valueChars)*unsafe.Sizeof(uint16(0))) {
			return "", errors.New("version OriginalFilename is invalid or oversized")
		}
		value, validateErr := validateOriginalExecutableFilename(
			windows.UTF16ToString(unsafe.Slice((*uint16)(valuePtr), int(valueChars))),
		)
		if validateErr != nil {
			return "", validateErr
		}
		if originalFilename != "" && !strings.EqualFold(originalFilename, value) {
			return "", errors.New("version translations disagree on OriginalFilename")
		}
		originalFilename = value
	}
	if originalFilename == "" {
		return "", errors.New("version resource has no bounded OriginalFilename")
	}
	return originalFilename, nil
}

func pointerRangeInside(buffer []byte, pointer unsafe.Pointer, size uintptr) bool {
	if len(buffer) == 0 || pointer == nil || size == 0 {
		return false
	}
	start := uintptr(unsafe.Pointer(&buffer[0]))
	end := start + uintptr(len(buffer))
	value := uintptr(pointer)
	return value >= start && value <= end && size <= end-value
}

// resolveWebView2UDFRoles applies this precedence:
//  1. a schema-3 install-local marker is the idempotent authority and ignores
//     stale updater/environment values;
//  2. a schema-1 marker keeps its deterministic current-basename migration
//     behavior for direct helper callers (production reconciles it first);
//  3. the private engine role carried by an updater;
//  4. a valid legacy schema-2 install-local marker;
//  5. a pre-existing WEBVIEW2_USER_DATA_FOLDER operator override;
//  6. webview_go's legacy %APPDATA%\<current-exe-name> location.
func resolveWebView2UDFRoles(
	exe, appData, inheritedEngine, inheritedWebView2 string,
	saved *webView2UDFMarker,
) (webView2UDFRoles, error) {
	absExe, err := filepath.Abs(exe)
	if err != nil {
		return webView2UDFRoles{}, fmt.Errorf("make executable path absolute: %w", err)
	}
	installDir := filepath.Clean(filepath.Dir(absExe))

	var engineFolder, guiFolder, engineSelection string
	if saved != nil && saved.Schema == webView2UDFMarkerSchemaEnvOnly {
		// Schema 1 was written by v0.6.22 before WebView2 creation accepted an
		// explicit UDF. Its paths and both inherited environment values describe
		// intent, not the browser process that actually owned the OPFS cache. The
		// only deterministic authority is upstream webview_go's old hard-coded
		// path for this exact executable basename. This also handles an in-place
		// self-update whose on-disk filename still names the previous release.
		engineFolder, err = legacyUpstreamWebView2Folder(absExe, appData)
		if err != nil {
			return webView2UDFRoles{}, err
		}
		guiFolder = installUniqueGUIFolder(engineFolder, installDir)
		engineSelection = webView2EngineSelectionAutoCurrent
	} else if saved != nil && saved.Schema == webView2UDFMarkerSchema {
		// Schema 3 records a closed one-shot decision. Neither an updater nor a
		// manually inherited process environment may silently reopen it.
		engineFolder = saved.EngineFolder
		guiFolder = saved.GUIFolder
		engineSelection = saved.EngineSelection
	} else {
		if saved != nil && saved.Schema != webView2UDFMarkerSchemaExplicit {
			return webView2UDFRoles{}, fmt.Errorf("unsupported marker schema %d", saved.Schema)
		}
		carriedEngine, carriedErr := canonicalWebView2Folder(inheritedEngine, installDir)
		if carriedErr != nil {
			return webView2UDFRoles{}, fmt.Errorf("invalid carried engine UDF: %w", carriedErr)
		}
		external, externalErr := canonicalWebView2Folder(inheritedWebView2, installDir)
		if externalErr != nil {
			return webView2UDFRoles{}, fmt.Errorf("invalid WEBVIEW2_USER_DATA_FOLDER: %w", externalErr)
		}

		switch {
		case carriedEngine != "":
			engineFolder = carriedEngine
			engineSelection = webView2EngineSelectionOperator
			if saved != nil && webView2PathsEqual(saved.EngineFolder, carriedEngine) {
				guiFolder = saved.GUIFolder
			} else {
				guiFolder = installUniqueGUIFolder(engineFolder, installDir)
			}
		case saved != nil:
			engineFolder = saved.EngineFolder
			guiFolder = saved.GUIFolder
			engineSelection = webView2EngineSelectionOperator
		case external != "":
			engineFolder = external
			guiFolder = installUniqueGUIFolder(engineFolder, installDir)
			engineSelection = webView2EngineSelectionOperator
		default:
			engineFolder, err = legacyUpstreamWebView2Folder(absExe, appData)
			if err != nil {
				return webView2UDFRoles{}, err
			}
			guiFolder = installUniqueGUIFolder(engineFolder, installDir)
			engineSelection = webView2EngineSelectionAutoCurrent
		}
	}
	if err := validateLocalWebView2Folder(engineFolder); err != nil {
		return webView2UDFRoles{}, fmt.Errorf("engine UDF: %w", err)
	}
	if err := validateLocalWebView2Folder(guiFolder); err != nil {
		return webView2UDFRoles{}, fmt.Errorf("GUI UDF: %w", err)
	}
	if webView2PathsEqual(engineFolder, guiFolder) {
		return webView2UDFRoles{}, errors.New("engine and GUI WebView2 UDFs must differ")
	}
	return webView2UDFRoles{
		Configured:        true,
		EngineFolder:      engineFolder,
		GUIFolder:         guiFolder,
		EngineSelection:   engineSelection,
		EngineFingerprint: webView2UDFFingerprint(engineFolder),
		GUIFingerprint:    webView2UDFFingerprint(guiFolder),
	}, nil
}

// legacyUpstreamWebView2Folder reproduces the exact path constructed by the
// pinned upstream webview_go Windows backend before Multidex gained an
// explicit UserDataFolder option. Do not scan for similarly named directories:
// a direct executable rename intentionally changes this deterministic path,
// while the schema-3 marker written after reconciliation preserves it across
// every later rename and updater hand-off.
func legacyUpstreamWebView2Folder(exe, appData string) (string, error) {
	if strings.TrimSpace(appData) == "" {
		return "", errors.New("roaming app data folder is empty")
	}
	folder := filepath.Clean(filepath.Join(appData, filepath.Base(exe)))
	if err := validateLocalWebView2Folder(folder); err != nil {
		return "", fmt.Errorf("resolve legacy engine UDF: %w", err)
	}
	return folder, nil
}

func canonicalWebView2Folder(path, installDir string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		// WebView2 resolves a relative userDataFolder against the directory of
		// the compiled executable, not the caller's current working directory.
		path = filepath.Join(installDir, path)
	}
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = filepath.Clean(resolved)
	}
	return path, nil
}

func installUniqueGUIFolder(engineFolder, installDir string) string {
	return filepath.Clean(engineFolder + ".ui-" + webView2UDFFingerprint(installDir))
}

func validateLocalWebView2Folder(path string) error {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return errors.New("path must be non-empty and absolute")
	}
	clean := filepath.Clean(path)
	lower := strings.ToLower(clean)
	if strings.HasPrefix(lower, `\\?\unc\`) || (strings.HasPrefix(clean, `\\`) && !strings.HasPrefix(clean, `\\?\`)) {
		return errors.New("network paths are not supported")
	}
	volume := filepath.VolumeName(clean)
	if volume == "" {
		return errors.New("path has no local volume")
	}
	root := filepath.Clean(volume + `\`)
	if webView2PathsEqual(clean, root) {
		return errors.New("volume root cannot be used as a UDF")
	}
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return fmt.Errorf("inspect volume: %w", err)
	}
	driveType := windows.GetDriveType(rootPtr)
	if driveType == windows.DRIVE_REMOTE {
		return errors.New("network paths are not supported")
	}
	if driveType == windows.DRIVE_UNKNOWN || driveType == windows.DRIVE_NO_ROOT_DIR {
		return errors.New("path volume is unavailable")
	}
	return nil
}

const (
	levelDBLogBlockBytes   = 32 << 10
	levelDBLogHeaderBytes  = 7
	levelDBLogRecordFull   = 1
	levelDBLogRecordFirst  = 2
	levelDBLogRecordMiddle = 3
	levelDBLogRecordLast   = 4
)

type levelDBMutation struct {
	sequence uint64
	deleted  bool
	key      []byte
	value    []byte
}

// inspectWebView2UDFCache is deliberately a positive-only recognizer for the
// already shipped hosted origin and Q1 cache layout. It never opens payload
// blobs and never scans neighboring origins. Future LevelDB compaction or a
// layout it cannot prove is unknown, so reconciliation preserves the selected
// profile instead of guessing or redownloading from a different one.
func inspectWebView2UDFCache(profile string) (webView2UDFCacheInspection, error) {
	return inspectWebView2UDFCacheWithOwnership(profile, engineprofile.ProfileOwned)
}

func inspectWebView2UDFCacheWithOwnership(
	profile string,
	profileOwned func(string) (bool, error),
) (webView2UDFCacheInspection, error) {
	unknown := func(reason string, err error) (webView2UDFCacheInspection, error) {
		if err == nil {
			err = errors.New(reason)
		}
		return webView2UDFCacheInspection{State: webView2UDFCacheUnknown, Provenance: reason}, err
	}
	if profileOwned == nil {
		return unknown("profile_ownership_unknown", errors.New("profile ownership probe is not configured"))
	}
	owned, err := profileOwned(profile)
	if err != nil {
		return unknown("profile_ownership_unknown", err)
	}
	if owned {
		return webView2UDFCacheInspection{State: webView2UDFCacheOwned, Provenance: "profile_lock_held"}, nil
	}
	finishEvidence := func(result webView2UDFCacheInspection, evidenceErr error) (webView2UDFCacheInspection, error) {
		owned, lockErr := profileOwned(profile)
		if lockErr != nil {
			return unknown("profile_ownership_changed_unknown", lockErr)
		}
		if owned {
			return webView2UDFCacheInspection{State: webView2UDFCacheOwned, Provenance: "profile_lock_acquired_during_inspection"}, nil
		}
		return result, evidenceErr
	}
	finish := func(result webView2UDFCacheInspection) (webView2UDFCacheInspection, error) {
		return finishEvidence(result, nil)
	}
	finishUnknown := func(reason string, evidenceErr error) (webView2UDFCacheInspection, error) {
		if evidenceErr == nil {
			evidenceErr = errors.New(reason)
		}
		return finishEvidence(webView2UDFCacheInspection{State: webView2UDFCacheUnknown, Provenance: reason}, evidenceErr)
	}

	fileSystemRoot := filepath.Join(profile, "EBWebView", "Default", "File System")
	for _, directory := range []string{
		profile,
		filepath.Join(profile, "EBWebView"),
		filepath.Join(profile, "EBWebView", "Default"),
		fileSystemRoot,
	} {
		exists, pathErr := webView2RequireOrdinaryPath(directory, true)
		if pathErr != nil {
			return finishUnknown("profile_path_unreadable_or_reparse", pathErr)
		}
		if !exists {
			return finish(webView2UDFCacheInspection{State: webView2UDFCacheEmpty, Provenance: "filesystem_absent"})
		}
	}

	originsPath := filepath.Join(fileSystemRoot, "Origins")
	origins, exists, err := readBoundedLevelDBWALDirectory(originsPath, webView2OriginsMaxFiles, webView2OriginsMaxBytes)
	if err != nil {
		return finishUnknown("origins_metadata_unrecognized", err)
	}
	if !exists {
		return finishUnknown("origins_metadata_missing", errors.New("File System exists without an Origins database"))
	}
	originMutation, ok := origins[webView2HostedOriginKey]
	if !ok || originMutation.deleted {
		return finish(webView2UDFCacheInspection{State: webView2UDFCacheEmpty, Provenance: "hosted_origin_absent"})
	}
	if len(originMutation.value) != 3 || !allASCIIDigits(originMutation.value) {
		return finishUnknown("hosted_origin_mapping_invalid", errors.New("hosted origin mapping is not one three-digit identifier"))
	}
	originID := string(originMutation.value)
	mappedRoot := filepath.Join(fileSystemRoot, originID)
	mappedExists, err := webView2RequireOrdinaryPath(mappedRoot, true)
	if err != nil {
		return finishUnknown("mapped_origin_unreadable_or_reparse", err)
	}
	if !mappedExists {
		return finish(webView2UDFCacheInspection{State: webView2UDFCachePartial, Provenance: "mapped_origin_missing"})
	}
	tierRoot := filepath.Join(mappedRoot, "t")
	tierExists, err := webView2RequireOrdinaryPath(tierRoot, true)
	if err != nil {
		return finishUnknown("mapped_tier_unreadable_or_reparse", err)
	}
	if !tierExists {
		return finish(webView2UDFCacheInspection{State: webView2UDFCacheEmpty, Provenance: "mapped_tier_absent"})
	}

	physical, err := inspectMappedWebView2Payloads(tierRoot)
	if err != nil {
		return finishUnknown("mapped_payload_layout_unrecognized", err)
	}
	paths, pathsExist, err := readBoundedLevelDBWALDirectory(
		filepath.Join(tierRoot, "Paths"), webView2PathsMaxFiles, webView2PathsMaxBytes,
	)
	if err != nil {
		return finishUnknown("paths_metadata_unrecognized", err)
	}
	if !pathsExist {
		if physical.hasPayload {
			return finish(webView2UDFCacheInspection{State: webView2UDFCachePartial, Provenance: "payload_without_paths_metadata"})
		}
		return finish(webView2UDFCacheInspection{State: webView2UDFCacheEmpty, Provenance: "paths_absent"})
	}

	logical := inspectQ1LogicalEvidence(paths)
	switch {
	case physical.q1Complete && logical.complete:
		return finish(webView2UDFCacheInspection{State: webView2UDFCacheComplete, Provenance: "origin_51987_q1_paths_and_sizes"})
	case !physical.hasPayload && !logical.any:
		return finish(webView2UDFCacheInspection{State: webView2UDFCacheEmpty, Provenance: "origin_51987_cache_empty"})
	default:
		return finish(webView2UDFCacheInspection{State: webView2UDFCachePartial, Provenance: "origin_51987_q1_evidence_incomplete"})
	}
}

type webView2PhysicalEvidence struct {
	q1Complete bool
	hasPayload bool
}

func inspectMappedWebView2Payloads(tierRoot string) (webView2PhysicalEvidence, error) {
	entries, err := webView2ReadDirBounded(tierRoot, webView2FileSystemMaxEntriesPerTier)
	if err != nil {
		return webView2PhysicalEvidence{}, err
	}
	payloadCount := 0
	payloadSizes := make([]int64, 0, webView2FileSystemMaxEntriesPerTier)
	for _, entry := range entries {
		path := filepath.Join(tierRoot, entry.Name())
		if entry.Name() == "Paths" {
			exists, pathErr := webView2RequireOrdinaryPath(path, true)
			if pathErr != nil || !exists {
				if pathErr == nil {
					pathErr = errors.New("Paths is not a directory")
				}
				return webView2PhysicalEvidence{}, pathErr
			}
			continue
		}
		if entry.Name() == ".usage" {
			exists, pathErr := webView2RequireOrdinaryPath(path, false)
			if pathErr != nil || !exists {
				if pathErr == nil {
					pathErr = errors.New("mapped usage metadata is not a regular file")
				}
				return webView2PhysicalEvidence{}, pathErr
			}
			continue
		}
		if !isFixedASCIIDigits(entry.Name(), 2) {
			return webView2PhysicalEvidence{}, fmt.Errorf("unexpected mapped tier entry %q", entry.Name())
		}
		exists, pathErr := webView2RequireOrdinaryPath(path, true)
		if pathErr != nil || !exists {
			if pathErr == nil {
				pathErr = errors.New("payload bucket is not a directory")
			}
			return webView2PhysicalEvidence{}, pathErr
		}
		files, readErr := webView2ReadDirBounded(path, webView2FileSystemMaxEntriesPerTier)
		if readErr != nil {
			return webView2PhysicalEvidence{}, readErr
		}
		for _, file := range files {
			if !isFixedASCIIDigits(file.Name(), 8) || file.Name()[4:6] != entry.Name() {
				return webView2PhysicalEvidence{}, fmt.Errorf("unexpected mapped payload entry %q", file.Name())
			}
			payloadCount++
			if payloadCount > webView2FileSystemMaxEntriesPerTier {
				return webView2PhysicalEvidence{}, errors.New("mapped payload exceeds its global entry cap")
			}
			filePath := filepath.Join(path, file.Name())
			exists, fileErr := webView2RequireOrdinaryPath(filePath, false)
			if fileErr != nil || !exists {
				if fileErr == nil {
					fileErr = errors.New("mapped payload is not a regular file")
				}
				return webView2PhysicalEvidence{}, fileErr
			}
			info, statErr := os.Stat(filePath)
			if statErr != nil {
				return webView2PhysicalEvidence{}, statErr
			}
			payloadSizes = append(payloadSizes, info.Size())
		}
	}
	return classifyWebView2PhysicalEvidence(payloadSizes), nil
}

func classifyWebView2PhysicalEvidence(payloadSizes []int64) webView2PhysicalEvidence {
	counts := make(map[int64]int, len(webView2Q1ShardSizes))
	for _, size := range payloadSizes {
		for _, expected := range webView2Q1ShardSizes {
			if size == expected {
				counts[expected]++
				break
			}
		}
	}
	complete := true
	for _, expected := range webView2Q1ShardSizes {
		if counts[expected] != 1 {
			complete = false
		}
	}
	return webView2PhysicalEvidence{q1Complete: complete, hasPayload: len(payloadSizes) > 0}
}

type webView2LogicalEvidence struct {
	complete bool
	any      bool
}

func inspectQ1LogicalEvidence(mutations map[string]levelDBMutation) webView2LogicalEvidence {
	type pair struct{ data, metadata bool }
	evidence := make([]pair, len(webView2Q1ShardNames))
	for _, mutation := range mutations {
		if mutation.deleted {
			continue
		}
		basename, childID, ok := webView2ChildOfBasename(mutation.key, mutation.value)
		if !ok {
			continue
		}
		child, childExists := mutations[childID]
		if !childExists || child.deleted {
			continue
		}
		for index, name := range webView2Q1ShardNames {
			switch basename {
			case name:
				evidence[index].data = true
			case name + "__metadata__":
				evidence[index].metadata = true
			}
		}
	}
	result := webView2LogicalEvidence{complete: true}
	for _, item := range evidence {
		result.any = result.any || item.data || item.metadata
		if !item.data || !item.metadata {
			result.complete = false
		}
	}
	return result
}

func webView2ChildOfBasename(key, value []byte) (basename, childID string, ok bool) {
	const prefix = "CHILD_OF:"
	if !bytes.HasPrefix(key, []byte(prefix)) || !allASCIIDigits(value) {
		return "", "", false
	}
	remainder := key[len(prefix):]
	separator := bytes.IndexByte(remainder, ':')
	if separator <= 0 || separator == len(remainder)-1 || !allASCIIDigits(remainder[:separator]) {
		return "", "", false
	}
	basename = string(remainder[separator+1:])
	if strings.ContainsAny(basename, `/\\:`) || basename == "." || basename == ".." {
		return "", "", false
	}
	return basename, string(value), true
}

func readBoundedLevelDBWALDirectory(path string, maxFiles int, maxBytes int64) (map[string]levelDBMutation, bool, error) {
	exists, err := webView2RequireOrdinaryPath(path, true)
	if err != nil || !exists {
		return nil, exists, err
	}
	entries, err := webView2ReadDirBounded(path, maxFiles)
	if err != nil {
		return nil, true, err
	}
	mutations := make(map[string]levelDBMutation)
	sequences := make(map[uint64]levelDBMutation)
	var totalBytes int64
	logCount := 0
	for _, entry := range entries {
		entryPath := filepath.Join(path, entry.Name())
		exists, pathErr := webView2RequireOrdinaryPath(entryPath, false)
		if pathErr != nil || !exists {
			if pathErr == nil {
				pathErr = fmt.Errorf("LevelDB entry %q is not a regular file", entry.Name())
			}
			return nil, true, pathErr
		}
		info, statErr := os.Stat(entryPath)
		if statErr != nil {
			return nil, true, statErr
		}
		if info.Size() < 0 || info.Size() > maxBytes-totalBytes {
			return nil, true, errors.New("LevelDB directory exceeds its metadata byte cap")
		}
		totalBytes += info.Size()
		if !isNumericLevelDBLog(entry.Name()) {
			if !isAllowedLevelDBControlFile(entry.Name()) {
				return nil, true, fmt.Errorf("unsupported LevelDB entry %q", entry.Name())
			}
			continue
		}
		logCount++
		raw, readErr := readFileExactlyBounded(entryPath, info.Size(), maxBytes)
		if readErr != nil {
			return nil, true, readErr
		}
		records, parseErr := parseLevelDBLog(raw)
		if parseErr != nil {
			return nil, true, fmt.Errorf("parse LevelDB log %q: %w", entry.Name(), parseErr)
		}
		for _, record := range records {
			batch, batchErr := parseLevelDBWriteBatch(record)
			if batchErr != nil {
				return nil, true, fmt.Errorf("parse LevelDB batch in %q: %w", entry.Name(), batchErr)
			}
			for _, mutation := range batch {
				bySequence, sequenceExists := sequences[mutation.sequence]
				if sequenceExists {
					if !bytes.Equal(bySequence.key, mutation.key) || bySequence.deleted != mutation.deleted ||
						!bytes.Equal(bySequence.value, mutation.value) {
						return nil, true, errors.New("LevelDB logs reuse one operation sequence")
					}
				} else {
					sequences[mutation.sequence] = mutation
				}
				key := string(mutation.key)
				previous, found := mutations[key]
				switch {
				case !found || mutation.sequence > previous.sequence:
					mutations[key] = mutation
				case mutation.sequence == previous.sequence:
					if mutation.deleted != previous.deleted || !bytes.Equal(mutation.value, previous.value) {
						return nil, true, errors.New("LevelDB logs contain a conflicting mutation sequence")
					}
				}
			}
		}
	}
	if logCount == 0 {
		return nil, true, errors.New("LevelDB directory has no bounded WAL")
	}
	return mutations, true, nil
}

func parseLevelDBLog(raw []byte) ([][]byte, error) {
	var records [][]byte
	var assembled []byte
	assembling := false
	for offset := 0; offset < len(raw); {
		blockRemaining := levelDBLogBlockBytes - offset%levelDBLogBlockBytes
		if blockRemaining < levelDBLogHeaderBytes {
			end := offset + blockRemaining
			if end > len(raw) {
				end = len(raw)
			}
			if !allZero(raw[offset:end]) {
				return nil, errors.New("non-zero LevelDB block trailer")
			}
			offset = end
			continue
		}
		if len(raw)-offset < levelDBLogHeaderBytes {
			if !allZero(raw[offset:]) {
				return nil, errors.New("truncated LevelDB record header")
			}
			break
		}
		header := raw[offset : offset+levelDBLogHeaderBytes]
		checksum := binary.LittleEndian.Uint32(header[:4])
		length := int(binary.LittleEndian.Uint16(header[4:6]))
		recordType := header[6]
		if checksum == 0 && length == 0 && recordType == 0 {
			end := offset + blockRemaining
			if end > len(raw) {
				end = len(raw)
			}
			if !allZero(raw[offset:end]) {
				return nil, errors.New("invalid LevelDB zero padding")
			}
			offset = end
			continue
		}
		if length > blockRemaining-levelDBLogHeaderBytes || length > len(raw)-offset-levelDBLogHeaderBytes {
			return nil, errors.New("LevelDB fragment crosses a block or file boundary")
		}
		fragment := raw[offset+levelDBLogHeaderBytes : offset+levelDBLogHeaderBytes+length]
		if checksum != maskedLevelDBCRC(recordType, fragment) {
			return nil, errors.New("LevelDB fragment checksum mismatch")
		}
		switch recordType {
		case levelDBLogRecordFull:
			if assembling {
				return nil, errors.New("full LevelDB record interrupts a fragment chain")
			}
			records = append(records, append([]byte(nil), fragment...))
		case levelDBLogRecordFirst:
			if assembling {
				return nil, errors.New("nested LevelDB first fragment")
			}
			assembled = append(assembled[:0], fragment...)
			assembling = true
		case levelDBLogRecordMiddle:
			if !assembling {
				return nil, errors.New("orphan LevelDB middle fragment")
			}
			assembled = append(assembled, fragment...)
		case levelDBLogRecordLast:
			if !assembling {
				return nil, errors.New("orphan LevelDB last fragment")
			}
			assembled = append(assembled, fragment...)
			records = append(records, append([]byte(nil), assembled...))
			assembled = assembled[:0]
			assembling = false
		default:
			return nil, fmt.Errorf("unsupported LevelDB fragment type %d", recordType)
		}
		offset += levelDBLogHeaderBytes + length
	}
	if assembling {
		return nil, errors.New("unterminated LevelDB fragment chain")
	}
	return records, nil
}

func parseLevelDBWriteBatch(record []byte) ([]levelDBMutation, error) {
	if len(record) < 12 {
		return nil, errors.New("LevelDB write batch is truncated")
	}
	baseSequence := binary.LittleEndian.Uint64(record[:8])
	count := uint64(binary.LittleEndian.Uint32(record[8:12]))
	if count > uint64(len(record)) || count > 1<<16 {
		return nil, errors.New("LevelDB write batch operation count is invalid")
	}
	mutations := make([]levelDBMutation, 0, count)
	offset := 12
	for index := uint64(0); index < count; index++ {
		if offset >= len(record) || baseSequence > ^uint64(0)-index {
			return nil, errors.New("LevelDB write batch is truncated or sequence overflows")
		}
		tag := record[offset]
		offset++
		key, next, err := readLevelDBLengthPrefixed(record, offset)
		if err != nil {
			return nil, err
		}
		offset = next
		mutation := levelDBMutation{sequence: baseSequence + index, key: append([]byte(nil), key...)}
		switch tag {
		case 0:
			mutation.deleted = true
		case 1:
			value, valueNext, valueErr := readLevelDBLengthPrefixed(record, offset)
			if valueErr != nil {
				return nil, valueErr
			}
			offset = valueNext
			mutation.value = append([]byte(nil), value...)
		default:
			return nil, fmt.Errorf("unsupported LevelDB write batch tag %d", tag)
		}
		mutations = append(mutations, mutation)
	}
	if offset != len(record) {
		return nil, errors.New("LevelDB write batch has trailing bytes")
	}
	return mutations, nil
}

func readLevelDBLengthPrefixed(raw []byte, offset int) ([]byte, int, error) {
	if offset < 0 || offset >= len(raw) {
		return nil, offset, errors.New("LevelDB length-prefixed value is truncated")
	}
	length, width := binary.Uvarint(raw[offset:])
	if width <= 0 {
		return nil, offset, errors.New("LevelDB length prefix is invalid")
	}
	start := offset + width
	if length > uint64(len(raw)-start) {
		return nil, offset, errors.New("LevelDB length-prefixed value exceeds its record")
	}
	end := start + int(length)
	return raw[start:end], end, nil
}

func maskedLevelDBCRC(recordType byte, fragment []byte) uint32 {
	table := crc32.MakeTable(crc32.Castagnoli)
	checksum := crc32.Update(0, table, []byte{recordType})
	checksum = crc32.Update(checksum, table, fragment)
	return ((checksum >> 15) | (checksum << 17)) + 0xa282ead8
}

func readFileExactlyBounded(path string, expectedSize, maxBytes int64) ([]byte, error) {
	if expectedSize < 0 || expectedSize > maxBytes {
		return nil, errors.New("bounded metadata file size is invalid")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != expectedSize || int64(len(raw)) > maxBytes {
		return nil, errors.New("bounded metadata file changed during inspection")
	}
	return raw, nil
}

func webView2ReadDirBounded(path string, maxEntries int) ([]os.DirEntry, error) {
	directory, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	entries, err := directory.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxEntries {
		return nil, errors.New("directory exceeds its entry cap")
	}
	return entries, nil
}

func webView2RequireOrdinaryPath(path string, directory bool) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attributes, err := windows.GetFileAttributes(name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, errors.New("reparse points are not accepted in cache evidence")
	}
	isDirectory := attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDirectory != directory {
		return false, errors.New("cache evidence path has the wrong file type")
	}
	return true, nil
}

func isNumericLevelDBLog(name string) bool {
	if !strings.HasSuffix(name, ".log") {
		return false
	}
	return isFixedASCIIDigits(strings.TrimSuffix(name, ".log"), 6)
}

func isAllowedLevelDBControlFile(name string) bool {
	if name == "CURRENT" || name == "LOCK" || name == "LOG" || name == "LOG.old" {
		return true
	}
	if !strings.HasPrefix(name, "MANIFEST-") {
		return false
	}
	return isFixedASCIIDigits(strings.TrimPrefix(name, "MANIFEST-"), 6)
}

func isFixedASCIIDigits(value string, length int) bool {
	return len(value) == length && allASCIIDigits([]byte(value))
}

func allASCIIDigits(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func allZero(value []byte) bool {
	for _, character := range value {
		if character != 0 {
			return false
		}
	}
	return true
}

func readWebView2UDFMarker(path string) (*webView2UDFMarker, error) {
	raw, err := securematerial.ReadBounded(path, webView2UDFMarkerMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var marker webView2UDFMarker
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&marker); err != nil {
		return nil, fmt.Errorf("decode marker: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("marker must contain one JSON object")
	}
	if marker.Schema == webView2UDFMarkerSchemaEnvOnly {
		// Schema 1 paths were never passed to WebView2 by v0.6.22. Keep only the
		// schema signal so resolution can recover the real upstream basename UDF;
		// none of these stale fields is an authority or needs validation.
		return &marker, nil
	}
	if marker.Schema != webView2UDFMarkerSchemaExplicit && marker.Schema != webView2UDFMarkerSchema {
		return nil, fmt.Errorf("unsupported marker schema %d", marker.Schema)
	}
	if marker.Schema == webView2UDFMarkerSchemaExplicit && marker.EngineSelection != "" {
		return nil, errors.New("schema-2 marker cannot carry schema-3 engine selection")
	}
	if marker.Schema == webView2UDFMarkerSchema && !validWebView2EngineSelection(marker.EngineSelection) {
		return nil, fmt.Errorf("schema-3 marker has invalid engine selection %q", marker.EngineSelection)
	}
	if !filepath.IsAbs(marker.EngineFolder) || !filepath.IsAbs(marker.GUIFolder) {
		return nil, errors.New("marker UDF paths must be absolute")
	}
	marker.EngineFolder = filepath.Clean(marker.EngineFolder)
	marker.GUIFolder = filepath.Clean(marker.GUIFolder)
	if err := validateLocalWebView2Folder(marker.EngineFolder); err != nil {
		return nil, fmt.Errorf("marker engine UDF: %w", err)
	}
	if err := validateLocalWebView2Folder(marker.GUIFolder); err != nil {
		return nil, fmt.Errorf("marker GUI UDF: %w", err)
	}
	if webView2PathsEqual(marker.EngineFolder, marker.GUIFolder) {
		return nil, errors.New("marker UDF roles must differ")
	}
	return &marker, nil
}

func writeWebView2UDFMarker(path string, roles webView2UDFRoles) error {
	if !validWebView2EngineSelection(roles.EngineSelection) {
		return fmt.Errorf("cannot persist invalid schema-3 engine selection %q", roles.EngineSelection)
	}
	raw, err := json.Marshal(webView2UDFMarker{
		Schema:          webView2UDFMarkerSchema,
		EngineFolder:    roles.EngineFolder,
		GUIFolder:       roles.GUIFolder,
		EngineSelection: roles.EngineSelection,
	})
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, webView2UDFMarkerMaxBytes)
}

func validWebView2EngineSelection(selection string) bool {
	switch selection {
	case webView2EngineSelectionAutoCurrent,
		webView2EngineSelectionCanonicalCache,
		webView2EngineSelectionCanonicalOwned,
		webView2EngineSelectionOperator,
		webView2EngineSelectionPortable:
		return true
	default:
		return false
	}
}

func webView2PathsEqual(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

func webView2UDFFingerprint(path string) string {
	// Windows paths are case-insensitive. Hashing the normalized path keeps
	// logs useful for role/process correlation without disclosing a user path.
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(path))))
	return hex.EncodeToString(sum[:6])
}
