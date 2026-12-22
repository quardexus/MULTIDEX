// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

type DependencyRequest struct {
	Ref, Owner, BaseRef string
	Execution           *PlanExecution
	Refresh             bool
}
type DependencyResult struct {
	Artifact         Artifact
	BaseRef          string
	BaseSourceSHA256 string
	SourceSHA256     string
	ChangedPaths     []string
	NoChange         bool
	Diagnostics      []Diagnostic
}

// MayHaveExecuted prevents an interrupted project-tool process from becoming
// permission for an automatic retry. The API retains its original request id.
type DependencyError struct {
	Code, Message   string
	MayHaveExecuted bool
	Cause           error
}

func (e *DependencyError) Error() string { return e.Message }
func (e *DependencyError) Unwrap() error { return e.Cause }

func (w *Workspace) PrepareDependencies(ctx context.Context, in DependencyRequest) (DependencyResult, error) {
	return w.prepareDependenciesWith(ctx, in, runPlannedCommand)
}

func dependencySourceSHA(a Artifact) string {
	files := make([]qdex.SourceFile, 0, len(a.Files))
	for _, file := range a.Files {
		files = append(files, qdex.SourceFile{Path: file.Path, Size: file.Bytes, SHA256: file.SHA256})
	}
	digest, _ := qdex.SourceSnapshotSHA256(files)
	return digest
}

func (w *Workspace) prepareDependenciesWith(ctx context.Context, in DependencyRequest, run interpretedRunner) (result DependencyResult, resultErr error) {
	fail := func(code string, err error) (DependencyResult, error) {
		return DependencyResult{}, &DependencyError{Code: code, Message: err.Error(), Cause: err}
	}
	if in.Execution == nil || in.BaseRef == "" || in.Ref == in.BaseRef {
		return fail("invalid_dependency_request", fmt.Errorf("dependency preparation requires a ready plan and a distinct immutable draft reference"))
	}
	if err := ctx.Err(); err != nil {
		return fail("cancelled", err)
	}
	base, err := w.Load(ctx, in.Owner, in.BaseRef)
	if err != nil {
		return fail("source_unavailable", err)
	}
	if base.Kind != "draft" || base.State != "draft" || base.BuildSpec == nil || !reflect.DeepEqual(*base.BuildSpec, in.Execution.Spec) {
		return fail("plan_mismatch", fmt.Errorf("dependency preparation requires the exact draft's build plan and revision"))
	}
	if err = validateIdentity(in.Owner, in.Ref, base.Binding); err != nil {
		return fail("invalid_dependency_request", err)
	}
	if _, err = PlannedDraftManifest(base.Manifest, *in.Execution); err != nil {
		return fail("invalid_dependency_request", err)
	}
	names := dependencyLockNames(in.Execution.Spec.ProfileID)
	if len(names) == 0 {
		return fail("unsupported_dependency_profile", fmt.Errorf("automatic dependency preparation supports only locked Composer, Maven and Gradle native profiles"))
	}
	buildTargets := stackmanager.BuildTargets(in.Execution.Spec)
	if in.Execution.Spec.ProfileID == "multidex.php/composer-http" {
		if !stackmanager.HasNativeTargets(buildTargets) || !stackmanager.ValidTarget(in.Execution.Environment.Target) || qdex.ContainerTarget(in.Execution.Environment.Target) {
			return fail("target_unavailable", fmt.Errorf("dependency preparation requires a pinned native PHP environment"))
		}
	} else if len(buildTargets) != 1 || buildTargets[0] != in.Execution.Environment.Target {
		return fail("target_unavailable", fmt.Errorf("dependency preparation uses one exact native environment"))
	}
	if err = verifySource(ctx, base); err != nil {
		return fail("source_changed", err)
	}
	result.BaseRef, result.BaseSourceSHA256 = base.Ref, dependencySourceSHA(base)
	root, err := os.MkdirTemp(w.root, ".dependencies-")
	if err != nil {
		return fail("dependency_storage_failed", err)
	}
	executed := false
	defer func() {
		if cleanupErr := os.RemoveAll(root); cleanupErr != nil && (resultErr == nil || !executed) {
			// The new draft is saved or nothing ran; only scratch files stay behind.
			log.Printf("Warning: could not remove dependency scratch %s: %v", root, cleanupErr)
		} else if cleanupErr != nil {
			resultErr = &DependencyError{Code: "dependency_outcome_unknown", Message: "Dependency scratch cleanup could not be confirmed: " + errors.Join(resultErr, cleanupErr).Error(), MayHaveExecuted: true, Cause: errors.Join(resultErr, cleanupErr)}
		}
		if resultErr != nil {
			var typed *DependencyError
			if !errors.As(resultErr, &typed) {
				resultErr = &DependencyError{Code: "dependency_preparation_failed", Message: resultErr.Error(), MayHaveExecuted: executed, Cause: resultErr}
			}
			result = DependencyResult{}
		}
	}()
	work := base
	work.TreeDir = filepath.Join(root, "source")
	work.DexPath = filepath.Join(root, "result.qbox")
	if err = os.MkdirAll(work.TreeDir, 0700); err != nil {
		return result, err
	}
	for _, file := range base.Files {
		if strings.HasPrefix(file.Path, plannedBuildPrefix) || file.Role == containerImageRole {
			return result, fmt.Errorf("stage source-only inputs before dependency preparation")
		}
		raw, err := verifiedFile(ctx, base, file)
		if err != nil {
			return result, err
		}
		if err = writeFile(ctx, filepath.Join(work.TreeDir, filepath.FromSlash(file.Path)), raw, true); err != nil {
			return result, err
		}
	}
	complete, present := true, false
	for _, name := range names {
		if _, ok := fileByPath(base, name); !ok {
			complete = false
		} else {
			present = true
		}
	}
	_, composerPrimary := fileByPath(base, "composer.lock")
	deriveComposerDist := in.Execution.Spec.ProfileID == "multidex.php/composer-http" && composerPrimary && !complete && !in.Refresh
	if present && !complete && !in.Refresh && !deriveComposerDist {
		return result, &DependencyError{Code: "dependency_refresh_required", Message: "Some lock files already exist. Supply the complete lock set, or explicitly request refresh; refresh may select newer dependency versions."}
	}
	if in.Refresh {
		for _, name := range names {
			if err = os.Remove(filepath.Join(work.TreeDir, filepath.FromSlash(name))); err != nil && !os.IsNotExist(err) {
				return result, err
			}
		}
	}
	prepareCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	guarded := func(ctx context.Context, a Artifact, e PlanExecution, program string, args ...string) (string, error) {
		executed = true
		return run(ctx, a, e, program, args...)
	}
	if err = prepareProfileDependencies(prepareCtx, work, *in.Execution, complete && !in.Refresh || deriveComposerDist, guarded); err != nil {
		return result, err
	}
	if err = verifySource(ctx, base); err != nil {
		return result, err
	}
	changes := []Change{}
	for _, name := range names {
		raw, err := readRegular(ctx, filepath.Join(work.TreeDir, filepath.FromSlash(name)), 4<<20)
		if err != nil {
			return result, err
		}
		if len(raw) == 0 {
			return result, fmt.Errorf("dependency tool produced an empty lock: %s", name)
		}
		before, exists := fileByPath(base, name)
		if exists && before.SHA256 == digestBytes(raw) {
			continue
		}
		if exists && !in.Refresh {
			return result, fmt.Errorf("dependency tool changed existing %s without an explicit refresh", name)
		}
		body := string(raw)
		change := Change{Op: "write", Path: name, Content: &body}
		if exists {
			change.ExpectedSHA256 = before.SHA256
		}
		changes = append(changes, change)
		result.ChangedPaths = append(result.ChangedPaths, name)
	}
	sort.Strings(result.ChangedPaths)
	staged, err := w.Stage(ctx, BuildRequest{Ref: in.Ref, Owner: in.Owner, BaseRef: base.Ref, Binding: base.Binding, Manifest: base.Manifest, Execution: in.Execution, Changes: changes, generatedDependencyLocks: true})
	if err != nil {
		return result, err
	}
	result.Artifact, result.SourceSHA256, result.NoChange = staged.Artifact, dependencySourceSHA(staged.Artifact), len(changes) == 0
	return result, nil
}

func dependencyLockNames(profile string) []string {
	switch profile {
	case "multidex.php/composer-http":
		return []string{"composer.lock", "composer-dist.lock.json"}
	case "multidex.jvm/maven-http":
		return []string{"maven.lock.json"}
	case "multidex.jvm/gradle-http":
		return []string{"gradle.lockfile", "gradle/verification-metadata.xml"}
	}
	return nil
}
