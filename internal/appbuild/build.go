// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	esbuild "github.com/evanw/esbuild/pkg/api"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/installer"
)

// ValidateManifest checks package-relative authoring paths. Existing executable
// and script launch contracts remain host-owned; importing sources never runs
// a package command or a build script.
func ValidateManifest(m installer.Manifest) error {
	return validateAuthoringManifest(m, false)
}

func validateAuthoringManifest(m installer.Manifest, planned bool) error {
	if m.Runtime.GoBuild != nil {
		if err := installer.ValidateGoBuildRecipe(m.Runtime.GoBuild); err != nil {
			return err
		}
	}
	if !planned && m.Package == nil && len(m.Executable) == 0 && m.Command == "" && (!m.Frontend || m.Index == "") {
		return fmt.Errorf("a static web package requires a frontend entrypoint")
	}
	if m.Index != "" {
		if err := validPath(m.Index); err != nil {
			return fmt.Errorf("invalid web entrypoint: %w", err)
		}
	}
	if m.Icon != "" {
		if err := validPath(m.Icon); err != nil {
			return fmt.Errorf("invalid icon path: %w", err)
		}
	}
	seen := map[string]bool{}
	for target, output := range m.Executable {
		if target != "windows" && target != "linux" && target != "darwin" {
			return fmt.Errorf("unsupported executable platform %q", target)
		}
		if err := validPath(output); err != nil {
			return fmt.Errorf("invalid executable path: %w", err)
		}
		key := strings.ToLower(output)
		if seen[key] || !editablePath(output) || strings.HasSuffix(key, ".go") || key == "go.mod" || key == "go.sum" || output == m.Index || output == m.Icon && strings.ContainsAny(m.Icon, "/.") {
			return fmt.Errorf("executable output must be a distinct generated file: %s", output)
		}
		seen[key] = true
	}
	return nil
}

// Every rejection here is decided by the request and the immutable base alone.
func validateChanges(changes []Change, base *Artifact) error {
	if err := checkChanges(changes, base); err != nil {
		var rejection *ChangeError
		if errors.As(err, &rejection) {
			return err
		}
		return &ChangeError{Err: err, Detail: &ChangeDiagnostic{Code: "invalid_changes"}}
	}
	return nil
}

func checkChanges(changes []Change, base *Artifact) error {
	return checkChangesBudget(changes, base, MaxChangeBytes)
}

func checkChangesBudget(changes []Change, base *Artifact, textLimit int) error {
	if len(changes) > MaxChanges {
		return fmt.Errorf("at most %d file changes are supported", MaxChanges)
	}
	textBytes := 0
	seen := map[string]bool{}
	// Windows aliases must not bypass the expected-file hash by changing case.
	existingNames := map[string]string{}
	if base != nil {
		for _, f := range base.Files {
			path := f.Path
			for path != "." {
				existingNames[strings.ToLower(path)] = path
				path = filepath.ToSlash(filepath.Dir(filepath.FromSlash(path)))
			}
		}
	}
	for _, change := range changes {
		if err := validPath(change.Path); err != nil {
			return invalidChange(change.Path, err.Error())
		}
		if !editablePath(change.Path) || base != nil && executablePath(base.Manifest, change.Path) {
			return invalidChange(change.Path, "host metadata and compiled executables cannot be changed as source")
		}
		key := strings.ToLower(change.Path)
		if seen[key] {
			return invalidChange(change.Path, "duplicate file change: "+change.Path)
		}
		seen[key] = true
		name := change.Path
		for name != "." {
			if found, ok := existingNames[strings.ToLower(name)]; ok && found != name {
				return invalidChange(change.Path, "file path case differs from captured source: "+change.Path)
			}
			existingNames[strings.ToLower(name)] = name
			name = filepath.ToSlash(filepath.Dir(filepath.FromSlash(name)))
		}
		texts := []*string{change.Content, change.Search, change.Replacement}
		for i := range change.Edits {
			texts = append(texts, &change.Edits[i].Search, change.Edits[i].Replacement)
		}
		for _, text := range texts {
			if text != nil {
				if !utf8.ValidString(*text) || strings.ContainsRune(*text, 0) {
					return invalidChange(change.Path, "changes must contain UTF-8 text without NUL")
				}
				textBytes += len(*text)
				if textBytes > textLimit {
					return invalidChange(change.Path, fmt.Sprintf("changed text exceeds %d bytes", textLimit))
				}
			}
		}
		switch change.Op {
		case "write":
			if change.Content == nil || change.Search != nil || change.Replacement != nil || change.Edits != nil {
				return invalidChange(change.Path, "write requires only content")
			}
		case "replace":
			if change.Content != nil {
				return invalidChange(change.Path, "replace cannot contain content")
			}
			if change.Edits != nil {
				if len(change.Edits) == 0 || change.Search != nil || change.Replacement != nil {
					return invalidChange(change.Path, "replace requires either search/replacement or nonempty edits, not both")
				}
				for i, edit := range change.Edits {
					if edit.Search == "" || edit.Replacement == nil {
						return &ChangeError{Err: fmt.Errorf("each replacement requires nonempty search and an explicit replacement"), Detail: &ChangeDiagnostic{Code: "invalid_changes", Path: change.Path, EditIndex: offsetPointer(i)}}
					}
				}
			} else if change.Search == nil || *change.Search == "" || change.Replacement == nil {
				return invalidChange(change.Path, "replace requires nonempty search and an explicit replacement")
			}
		case "delete":
			if change.Content != nil || change.Search != nil || change.Replacement != nil || change.Edits != nil {
				return invalidChange(change.Path, "delete cannot contain text")
			}
		default:
			return invalidChange(change.Path, fmt.Sprintf("unknown file operation %q", change.Op))
		}
		var file File
		exists := false
		if base != nil {
			file, exists = fileByPath(*base, change.Path)
		}
		if exists {
			if !hashPattern.MatchString(change.ExpectedSHA256) || file.SHA256 != change.ExpectedSHA256 {
				return &ChangeError{Err: fmt.Errorf("expected file hash differs from source: %s", change.Path), Detail: &ChangeDiagnostic{Code: "file_hash_mismatch", Path: change.Path, ExpectedSHA256: change.ExpectedSHA256, ActualSHA256: file.SHA256}}
			}
			if !file.Text && change.Op != "delete" {
				return invalidChange(change.Path, "text operation cannot replace a binary source")
			}
		} else if change.Op != "write" || change.ExpectedSHA256 != "" {
			return invalidChange(change.Path, "expected source file does not exist: "+change.Path)
		}
	}
	return nil
}

func (w *Workspace) Build(ctx context.Context, in BuildRequest) (BuildResult, error) {
	return w.prepare(ctx, in, false)
}

// Stage saves an immutable source draft without validation, compilation or
// packaging. The same edit preflight and source-integrity rules apply as Build.
func (w *Workspace) Stage(ctx context.Context, in BuildRequest) (BuildResult, error) {
	return w.prepare(ctx, in, true)
}

func (w *Workspace) prepare(ctx context.Context, in BuildRequest, stage bool) (result BuildResult, resultErr error) {
	if in.Execution != nil {
		var err error
		in.Manifest, err = PlannedDraftManifest(in.Manifest, *in.Execution)
		if err != nil {
			return BuildResult{}, err
		}
	} else if in.Manifest.Package != nil || in.Manifest.FormatVersion == "2.0" {
		return BuildResult{}, fmt.Errorf("rebuilding QBOX2 requires a ready project plan")
	} else {
		in.Manifest.FormatVersion = "1.0"
	}
	if err := checkContext(ctx); err != nil {
		return BuildResult{}, err
	}
	if err := validateIdentity(in.Owner, in.Ref, in.Binding); err != nil {
		return BuildResult{}, err
	}
	if in.Manifest.Name != in.Binding.App {
		return BuildResult{}, fmt.Errorf("candidate manifest does not match app binding")
	}
	if err := validateAuthoringManifest(in.Manifest, in.Execution != nil); err != nil {
		return BuildResult{}, err
	}
	var base *Artifact
	if in.BaseRef != "" && in.ForkRef != "" {
		return BuildResult{}, fmt.Errorf("base_ref and fork_ref are mutually exclusive")
	}
	sourceRef := in.BaseRef
	if in.ForkRef != "" {
		if !in.Binding.MustNotExist || in.Binding.BaseVersion != "" || in.Binding.ActiveRevision != "" {
			return BuildResult{}, fmt.Errorf("a fork requires a new independent app binding")
		}
		sourceRef = in.ForkRef
	}
	if sourceRef != "" {
		loaded, err := w.Load(ctx, in.Owner, sourceRef)
		if err != nil {
			return BuildResult{}, err
		}
		if in.ForkRef != "" && loaded.Binding.App == in.Binding.App {
			return BuildResult{}, fmt.Errorf("a fork requires a different app alias")
		}
		if in.ForkRef == "" && loaded.Binding != in.Binding {
			return BuildResult{}, fmt.Errorf("candidate binding differs from source")
		}
		if err := verifySource(ctx, loaded); err != nil {
			return BuildResult{}, err
		}
		base = &loaded
	} else if !in.Binding.MustNotExist {
		return BuildResult{}, fmt.Errorf("edit requires a source reference")
	}
	validate := validateChanges
	if in.generatedDependencyLocks {
		if !stage || in.Execution == nil {
			return BuildResult{}, fmt.Errorf("generated dependency locks require an internal draft operation")
		}
		allowed := map[string]bool{}
		for _, name := range dependencyLockNames(in.Execution.Spec.ProfileID) {
			allowed[name] = true
		}
		for _, change := range in.Changes {
			if !allowed[change.Path] || change.Op != "write" || change.Content == nil || len(*change.Content) > 4<<20 {
				return BuildResult{}, fmt.Errorf("invalid generated dependency lock")
			}
		}
		validate = func(changes []Change, base *Artifact) error { return checkChangesBudget(changes, base, 8<<20) }
	}
	if err := validate(in.Changes, base); err != nil {
		return BuildResult{}, err
	}
	// A newly introduced recipe cannot turn an authored file into a compiler
	// output, including a path created in this same change list.
	for _, change := range in.Changes {
		if executablePath(in.Manifest, change.Path) {
			return BuildResult{}, invalidChange(change.Path, "compiled executables cannot be changed as source: "+change.Path)
		}
	}
	if base != nil {
		for _, file := range base.Files {
			if executablePath(in.Manifest, file.Path) && !executablePath(base.Manifest, file.Path) {
				return BuildResult{}, invalidChange(file.Path, "new executable output collides with an authored source file: "+file.Path)
			}
		}
	}
	// Resolve every replacement against the immutable base before reserving a
	// candidate or touching the working tree. No rejected batch is half-applied.
	prepared, err := prepareChanges(ctx, in.Changes, base)
	if err != nil {
		return BuildResult{}, err
	}
	a := Artifact{Ref: in.Ref, Owner: in.Owner, ParentRef: in.BaseRef, Kind: "candidate", State: "ready", Binding: in.Binding, Manifest: in.Manifest}
	if in.Execution != nil {
		execCopy := *in.Execution
		if len(execCopy.Spec.PreserveTargets) > 0 && execCopy.PreserveBase == nil && base != nil && base.Ref == execCopy.Spec.BaseRef {
			execCopy.PreserveBase = base
		}
		in.Execution = &execCopy
		spec := in.Execution.Spec
		spec.Targets = append([]string(nil), spec.Targets...)
		spec.PreserveTargets = append([]string(nil), spec.PreserveTargets...)
		a.BuildSpec = &spec
	}
	if stage {
		a.Kind, a.State = "draft", "draft"
	}
	if base != nil {
		a.RequiresAuthoredIcon = base.RequiresAuthoredIcon
		a.ForkedFrom = base.ForkedFrom
		if in.ForkRef != "" {
			a.ForkedFrom = &ForkOrigin{App: base.Binding.App, Version: base.Manifest.Version, Ref: base.Ref}
			a.RequiresAuthoredIcon = false
		}
	}
	if stage && a.Binding.MustNotExist && a.ForkedFrom == nil {
		a.RequiresAuthoredIcon = true
	}
	if err := w.reserve(ctx, &a); err != nil {
		return BuildResult{}, err
	}
	// Until its record is saved, the fresh directory is this call's own
	// reservation; no failure may leave an orphan without record.json.
	settled := false
	defer func() {
		if settled {
			return
		}
		result = BuildResult{}
		if cleanupErr := w.removeIncomplete(a); cleanupErr != nil {
			// A leftover directory is no longer "nothing was created", so the
			// rejection must not stay classified as a correctable change error.
			if errors.Is(resultErr, ErrInvalidChanges) {
				resultErr = fmt.Errorf("%s; %w", resultErr.Error(), cleanupErr)
			} else {
				resultErr = errors.Join(resultErr, cleanupErr)
			}
		}
	}()
	release, err := w.sources.LockNamed(ctx, a.Binding.App)
	if err != nil {
		return BuildResult{}, err
	}
	defer release()
	restoreBase := base
	if in.ForkRef != "" {
		a.TreeDir, err = w.materializeWorking(ctx, a.Binding.App, base)
		restoreBase = nil
	} else {
		a.TreeDir, err = w.checkoutWorking(ctx, a.Binding.App, base)
	}
	if err != nil {
		return BuildResult{}, err
	}
	defer func() {
		if resultErr == nil && a.State != "invalid" {
			return
		}
		// The immutable base remains readable even if cancellation interrupts
		// rollback. A later checkout repairs the same working copy completely.
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := w.checkoutWorking(restoreCtx, a.Binding.App, restoreBase); err != nil && resultErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore source working copy: %w", err))
		}
	}()
	for _, change := range prepared {
		target := filepath.Join(a.TreeDir, filepath.FromSlash(change.Path))
		var err error
		switch change.Op {
		case "delete":
			err = os.Remove(target)
		case "write", "replace":
			err = writeFile(ctx, target, change.content, false)
		}
		if err != nil {
			return BuildResult{}, err
		}
		if err = checkContext(ctx); err != nil {
			return BuildResult{}, err
		}
	}
	if base != nil {
		for _, output := range base.Manifest.Executable {
			if !executablePath(in.Manifest, output) {
				if err := os.Remove(filepath.Join(a.TreeDir, filepath.FromSlash(output))); err != nil && !errors.Is(err, os.ErrNotExist) {
					return BuildResult{}, err
				}
			}
		}
	}
	if in.Execution != nil {
		if err := removePlannedOutputs(a.TreeDir); err != nil {
			return BuildResult{}, err
		}
		if err := writePlannedProjectRecipe(ctx, a, *in.Execution); err != nil {
			return BuildResult{}, err
		}
	}
	raw, err := json.MarshalIndent(in.Manifest, "", "  ")
	if err != nil {
		return BuildResult{}, err
	}
	if int64(len(raw)) > installer.MaxManifestBytes {
		return BuildResult{}, fmt.Errorf("candidate manifest exceeds installer limit")
	}
	if err = writeFile(ctx, filepath.Join(a.TreeDir, "manifest.json"), raw, false); err != nil {
		return BuildResult{}, err
	}
	// Reuse the package's actual normalization/validation, including module kind.
	if in.Execution == nil {
		manifest, readErr := installer.ReadInstalledManifest(a.TreeDir)
		if readErr != nil {
			return BuildResult{}, readErr
		}
		a.Manifest = *manifest
	}
	a.Files, err = scanArtifactTree(ctx, a)
	if err != nil {
		return BuildResult{}, err
	}
	if in.Execution == nil && !stage && base != nil && base.Kind != "draft" && in.ForkRef == "" && (!in.ExplicitVersion || base.Manifest.Version == a.Manifest.Version) && sameAuthoredContent(*base, a) && !(base.State == "invalid" && (len(a.Manifest.Executable) > 0 || managedNodeEntrypoint(a.Manifest) != "" || base.RequiresAuthoredIcon)) {
		if _, err = w.checkoutWorking(ctx, a.Binding.App, base); err != nil {
			return BuildResult{}, err
		}
		// Only our fresh, unpublished directory is removed; the base is immutable.
		settled = true
		if err = w.removeReservation(a.Ref); err != nil {
			return BuildResult{}, err
		}
		return BuildResult{Artifact: *base, NoChange: true}, nil
	}
	if stage {
		if err = w.persistSource(ctx, &a); err != nil {
			return BuildResult{}, err
		}
		settled = true
		a.TreeDir = ""
		return BuildResult{Artifact: a}, nil
	}
	a.Diagnostics = validateCandidate(ctx, a)
	if in.Execution == nil && len(a.Diagnostics) == 0 {
		a.Diagnostics = append(a.Diagnostics, validateManagedNodeCandidate(a, exec.LookPath)...)
	}
	if a.RequiresAuthoredIcon {
		icon, exists := fileByPath(a, "icon.svg")
		if a.Manifest.Icon != "icon.svg" || !exists || !icon.Text || icon.Bytes == 0 {
			a.Diagnostics = append(a.Diagnostics, Diagnostic{Code: "invalid_icon", Path: "icon.svg", Message: "A new authored application requires its own nonempty icon.svg before building."})
		}
	}
	if in.Execution != nil && len(a.Diagnostics) == 0 {
		diagnostics, compileErr := w.compilePlanned(ctx, &a, *in.Execution)
		if compileErr != nil {
			return BuildResult{}, compileErr
		}
		a.Diagnostics = append(a.Diagnostics, diagnostics...)
	}
	if in.Execution == nil && len(a.Diagnostics) == 0 && len(a.Manifest.Executable) == 0 && a.Manifest.Command != "" {
		switch strings.ToLower(a.Manifest.Runtime.Mode) {
		case "node", "php", "script":
			// Interpreted sources are the executable artifact. Preserve the
			// declared command without running it or any package build script.
		default:
			// Some legacy native packages launch an EXE through command instead
			// of executable. Its output/arguments are not a supported Go recipe.
			a.Diagnostics = append(a.Diagnostics, Diagnostic{Code: "unsupported_build_recipe", Message: "This command-based package has no managed build recipe. Native rebuilding requires a declared executable map and Go module source; only node, php and script commands can be preserved without compilation."})
		}
	}
	if in.Execution == nil && len(a.Diagnostics) == 0 && len(a.Manifest.Executable) > 0 {
		diagnostics, compileErr := w.compileGo(ctx, &a)
		if compileErr != nil {
			return BuildResult{}, compileErr
		}
		a.Diagnostics = append(a.Diagnostics, diagnostics...)
		// Compilation can update go.sum and replaces each declared binary.
		// Repair candidates must index those actual bytes, never the old source
		// index or a stale successful executable from a previous attempt.
		a.Files, err = scanTree(ctx, a.TreeDir)
		if err != nil {
			return BuildResult{}, err
		}
	}
	if err = checkContext(ctx); err != nil {
		return BuildResult{}, err
	}
	if len(a.Diagnostics) > 0 {
		a.State = "invalid"
	}
	if err = w.persistSource(ctx, &a); err != nil {
		return BuildResult{}, err
	}
	settled = true
	a.TreeDir = ""
	return BuildResult{Artifact: a}, nil
}

// Persisted optional empty collections normalize to nil on reload. Compare the
// manifest's actual JSON meaning, while source-file hashes remain byte-exact.
func sameManifest(left, right installer.Manifest) bool {
	a, errA := json.Marshal(left)
	b, errB := json.Marshal(right)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}
func sameAuthoredContent(base, candidate Artifact) bool {
	left, right := base.Manifest, candidate.Manifest
	// Automatic version/BasedOn changes are host-managed provenance. Build
	// separately considers an explicit requested version before calling this.
	right.Version, right.BasedOn = left.Version, left.BasedOn
	right.FormatVersion = left.FormatVersion
	if !sameManifest(left, right) {
		return false
	}
	authored := func(files []File) []File {
		result := make([]File, 0, len(files))
		for _, f := range files {
			if f.Editable {
				result = append(result, f)
			}
		}
		return result
	}
	return reflect.DeepEqual(authored(base.Files), authored(candidate.Files))
}

func validateCandidate(ctx context.Context, a Artifact) []Diagnostic {
	diagnostics := []Diagnostic{}
	appendDiagnostic := func(d Diagnostic) {
		if len(diagnostics) < 8 {
			diagnostics = append(diagnostics, d)
		}
	}
	for _, required := range []string{a.Manifest.Index, a.Manifest.Icon} {
		if required == "" || required == a.Manifest.Icon && !strings.ContainsAny(required, "/.") {
			continue
		}
		if _, ok := fileByPath(a, required); !ok {
			appendDiagnostic(Diagnostic{Code: "missing_file", Path: required, Message: "required package file is missing"})
		}
	}
	if diagnostic := validateCandidateIcon(ctx, a); diagnostic != nil {
		appendDiagnostic(*diagnostic)
	}
	if _, _, err := appcontract.ValidateContracts(a.Binding.App, a.Manifest.API); err != nil {
		appendDiagnostic(Diagnostic{Code: "invalid_contract", Path: "manifest.json", Message: err.Error()})
	}
	loaders := map[string]esbuild.Loader{".js": esbuild.LoaderJS, ".mjs": esbuild.LoaderJS, ".cjs": esbuild.LoaderJS, ".jsx": esbuild.LoaderJSX, ".ts": esbuild.LoaderTS, ".tsx": esbuild.LoaderTSX, ".css": esbuild.LoaderCSS}
	for _, f := range a.Files {
		if err := checkContext(ctx); err != nil {
			return diagnostics
		}
		ext := strings.ToLower(filepath.Ext(f.Path))
		loader, parse := loaders[ext]
		if ext != ".json" && !parse {
			continue
		}
		raw, err := verifiedFile(ctx, a, f)
		if err != nil {
			appendDiagnostic(Diagnostic{Code: "source_unavailable", Path: f.Path, Message: err.Error()})
			continue
		}
		if ext == ".json" {
			raw = bytes.TrimPrefix(raw, utf8BOM)
			if !json.Valid(raw) && !(toolConfiguration(f.Path) && json.Valid(relaxedJSON(raw))) {
				appendDiagnostic(Diagnostic{Code: "invalid_json", Path: f.Path, Message: "file contains invalid JSON"})
			}
			continue
		}
		result := esbuild.Transform(string(raw), esbuild.TransformOptions{Loader: loader, Sourcefile: f.Path, LogLevel: esbuild.LogLevelSilent})
		if len(result.Errors) > 0 && renderedByBackend(a, raw) {
			continue
		}
		for _, failure := range result.Errors {
			d := Diagnostic{Code: "syntax", Path: f.Path, Message: failure.Text}
			if failure.Location != nil {
				d.Line = failure.Location.Line
				d.Column = failure.Location.Column + 1
			}
			appendDiagnostic(d)
		}
	}
	return diagnostics
}

// renderedByBackend recognises a script or a style sheet that the server fills in
// first, such as a Jinja or Go template.
func renderedByBackend(a Artifact, raw []byte) bool {
	if a.BuildSpec == nil || !a.BuildSpec.Backend || a.BuildSpec.ProviderID == "multidex.node" {
		return false
	}
	return slices.ContainsFunc([]string{"{{", "{%", "<?", "<%"}, func(mark string) bool { return bytes.Contains(raw, []byte(mark)) })
}
