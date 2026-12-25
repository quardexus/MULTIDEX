// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/atomicfs"
	"github.com/quardexus/multidex/internal/qdex"
)

// The private working directories an install creates under the modules
// directory are dot-prefixed and namespaced by app alias, so a later install of
// the same app can recognize what an interrupted one left behind.
const (
	stageDirInfix  = ".install-"
	backupDirInfix = ".backup-"
)

// Bounds for reclaiming those leftovers. Finishing an install must not turn
// into an unbounded directory walk, and an install running against the same
// portable modules directory from another machine must keep its own tree, so
// only trees older than any plausible in-flight install are reclaimed.
const (
	orphanScanEntries = 512
	orphanSweepLimit  = 32
	orphanMinAge      = time.Hour
)

// InstallTransaction keeps a fully extracted package separate from the live
// app until activation. Call Commit after the caller has registered the new
// module; otherwise Rollback restores the previous directory.
type InstallTransaction struct {
	Result     *Result
	modulesDir string
	stageRoot  string
	stageBase  string
	stagedDir  string
	installDir string
	backupDir  string
	backupBase string

	// Keep rooted handles to the directory tree that this transaction created.
	// The portable modules directory can be writable by another machine; rooted
	// operations prevent a junction/reparse-point swap from redirecting package
	// extraction or runtime-state writes outside that tree.
	modulesRoot *os.Root
	stagedRoot  *os.Root
	// packagePaths is the case-folded archive inventory. Runtime state may be
	// added beside the signed payload, but can never replace a package path.
	packagePaths map[string]string
	// runtimeStatePrepared means an explicit, identity-bound compatibility
	// source already populated the private stage. Activation must not then mix
	// in a second state snapshot from the superseded portable directory.
	runtimeStatePrepared bool
	// publisherContinuity is the host's account decision for this install:
	// the previous and the new author keys are attested to one Quardexus ID
	// account, so runtime state may cross from one key to the other.
	publisherContinuity *publisherContinuity
	activated           bool
	finished            bool
	qboxSelection       *qdex.TargetSelection
	installOptions      *InstallOptions
	sourceOnly          bool
}

// BackupRejectedError records a failed first rename, before activation. It is
// not by itself proof that a caller's surrounding lifecycle changes rolled
// back. Callers must finish rollback and separately verify their own state.
type BackupRejectedError struct {
	cause                 error
	installDir, backupDir string
	previous              os.FileInfo
}

func (e *BackupRejectedError) Error() string { return fmt.Sprintf("backup existing app: %v", e.cause) }
func (e *BackupRejectedError) Unwrap() error { return e.cause }

// PreviousInstallationUnchanged checks directory identity, not error text or
// mere path existence. Recheck after rollback; a peer may have changed the tree
// since the rejected rename. Payload identity must also be checked by callers.
func (e *BackupRejectedError) PreviousInstallationUnchanged() bool {
	if e == nil || e.previous == nil || !e.previous.IsDir() || e.previous.Mode()&os.ModeSymlink != 0 {
		return false
	}
	current := installedDirectoryIdentity(e.installDir)
	if current == nil || !os.SameFile(e.previous, current) {
		return false
	}
	_, err := os.Lstat(e.backupDir)
	return errors.Is(err, os.ErrNotExist)
}

func installedDirectoryIdentity(path string) os.FileInfo {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	// Windows Lstat may defer fetching the file ID until SameFile is called.
	// File.Stat captures it from the open handle now, before a rejected rename
	// or a peer replacement, then releases the handle before activation.
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	info, statErr := file.Stat()
	closeErr := file.Close()
	if statErr != nil || closeErr != nil || !info.IsDir() {
		return nil
	}
	return info
}

// StageInstall validates and extracts a package into a private directory on
// the same volume as the final app directory, without changing the live app.
func StageInstall(dexPath, modulesDir string) (*InstallTransaction, error) {
	return stagePackage(dexPath, modulesDir, nil, false)
}

func stagePackage(dexPath, modulesDir string, options *InstallOptions, sourceOnly bool) (*InstallTransaction, error) {
	if !filepath.IsAbs(modulesDir) {
		return nil, errors.New("modules directory must be absolute")
	}
	modulesRoot, err := openOrCreateRootNoFollow(modulesDir, 0755)
	if err != nil {
		return nil, fmt.Errorf("open rooted modules directory: %w", err)
	}
	keepModulesRoot := false
	defer func() {
		if !keepModulesRoot {
			_ = modulesRoot.Close()
		}
	}()

	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return nil, fmt.Errorf("preflight .qbox: %w", err)
	}
	r, err := zip.OpenReader(dexPath)
	if err != nil {
		return nil, fmt.Errorf("open .qbox: %w", err)
	}
	defer r.Close()
	if err := validateArchiveExpansion(r.File); err != nil {
		return nil, err
	}
	manifest, err := readManifest(r)
	if err != nil {
		return nil, err
	}
	if err := validateManifest(manifest); err != nil {
		return nil, err
	}
	var selection *qdex.TargetSelection
	if manifest.FormatVersion == qdex.Version2 {
		if options == nil {
			return nil, &AdmissionError{Code: "host_capabilities_required", Detail: "QBOX2 installation requires explicit install options"}
		}
		document, err := qdex.ReadPackageManifest(&r.Reader)
		if err != nil {
			return nil, err
		}
		if !sourceOnly {
			selection, err = admitQBOX2(document, *options)
			if err != nil {
				return nil, err
			}
		}
		if err := qdex.VerifyPackageArtifactsContext(options.Context, &r.Reader, document); err != nil {
			return nil, err
		}
	}

	stageBase, stageParent, err := mkdirTempRoot(modulesRoot, "."+manifest.Name+stageDirInfix)
	if err != nil {
		return nil, fmt.Errorf("create install staging directory: %w", err)
	}
	stageRoot := filepath.Join(modulesDir, stageBase)
	tx := &InstallTransaction{
		modulesDir:     modulesDir,
		stageRoot:      stageRoot,
		stageBase:      stageBase,
		stagedDir:      filepath.Join(stageRoot, manifest.Name),
		installDir:     filepath.Join(modulesDir, manifest.Name),
		packagePaths:   archivePathIndex(r.File),
		modulesRoot:    modulesRoot,
		qboxSelection:  selection,
		installOptions: options,
		sourceOnly:     sourceOnly,
	}
	cleanup := true
	defer func() {
		_ = stageParent.Close()
		if cleanup {
			if tx.stagedRoot != nil {
				_ = tx.stagedRoot.Close()
			}
			_ = modulesRoot.RemoveAll(stageBase)
		}
	}()

	if err := stageParent.Mkdir(manifest.Name, 0755); err != nil {
		return nil, fmt.Errorf("create staged app directory: %w", err)
	}
	tx.stagedRoot, err = openPinnedChildRoot(stageParent, manifest.Name)
	if err != nil {
		return nil, fmt.Errorf("pin staged app directory: %w", err)
	}
	if err := extractAll(r, tx.stagedRoot); err != nil {
		return nil, fmt.Errorf("extract: %w", err)
	}
	var command string
	var launch *ResolvedLaunch
	if selection != nil {
		if err := options.Context.Err(); err != nil {
			return nil, err
		}
		launch, err = resolveQBOX2Launch(selection, tx.stagedDir, *options)
		if err != nil {
			return nil, err
		}
		if err := prepareQBOX2Executable(selection, tx.stagedRoot); err != nil {
			return nil, err
		}
		if launch != nil {
			command = launch.Executable
		}
	} else if !sourceOnly {
		command, _, err = InstalledCommand(manifest, tx.stagedDir)
		if err != nil {
			return nil, err
		}
		if err := prepareExtractedExecutable(manifest, tx.stagedRoot); err != nil {
			return nil, err
		}
	}
	tx.Result = &Result{
		Manifest:         *manifest,
		InstallDir:       tx.stagedDir,
		Command:          command,
		IsWebOnly:        selection != nil && launch == nil || selection == nil && manifest.Index != "" && manifest.Executable == nil && manifest.Command == "",
		StructuredLaunch: launch,
	}
	if selection != nil {
		tx.Result.ExecutionTarget = selection.Target
	}
	cleanup = false
	keepModulesRoot = true
	return tx, nil
}

func mkdirTempRoot(parent *os.Root, prefix string) (string, *os.Root, error) {
	for range 128 {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", nil, err
		}
		name := fmt.Sprintf("%s%x", prefix, nonce)
		if err := parent.Mkdir(name, 0700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", nil, err
		}
		root, err := openPinnedChildRoot(parent, name)
		if err != nil {
			_ = parent.RemoveAll(name)
			return "", nil, err
		}
		return name, root, nil
	}
	return "", nil, errors.New("could not reserve a unique rooted temporary directory")
}

func openPinnedChildRoot(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("root target is not a plain directory")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(before, after) {
		_ = root.Close()
		return nil, errors.New("root target changed while it was opened")
	}
	return root, nil
}

// installationRoot is the folder Multidex runs from. What is above it belongs to
// the person and may be a link; nothing below it is followed.
var installationRoot atomic.Pointer[string]

// SetInstallationRoot names that folder; the host does it once at its start.
func SetInstallationRoot(dir string) {
	if dir = filepath.Clean(dir); filepath.IsAbs(dir) {
		installationRoot.Store(&dir)
	}
}

// rootAnchor splits a folder into the part that may contain links and the rest.
func rootAnchor(abs string) (anchor, relative string, err error) {
	if installation := installationRoot.Load(); installation != nil {
		if below, err := filepath.Rel(*installation, abs); err == nil && filepath.IsLocal(below) {
			if info, err := os.Stat(*installation); err == nil && info.IsDir() {
				return *installation, below, nil
			}
		}
	}
	anchor = filepath.VolumeName(abs) + string(filepath.Separator)
	relative, err = filepath.Rel(anchor, abs)
	return anchor, relative, err
}

func openOrCreateRootNoFollow(name string, perm os.FileMode) (*os.Root, error) {
	return openRootNoFollow(name, perm, true)
}

func openExistingRootNoFollow(name string) (*os.Root, error) {
	return openRootNoFollow(name, 0, false)
}

func openRootNoFollow(name string, perm os.FileMode, create bool) (*os.Root, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	anchor, relative, err := rootAnchor(filepath.Clean(abs))
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, err
	}
	if relative == "." {
		return root, nil
	}
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		if _, statErr := root.Lstat(component); errors.Is(statErr, os.ErrNotExist) {
			if !create {
				_ = root.Close()
				return nil, statErr
			}
			if mkdirErr := root.Mkdir(component, perm); mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
				_ = root.Close()
				return nil, mkdirErr
			}
		} else if statErr != nil {
			_ = root.Close()
			return nil, statErr
		}
		child, openErr := openPinnedChildRoot(root, component)
		_ = root.Close()
		if openErr != nil {
			return nil, openErr
		}
		root = child
	}
	return root, nil
}

// StageInstallVerified revalidates the exact private package snapshot at the
// extraction boundary and binds it to the publisher admitted by the caller.
// It is intended for security-sensitive installers that already made the
// source path private/immutable before the initial trust decision.
func StageInstallVerified(dexPath, modulesDir string, expected SigResult, expectedSHA256 string) (*InstallTransaction, error) {
	return stageInstallVerified(dexPath, modulesDir, expected, expectedSHA256, nil)
}

func StageInstallVerifiedWithOptions(dexPath, modulesDir string, expected SigResult, expectedSHA256 string, options InstallOptions) (*InstallTransaction, error) {
	options = frozenInstallOptions(options)
	return stageInstallVerified(dexPath, modulesDir, expected, expectedSHA256, &options)
}

func stageInstallVerified(dexPath, modulesDir string, expected SigResult, expectedSHA256 string, options *InstallOptions) (*InstallTransaction, error) {
	return stagePackageVerified(dexPath, modulesDir, expected, expectedSHA256, options, false)
}

func stagePackageVerified(dexPath, modulesDir string, expected SigResult, expectedSHA256 string, options *InstallOptions, sourceOnly bool) (*InstallTransaction, error) {
	if options != nil {
		if err := options.Context.Err(); err != nil {
			return nil, err
		}
	}
	before, err := hashDexArchive(dexPath)
	if err != nil {
		return nil, fmt.Errorf("hash package snapshot before extraction: %w", err)
	}
	if expectedSHA256 == "" || before != expectedSHA256 {
		return nil, fmt.Errorf("package snapshot digest changed before extraction")
	}
	actual, err := VerifySignature(dexPath)
	if err != nil {
		return nil, fmt.Errorf("reverify package snapshot before extraction: %w", err)
	}
	if !actual.Present || !actual.Valid || !expected.Present || !expected.Valid ||
		actual.AuthorKey != expected.AuthorKey || actual.Fingerprint != expected.Fingerprint {
		return nil, fmt.Errorf("package snapshot identity changed before extraction")
	}
	tx, err := stagePackage(dexPath, modulesDir, options, sourceOnly)
	if err != nil {
		return nil, err
	}
	after, hashErr := hashDexArchive(dexPath)
	if hashErr != nil || after != expectedSHA256 {
		_ = tx.Rollback()
		if hashErr != nil {
			return nil, fmt.Errorf("rehash package snapshot after extraction: %w", hashErr)
		}
		return nil, fmt.Errorf("package snapshot digest changed during extraction")
	}
	return tx, nil
}

// Activate atomically swaps the staged app into its final alias. The old app
// remains in a private backup until Commit. Callers upgrading a package that
// declares runtime.state_files must quiesce the old process first; the copy is
// content-stability checked and fails closed if state changes under it.
func (tx *InstallTransaction) Activate() error {
	if tx == nil || tx.Result == nil {
		return errors.New("invalid install transaction")
	}
	if tx.sourceOnly {
		return errors.New("source extraction cannot activate an application")
	}
	if tx.modulesRoot == nil || tx.stagedRoot == nil {
		return errors.New("install transaction has no rooted staging handles")
	}
	if tx.finished || tx.activated {
		return errors.New("install transaction is no longer staged")
	}
	if tx.installOptions != nil {
		if err := tx.installOptions.Context.Err(); err != nil {
			return err
		}
	}

	if _, err := os.Lstat(tx.installDir); err == nil {
		previous := installedDirectoryIdentity(tx.installDir)
		if !tx.runtimeStatePrepared {
			if err := tx.preserveDeclaredRuntimeState(); err != nil {
				return err
			}
		}
		backupBase, backupRoot, err := mkdirTempRoot(tx.modulesRoot, "."+tx.Result.Manifest.Name+backupDirInfix)
		if err != nil {
			return fmt.Errorf("reserve install backup: %w", err)
		}
		_ = backupRoot.Close()
		if err := tx.modulesRoot.Remove(backupBase); err != nil {
			return fmt.Errorf("prepare install backup: %w", err)
		}
		backup := filepath.Join(tx.modulesDir, backupBase)
		if err := renameInstallPath(tx.installDir, backup); err != nil {
			return &BackupRejectedError{cause: err, installDir: tx.installDir, backupDir: backup, previous: previous}
		}
		tx.backupDir = backup
		tx.backupBase = backupBase
		// A rename keeps the old times, and the sweep must see a fresh backup.
		now := time.Now()
		_ = tx.modulesRoot.Chtimes(backupBase, now, now)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect existing app: %w", err)
	}

	if err := renameInstallPath(tx.stagedDir, tx.installDir); err != nil {
		activateErr := fmt.Errorf("activate staged app: %w", err)
		if tx.backupDir != "" {
			if restoreErr := renameInstallPath(tx.backupDir, tx.installDir); restoreErr != nil {
				return errors.Join(activateErr, fmt.Errorf("restore previous app: %w", restoreErr))
			}
			tx.backupDir = ""
		}
		return activateErr
	}
	tx.activated = true
	tx.Result.InstallDir = tx.installDir
	if tx.qboxSelection != nil {
		launch, err := resolveQBOX2Launch(tx.qboxSelection, tx.installDir, *tx.installOptions)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		tx.Result.StructuredLaunch = launch
		tx.Result.Command = ""
		if launch != nil {
			tx.Result.Command = launch.Executable
		}
		return nil
	}
	command, _, err := InstalledCommand(&tx.Result.Manifest, tx.installDir)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	tx.Result.Command = command
	return nil
}

// renameInstallPath keeps activation atomic and delegates the platform-specific
// bounded Windows/SMB behavior to atomicfs.
func renameInstallPath(oldPath, newPath string) error {
	return atomicfs.Rename(oldPath, newPath)
}

// Commit makes an activated install permanent and removes its backup.
func (tx *InstallTransaction) Commit() {
	if tx == nil || tx.finished || !tx.activated {
		return
	}
	tx.closeStagedRoot()
	if tx.backupDir != "" {
		tx.removeWorkingDir(tx.backupBase, "install backup")
	}
	tx.removeWorkingDir(tx.stageBase, "install staging directory")
	tx.sweepOrphanedWorkingDirs()
	tx.closeModulesRoot()
	tx.finished = true
}

// Rollback removes the staged/new app and restores the previous directory.
func (tx *InstallTransaction) Rollback() error {
	if tx == nil || tx.finished {
		return nil
	}
	var errs []error
	tx.closeStagedRoot()
	if tx.activated {
		if err := removeTree(tx.modulesRoot, tx.Result.Manifest.Name); err != nil {
			errs = append(errs, fmt.Errorf("remove activated app: %w", err))
		}
	}
	if tx.backupDir != "" {
		if err := renameInstallPath(tx.backupDir, tx.installDir); err != nil {
			errs = append(errs, fmt.Errorf("restore previous app: %w", err))
		}
	}
	if err := removeTree(tx.modulesRoot, tx.stageBase); err != nil {
		errs = append(errs, fmt.Errorf("remove install staging directory: %w", err))
	}
	tx.sweepOrphanedWorkingDirs()
	if len(errs) == 0 {
		tx.closeModulesRoot()
		tx.finished = true
	}
	return errors.Join(errs...)
}

// removeWorkingDir discards one of the installer's private trees. The rooted
// removal keeps a junction swap under a portable modules directory from
// redirecting the delete outside that tree. A failure only leaks disk space, so
// it is reported rather than propagated: the install itself already decided its
// own outcome.
func (tx *InstallTransaction) removeWorkingDir(base, what string) {
	if base == "" || tx.modulesRoot == nil {
		return
	}
	if err := removeTree(tx.modulesRoot, base); err != nil {
		log.Printf("Warning: could not remove %s %s: %v", what, filepath.Join(tx.modulesDir, base), err)
	}
}

// sweepOrphanedWorkingDirs reclaims staging and backup trees that earlier
// interrupted installs of this app left under the modules directory. Nothing
// else prunes them, so each install pays for a bounded pass and the next one
// picks up whatever this one did not reach.
func (tx *InstallTransaction) sweepOrphanedWorkingDirs() {
	if tx.modulesRoot == nil || tx.Result == nil {
		return
	}
	name := tx.Result.Manifest.Name
	prefixes := []string{"." + name + stageDirInfix}
	// While the app itself is missing, a backup is the only copy of its data.
	if _, err := tx.modulesRoot.Lstat(name); err == nil {
		prefixes = append(prefixes, "."+name+backupDirInfix)
	}
	dirs, err := installWorkingDirs(tx.modulesRoot, orphanScanEntries, prefixes...)
	if err != nil {
		log.Printf("Warning: could not list %s to reclaim leftover install directories: %v", tx.modulesDir, err)
		return
	}
	swept := 0
	for _, dir := range dirs {
		if swept >= orphanSweepLimit {
			return
		}
		// This transaction's own trees are handled by Commit/Rollback, which
		// report their failures with the outcome that produced them.
		if dir.Name() == tx.stageBase || dir.Name() == tx.backupBase || time.Since(dir.ModTime()) < orphanMinAge {
			continue
		}
		swept++
		tx.removeWorkingDir(dir.Name(), "leftover install directory")
	}
}

// installWorkingDirs lists the installer's private trees, newest first, among
// the first limit entries of the modules directory; a limit of 0 means all.
func installWorkingDirs(root *os.Root, limit int, prefixes ...string) ([]os.FileInfo, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var found []os.FileInfo
	for _, entry := range entries {
		// Anything that is not a plain directory is not a tree this installer
		// created.
		if !entry.IsDir() || !isInstallWorkingDir(entry.Name(), prefixes) {
			continue
		}
		// Go 1.25.0 looks for entry.Info of a rooted folder in the current directory.
		if info, err := root.Lstat(entry.Name()); err == nil {
			found = append(found, info)
		}
	}
	slices.SortFunc(found, func(a, b os.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	return found, nil
}

// InterruptedInstalls names the apps whose previous version an install left aside.
func InterruptedInstalls(modulesDir string) ([]string, error) {
	entries, err := os.ReadDir(modulesDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if name, _, ok := strings.Cut(strings.TrimPrefix(entry.Name(), "."), backupDirInfix); ok && entry.IsDir() && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// RestoreInterruptedInstall puts back the app that an interrupted install moved
// aside, when its signature is the one the host has on record. New files that
// were already in place, but never got onto that record, give way to it. It
// reports whether it did.
func RestoreInterruptedInstall(modulesDir, name, authorKey string, revision [sha256.Size]byte) (bool, error) {
	root, err := openExistingRootNoFollow(modulesDir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	backups, err := installWorkingDirs(root, 0, "."+name+backupDirInfix)
	if err != nil || len(backups) == 0 {
		return false, err
	}
	recorded := func(folder string) error {
		source, err := openPinnedChildRoot(root, folder)
		if err != nil {
			return err
		}
		defer source.Close()
		_, err = readVerifiedInstalledFileRoot(source, "manifest.json", MaxManifestBytes, &installedFileExpectation{authorKey: authorKey, signatureDigest: revision})
		return err
	}
	unrecorded := ""
	if _, err := root.Lstat(name); err == nil {
		var unread *fs.PathError
		if err := recorded(name); err == nil || errors.As(err, &unread) && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		unrecorded = name
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	live := filepath.Join(modulesDir, name)
	for _, backup := range backups {
		if recorded(backup.Name()) != nil {
			continue
		}
		if unrecorded != "" {
			aside, reserved, err := mkdirTempRoot(root, "."+name+stageDirInfix)
			if err != nil {
				return false, err
			}
			_ = reserved.Close()
			if err := errors.Join(root.Remove(aside), renameInstallPath(live, filepath.Join(modulesDir, aside))); err != nil {
				return false, err
			}
			unrecorded = aside
		}
		if err := renameInstallPath(filepath.Join(modulesDir, backup.Name()), live); err != nil {
			if unrecorded != "" {
				err = errors.Join(err, renameInstallPath(filepath.Join(modulesDir, unrecorded), live))
			}
			return false, err
		}
		if unrecorded != "" {
			_ = removeTree(root, unrecorded) // what stays is swept with other old leftovers
		}
		return true, nil
	}
	return false, nil
}

func isInstallWorkingDir(name string, prefixes []string) bool {
	for _, prefix := range prefixes {
		// The nonce the creator appends must be present; a bare prefix is not a
		// directory this installer reserved.
		if len(name) > len(prefix) && strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func (tx *InstallTransaction) closeStagedRoot() {
	if tx != nil && tx.stagedRoot != nil {
		_ = tx.stagedRoot.Close()
		tx.stagedRoot = nil
	}
}

func (tx *InstallTransaction) closeModulesRoot() {
	if tx != nil && tx.modulesRoot != nil {
		_ = tx.modulesRoot.Close()
		tx.modulesRoot = nil
	}
}
