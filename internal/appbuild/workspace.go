// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/sourcegit"
)

var refPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
var appPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type savedArtifact struct {
	Format string `json:"format"`
	Artifact
}

func Open(root string) (*Workspace, error) {
	return OpenContext(context.Background(), root)
}

func OpenContext(ctx context.Context, root string) (*Workspace, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("workspace root is required")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(absolute, 0700); err != nil {
		return nil, err
	}
	if err = realDirectory(absolute); err != nil {
		return nil, err
	}
	if err = securematerial.SyncDirectory(filepath.Dir(absolute)); err != nil {
		return nil, err
	}
	goTempRoot, err := managedGoTempRoot()
	if err != nil {
		return nil, err
	}
	sources, err := sourcegit.OpenContext(ctx, filepath.Join(absolute, "sources.git"))
	if err != nil {
		return nil, fmt.Errorf("open application source history: %w", err)
	}
	return &Workspace{root: absolute, sources: sources, write: securematerial.AtomicWrite, mkdirAll: os.MkdirAll, remove: os.RemoveAll, goRuntimeRoot: filepath.Join(goTempRoot, "go-toolchain")}, nil
}

func realDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("artifact directory is not a real directory")
	}
	return nil
}

func validateIdentity(owner, ref string, binding Binding) error {
	if owner == "" || len(owner) > 256 || !refPattern.MatchString(ref) {
		return fmt.Errorf("invalid artifact owner or reference")
	}
	if !appPattern.MatchString(binding.App) {
		return fmt.Errorf("invalid app alias")
	}
	if binding.MustNotExist {
		if binding.ActiveRevision != "" || binding.BaseVersion != "" {
			return fmt.Errorf("create binding contains an active base")
		}
	} else if binding.ActiveRevision == "" || binding.BaseVersion == "" {
		return fmt.Errorf("edit binding requires captured active revision and version")
	}
	return nil
}

func (w *Workspace) paths(a *Artifact) {
	dir := filepath.Join(w.root, a.Ref)
	a.TreeDir = filepath.Join(dir, "tree", a.Binding.App)
	a.DexPath = filepath.Join(dir, "package.qbox")
}

func (w *Workspace) reserve(ctx context.Context, a *Artifact) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := validateIdentity(a.Owner, a.Ref, a.Binding); err != nil {
		return err
	}
	if err := realDirectory(w.root); err != nil {
		return err
	}
	w.paths(a)
	a.TreeDir = ""
	// A fresh ref is the operation's reservation, also across processes.
	if err := os.Mkdir(filepath.Join(w.root, a.Ref), 0700); err != nil {
		return fmt.Errorf("reserve artifact: %w", err)
	}
	if err := securematerial.SyncDirectory(w.root); err != nil {
		return errors.Join(err, w.removeReservation(a.Ref))
	}
	return nil
}

func (w *Workspace) removeReservation(ref string) error {
	if err := w.remove(filepath.Join(w.root, ref)); err != nil {
		return fmt.Errorf("remove incomplete artifact: %w", err)
	}
	return nil
}

func (w *Workspace) removeIncomplete(a Artifact) error {
	var refErr error
	if a.Source != nil && a.Source.Commit != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		refErr = w.sources.RemoveRef(ctx, a.Ref, a.Source.Commit)
	}
	return errors.Join(refErr, w.removeReservation(a.Ref))
}

func (w *Workspace) save(ctx context.Context, a Artifact) error {
	_, err := w.saveStatus(ctx, a)
	return err
}

// A visible write is not necessarily durable when a final directory sync failed.
// Keep recovery trees in that case, even though publication itself succeeded.
func (w *Workspace) saveStatus(ctx context.Context, a Artifact) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	format := recordFormat
	if a.Source != nil {
		format = gitRecordFormat
	}
	raw, err := json.Marshal(savedArtifact{Format: format, Artifact: a})
	if err != nil {
		return false, err
	}
	path := filepath.Join(w.root, a.Ref, "record.json")
	if err = w.write(path, raw, maxRecordBytes); err != nil {
		actual, readErr := securematerial.ReadBounded(path, maxRecordBytes)
		if readErr != nil || !bytes.Equal(actual, raw) {
			return false, fmt.Errorf("save artifact: %w", err)
		}
		return false, nil
	}
	return true, nil
}

func (w *Workspace) Load(ctx context.Context, owner, ref string) (Artifact, error) {
	a, err := w.loadRecord(ctx, owner, ref)
	if err != nil {
		return Artifact{}, err
	}
	if a.Source == nil {
		return w.loadLegacy(ctx, a)
	}
	if err := w.attachSource(ctx, &a); err != nil {
		return Artifact{}, err
	}
	a.TreeDir = ""
	return a, checkContext(ctx)
}

func (w *Workspace) loadRecord(ctx context.Context, owner, ref string) (Artifact, error) {
	if err := checkContext(ctx); err != nil {
		return Artifact{}, err
	}
	if w == nil || owner == "" || !refPattern.MatchString(ref) {
		return Artifact{}, fmt.Errorf("invalid artifact reference")
	}
	dir := filepath.Join(w.root, ref)
	if err := realDirectory(dir); err != nil {
		return Artifact{}, err
	}
	path := filepath.Join(dir, "record.json")
	info, err := os.Lstat(path)
	if err != nil {
		return Artifact{}, err
	}
	if !info.Mode().IsRegular() {
		return Artifact{}, fmt.Errorf("artifact record is not a regular file")
	}
	raw, err := securematerial.ReadBounded(path, maxRecordBytes)
	if err != nil {
		return Artifact{}, err
	}
	var saved savedArtifact
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err = decoder.Decode(&saved); err != nil {
		return Artifact{}, err
	}
	if err = decoder.Decode(new(any)); err != io.EOF {
		return Artifact{}, fmt.Errorf("artifact record must contain one object")
	}
	a := saved.Artifact
	if (saved.Format != recordFormat && saved.Format != gitRecordFormat) || a.Ref != ref || a.Owner != owner {
		return Artifact{}, fmt.Errorf("artifact format or owner does not match")
	}
	if (saved.Format == gitRecordFormat) != (a.Source != nil) {
		return Artifact{}, fmt.Errorf("artifact source storage does not match its format")
	}
	if err = validateIdentity(a.Owner, a.Ref, a.Binding); err != nil {
		return Artifact{}, err
	}
	if a.Manifest.Name != a.Binding.App {
		return Artifact{}, fmt.Errorf("artifact app binding changed")
	}
	validState := a.Kind == "source" && a.State == "source" || a.Kind == "candidate" && (a.State == "invalid" || a.State == "ready" || a.State == "packed") || a.Kind == "draft" && a.State == "draft"
	if !validState || len(a.Files) > installer.MaxArchiveEntries {
		return Artifact{}, fmt.Errorf("invalid artifact state or file index")
	}
	if a.RequiresAuthoredIcon && (!a.Binding.MustNotExist || a.ForkedFrom != nil) || a.Kind == "draft" && a.Binding.MustNotExist && a.ForkedFrom == nil && !a.RequiresAuthoredIcon {
		return Artifact{}, fmt.Errorf("invalid authored draft provenance")
	}
	if a.State == "packed" || a.State == "source" {
		if !hashPattern.MatchString(a.PackageSHA256) || !a.Signature.Valid || !a.Signature.Present {
			return Artifact{}, fmt.Errorf("artifact has no verified package binding")
		}
	}
	previous := ""
	var ordinaryTotal, imagesTotal uint64
	for _, f := range a.Files {
		if err = validPath(f.Path); err != nil {
			return Artifact{}, err
		}
		if f.Path <= previous || !hashPattern.MatchString(f.SHA256) || f.Bytes < 0 {
			return Artifact{}, fmt.Errorf("invalid artifact file index")
		}
		if f.Role == containerImageRole {
			if err := validateContainerFile(a, f); err != nil {
				return Artifact{}, err
			}
			imagesTotal += uint64(f.Bytes)
		} else {
			if f.Role != "" || uint64(f.Bytes) > installer.MaxArchiveEntryBytes {
				return Artifact{}, fmt.Errorf("invalid source file role or size")
			}
			ordinaryTotal += uint64(f.Bytes)
		}
		previous = f.Path
	}
	if ordinaryTotal > installer.MaxArchiveExpandedBytes || imagesTotal > maxContainerImagesBytes {
		return Artifact{}, fmt.Errorf("artifact file index exceeds payload limits")
	}
	w.paths(&a)
	if _, err := os.Lstat(a.DexPath); errors.Is(err, os.ErrNotExist) {
		legacy := filepath.Join(dir, "package.qdex")
		if info, legacyErr := os.Lstat(legacy); legacyErr == nil && info.Mode().IsRegular() {
			a.DexPath = legacy
		}
	}
	if a.Source == nil {
		for _, path := range []string{filepath.Join(dir, "tree"), a.TreeDir} {
			if err = realDirectory(path); err != nil {
				return Artifact{}, err
			}
		}
	}
	return a, checkContext(ctx)
}

func (w *Workspace) Import(ctx context.Context, in SourceInput) (_ Artifact, resultErr error) {
	if !qdex.IsPackage(in.DexPath) {
		return Artifact{}, fmt.Errorf("source package must have a .qbox extension")
	}
	a := Artifact{Ref: in.Ref, Owner: in.Owner, Kind: "source", State: "source", Binding: in.Binding}
	if !hashPattern.MatchString(in.SHA256) || !in.Signature.Valid || !in.Signature.Present {
		return Artifact{}, fmt.Errorf("source requires a verified package")
	}
	if err := w.reserve(ctx, &a); err != nil {
		return Artifact{}, err
	}
	committed := false
	defer func() {
		if !committed {
			resultErr = errors.Join(resultErr, w.removeIncomplete(a))
		}
	}()
	if err := copyRegular(ctx, in.DexPath, a.DexPath, installer.MaxDexArchiveBytes); err != nil {
		return Artifact{}, err
	}
	stageRoot := filepath.Join(w.root, a.Ref, "extract")
	if err := w.mkdirAll(stageRoot, 0700); err != nil {
		return Artifact{}, err
	}
	defer os.Remove(stageRoot) // empty after the staged install rolls back
	extracted, err := installer.ExtractVerifiedPackage(ctx, a.DexPath, stageRoot, in.Signature, in.SHA256)
	if err != nil {
		return Artifact{}, err
	}
	defer extracted.Close()
	a.Manifest = extracted.Manifest
	if in.Binding.MustNotExist {
		if a.Manifest.Name != in.Binding.App || a.Manifest.FormatVersion != qdex.Version2 || a.Manifest.Package == nil || a.Manifest.Package.Source.Policy != "include" {
			return Artifact{}, fmt.Errorf("importing an uninstalled source requires a QBOX2 package with included sources")
		}
	} else if a.Manifest.Name != in.Binding.App || a.Manifest.Version != in.Binding.BaseVersion {
		return Artifact{}, fmt.Errorf("source manifest does not match active binding")
	}
	if err = ValidateManifest(a.Manifest); err != nil {
		return Artifact{}, err
	}
	a.TreeDir, a.PackageSHA256, a.Signature = extracted.Directory, in.SHA256, in.Signature
	files, err := scanArtifactTree(ctx, a)
	if err != nil {
		return Artifact{}, err
	}
	// The signed package stays byte-exact. Its temporary extraction is committed
	// directly to Git; importing no longer creates another permanent full tree.
	a.TreeDir = extracted.Directory
	a.Files, a.PackageSHA256, a.Signature = files, in.SHA256, in.Signature
	if err = w.persistSource(ctx, &a); err != nil {
		return Artifact{}, err
	}
	committed = true
	a.TreeDir = ""
	return a, nil
}

// Discard removes one complete artifact only when its durable owner matches.
// It is used to roll back host preparation if conversation publication fails.
func (w *Workspace) Discard(ctx context.Context, owner, ref string) error {
	release, err := w.sources.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	a, err := w.loadRecord(ctx, owner, ref)
	if err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := realDirectory(w.root); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(w.root, ref)); err != nil {
		return err
	}
	if a.Source != nil {
		return w.sources.RemoveRef(ctx, ref, a.Source.Commit)
	}
	return nil
}

// Seal records a package signed by API. No signing key enters this package.
func (w *Workspace) Seal(ctx context.Context, owner, ref string) (Artifact, error) {
	w.sealMu.Lock()
	defer w.sealMu.Unlock()
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return Artifact{}, err
	}
	// Packaging uses the same app lease. The publication lock then protects
	// against migration/discard through another Workspace or host process.
	releaseApp, err := w.sources.LockNamed(ctx, a.Binding.App)
	if err != nil {
		return Artifact{}, err
	}
	defer releaseApp()
	releaseStore, err := w.sources.Lock(ctx)
	if err != nil {
		return Artifact{}, err
	}
	defer releaseStore()
	a, err = w.loadRecord(ctx, owner, ref)
	if err != nil {
		return Artifact{}, err
	}
	if a.Source == nil {
		a, err = w.migrateLocked(ctx, a, map[string]bool{ref: true})
	} else {
		err = w.attachSource(ctx, &a)
		a.TreeDir = ""
	}
	if err != nil {
		return Artifact{}, err
	}
	if a.Kind != "candidate" || a.State != "ready" {
		return Artifact{}, fmt.Errorf("only a ready candidate can be sealed")
	}
	if err = verifySource(ctx, a); err != nil {
		return Artifact{}, err
	}
	sig, err := installer.VerifySignature(a.DexPath)
	if err != nil {
		return Artifact{}, err
	}
	if !sig.Present || !sig.Valid {
		return Artifact{}, fmt.Errorf("candidate package signature is invalid")
	}
	digest, _, err := digestRegular(ctx, a.DexPath, installer.MaxDexArchiveBytes)
	if err != nil {
		return Artifact{}, err
	}
	// A valid signature alone is insufficient: it could sign different source.
	if a.Manifest.FormatVersion == qdex.Version2 {
		manifest, verifyErr := verifyPlannedPackage(ctx, a)
		if verifyErr != nil {
			return Artifact{}, verifyErr
		}
		if !sameManifest(manifest, a.Manifest) {
			return Artifact{}, fmt.Errorf("signed package manifest differs from prepared candidate")
		}
	} else {
		stageRoot, err := os.MkdirTemp(filepath.Join(w.root, ref), "verify-")
		if err != nil {
			return Artifact{}, err
		}
		defer os.Remove(stageRoot)
		tx, err := installer.StageInstallVerified(a.DexPath, stageRoot, sig, digest)
		if err != nil {
			return Artifact{}, err
		}
		defer tx.Rollback()
		packedFiles, err := scanTree(ctx, tx.Result.InstallDir)
		if err != nil {
			return Artifact{}, err
		}
		if !reflect.DeepEqual(packedFiles, a.Files) {
			return Artifact{}, fmt.Errorf("signed package content differs from prepared candidate")
		}
		if !sameManifest(tx.Result.Manifest, a.Manifest) {
			return Artifact{}, fmt.Errorf("signed package manifest differs from prepared candidate")
		}
	}
	a.State, a.PackageSHA256, a.Signature = "packed", digest, sig
	durable, err := w.saveStatus(ctx, a)
	if err != nil {
		return Artifact{}, err
	}
	if durable {
		w.cleanupLegacyTree(a)
	}
	return a, nil
}
