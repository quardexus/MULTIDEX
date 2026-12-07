// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package portableruntime defines the installation-local Multidex runtime
// layout. Keeping the path contract here prevents the host, updater and
// security store from independently inventing executable-adjacent locations.
package portableruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/securematerial"
)

// Layout is the complete installation-local runtime namespace.
type Layout struct {
	Installation   string
	Root           string
	Apps           string
	Sessions       string
	WebView        string
	Security       string
	Runtime        string
	Dexus          string
	AgentWorkspace string
	Temp           string
	BuiltinEngine  string
	Locks          string
	Update         string
	Logs           string
}

// Resolve derives the portable namespace from one installation directory.
func Resolve(installationDirectory string) (Layout, error) {
	if strings.TrimSpace(installationDirectory) == "" {
		return Layout{}, errors.New("installation directory is empty")
	}
	installationRoot, err := filepath.Abs(installationDirectory)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve installation directory: %w", err)
	}
	installationRoot = filepath.Clean(installationRoot)

	// DefaultDexArchivePath is "multistor/apps". Taking its parent keeps every
	// runtime consumer tied to the existing portable-store spelling.
	multistorName := filepath.Dir(config.DefaultDexArchivePath)
	if multistorName == "." || filepath.IsAbs(multistorName) {
		return Layout{}, fmt.Errorf("invalid portable store contract %q", config.DefaultDexArchivePath)
	}
	root := filepath.Join(installationRoot, multistorName)
	runtimeRoot := filepath.Join(root, "runtime")
	return Layout{
		Installation:   installationRoot,
		Root:           root,
		Apps:           filepath.Join(root, "apps"),
		Sessions:       filepath.Join(root, "session"),
		WebView:        filepath.Join(root, "webview2"),
		Security:       filepath.Join(root, "security"),
		Runtime:        runtimeRoot,
		Dexus:          filepath.Join(runtimeRoot, "dexus"),
		AgentWorkspace: filepath.Join(runtimeRoot, "agent-workspace"),
		Temp:           filepath.Join(runtimeRoot, "temp"),
		BuiltinEngine:  filepath.Join(runtimeRoot, "wavecut"),
		Locks:          filepath.Join(runtimeRoot, "locks"),
		Update:         filepath.Join(runtimeRoot, "update"),
		Logs:           filepath.Join(runtimeRoot, "logs"),
	}, nil
}

// privateRootProtector protects one private root and reports whether it had
// to rewrite its access.
type privateRootProtector func(root string) (bool, error)

// Prepare creates the portable namespace and redirects process-local scratch,
// engine and protected-storage consumers into it. Its cost does not depend on
// how much the trees hold: it checks only the namespace roots.
func Prepare(layout Layout) error {
	return prepare(layout, protectPrivateDirectoryRoot)
}

func prepare(layout Layout, protectRoot privateRootProtector) error {
	directories := []struct {
		path string
		mode os.FileMode
	}{
		{path: layout.Root, mode: 0o755},
		{path: layout.Apps, mode: 0o755},
		{path: layout.Sessions, mode: 0o700},
		{path: layout.WebView, mode: 0o700},
		{path: layout.Security, mode: 0o700},
		{path: layout.Runtime, mode: 0o700},
		{path: layout.Dexus, mode: 0o700},
		{path: layout.AgentWorkspace, mode: 0o700},
		{path: layout.Temp, mode: 0o700},
		{path: layout.BuiltinEngine, mode: 0o700},
		{path: layout.Locks, mode: 0o700},
		{path: layout.Logs, mode: 0o700},
	}
	for _, directory := range directories {
		if !filepath.IsAbs(directory.path) {
			return fmt.Errorf("portable runtime directory %q is not absolute", directory.path)
		}
		if err := ensurePortableDirectory(directory.path, directory.mode); err != nil {
			return fmt.Errorf("create portable runtime directory %q: %w", directory.path, err)
		}
	}
	// Windows ignores POSIX mode bits when a directory inherits a permissive
	// install-folder ACL. Protect every private namespace root before any
	// writer uses it so newly-created descendants inherit the intended
	// current-user/SYSTEM/Administrators boundary. Only the roots are read,
	// and written only when their boundary is missing; nothing below them is
	// touched. Existing content is checked once per policy version by
	// RepairPrivateState, in the background of the process that owns the
	// installation. A second, rejected instance, the engine child and the
	// update helper therefore run Prepare without walking any tree.
	if err := protectPrivateRoots(layout, protectRoot, "protect portable directory", []string{
		layout.Sessions,
		layout.WebView,
		layout.Security,
		layout.Runtime,
		layout.Dexus,
		layout.AgentWorkspace,
		layout.Temp,
		layout.BuiltinEngine,
		layout.Locks,
		layout.Logs,
	}); err != nil {
		return err
	}
	for _, name := range []string{"TMP", "TEMP", "TMPDIR"} {
		if err := os.Setenv(name, layout.Temp); err != nil {
			return fmt.Errorf("set %s to portable runtime temp: %w", name, err)
		}
	}
	if err := os.Setenv(engineprofile.RuntimeDirectoryEnv, layout.BuiltinEngine); err != nil {
		return fmt.Errorf("set built-in engine runtime directory: %w", err)
	}
	if err := os.Setenv(securematerial.RootDirectoryEnv, layout.Security); err != nil {
		return fmt.Errorf("set protected storage directory: %w", err)
	}
	return nil
}

// protectPrivateRoots protects each root and, when any of them had to be
// rewritten, discards the repair stamp: content created before the boundary
// was in place, or copied in with the root, is checked again by the next
// RepairPrivateState pass.
func protectPrivateRoots(layout Layout, protectRoot privateRootProtector, action string, roots []string) error {
	rewritten := false
	for _, root := range roots {
		if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
			return errors.New("portable private root must be non-empty and absolute")
		}
		root = filepath.Clean(root)
		wrote, err := protectRoot(root)
		if err != nil {
			return fmt.Errorf("%s %q: %w", action, root, err)
		}
		rewritten = rewritten || wrote
	}
	if rewritten {
		invalidatePrivateStateRepair(layout)
	}
	return nil
}

// HardenSecurityDirectory writes the platform security boundary on every
// entry of one tree. It walks the whole tree, so it is only for trees known to
// be small, such as the update helper's log directory; startup paths protect
// roots and leave existing content to RepairPrivateState.
func HardenSecurityDirectory(root string) error {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return errors.New("portable security root must be non-empty and absolute")
	}
	return hardenSecurityDirectory(filepath.Clean(root))
}

// ProtectPrivateDirectoryRoot protects exactly one existing private directory
// without traversing or touching its descendants. New children inherit the
// boundary; this is the bounded operation for startup and update critical
// paths. On Windows it writes only when the root's boundary is missing.
func ProtectPrivateDirectoryRoot(root string) error {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return errors.New("portable private root must be non-empty and absolute")
	}
	_, err := protectPrivateDirectoryRoot(filepath.Clean(root))
	return err
}

// ProtectPrivateSubroot makes one existing directory inside a private tree,
// such as a WebView2 profile, a private root of its own. Like the namespace
// roots it is checked without touching its content; when its access had to be
// rewritten, the content may predate the boundary (a profile moved in from
// another folder keeps its old ACL), so the next RepairPrivateState pass
// checks the trees again.
func ProtectPrivateSubroot(layout Layout, root string) error {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return errors.New("portable private root must be non-empty and absolute")
	}
	root = filepath.Clean(root)
	inside := false
	for _, tree := range privateRepairTrees(layout) {
		if pathStrictlyWithin(tree.path, root) {
			inside = true
		}
	}
	if !inside {
		return fmt.Errorf("directory %q is not inside a portable private tree", root)
	}
	return protectPrivateRoots(layout, protectPrivateDirectoryRoot, "protect portable private directory", []string{root})
}

func pathStrictlyWithin(parent, child string) bool {
	if strings.TrimSpace(parent) == "" || !filepath.IsAbs(parent) {
		return false
	}
	relative, err := filepath.Rel(filepath.Clean(parent), child)
	return err == nil && relative != "." && relative != ".." && !filepath.IsAbs(relative) &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// HardenPrivateState rechecks the protected boundary on the three private
// namespace roots after the caller has exclusive ownership of the
// installation. Descendants inherit that boundary when they are created, and
// the roots are never walked here: existing content is checked once per
// policy version by RepairPrivateState after the window is up. Apps is
// intentionally excluded because installed application payloads have their
// own execution and sharing contracts.
func HardenPrivateState(layout Layout) error {
	return hardenPrivateState(layout, protectPrivateDirectoryRoot)
}

func hardenPrivateState(layout Layout, protectRoot privateRootProtector) error {
	return protectPrivateRoots(layout, protectRoot, "harden portable private directory", []string{
		layout.Sessions, layout.WebView, layout.Runtime,
	})
}

// EnsureDirectory creates one installation-local directory and rejects a
// link/reparse-point final component before a writer is allowed to use it.
func EnsureDirectory(path string, mode os.FileMode) error {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return errors.New("portable directory must be non-empty and absolute")
	}
	return ensurePortableDirectory(filepath.Clean(path), mode)
}

func ensurePortableDirectory(path string, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		return validatePortableDirectory(path, info)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return validatePortableDirectory(path, info)
}

func validatePortableDirectory(path string, info os.FileInfo) error {
	if !info.IsDir() {
		return fmt.Errorf("portable path is not a directory: %q", path)
	}
	if info.Mode()&os.ModeSymlink != 0 || isPortableReparsePoint(info) {
		return fmt.Errorf("portable directory is a link or reparse point: %q", path)
	}
	return nil
}
