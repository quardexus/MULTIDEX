// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/stackmanager"
)

// Frozen tools/3-7 flows retain their original file default. Current tools/8
// creation requires an authored icon instead of silently substituting it.
const agentDefaultIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor"><path d="M12 2l2.4 6.2L21 9l-5 4.1 1.6 6.4L12 15.9 6.4 19.5 8 13.1 3 9l6.6-.8L12 2z"/></svg>
`

const agentInvalidChangesHint = "No candidate was created. Use one operation per path; existing files need their observed expected_sha256; replace search must occur exactly once. Correct the changes and call apps.build again."

type agentBuildInput struct {
	App          string                   `json:"app"`
	BaseRef      string                   `json:"base_ref,omitempty"`
	ForkRef      string                   `json:"fork_ref,omitempty"`
	PlanRef      string                   `json:"plan_ref,omitempty"`
	PlanRevision uint64                   `json:"plan_revision,omitempty"`
	Version      *string                  `json:"version,omitempty"`
	DisplayName  *string                  `json:"display_name,omitempty"`
	Description  *string                  `json:"description,omitempty"`
	Type         *string                  `json:"type,omitempty"`
	Runtime      *appbuild.RuntimeRequest `json:"runtime,omitempty"`
	API          *appcontract.Contracts   `json:"api,omitempty"`
	Changes      []appbuild.Change        `json:"changes"`
}

// The development tool host exposes these adapters in the capable modes. Source
// artifacts and installation remain separate actions with one intent each.
func (s *Server) agentAppsBuild(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	return s.agentAppsPrepare(ctx, workspace, scope, args, contract, commit, false)
}

func (s *Server) agentAppsStage(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if scope.Mode != "tools/8" {
		return agentToolFailure("unsupported_mode", "staging a draft requires tools/8")
	}
	return s.agentAppsPrepare(ctx, workspace, scope, args, contract, commit, true)
}

// Both operations use the same ownership, binding and journal admission. Only
// the build action may validate a complete tree, compile, package and sign it.
func (s *Server) agentAppsPrepare(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error, stage bool) (finalReceipt agent.ToolReceipt) {
	if s == nil || workspace == nil || commit == nil || s.store == nil || scope.SessionID == "" || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "source preparation requires the artifact workspace, archive and complete durable scope")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	// Keep one signer for the complete operation. A login, account switch or
	// publisher rename while compilation is running must only affect later builds.
	var signer publisherSignerSnapshot
	if !stage {
		var signerErr error
		signer, signerErr = s.capturePublisherSigner()
		if signerErr != nil {
			return agentToolFailure("host_unavailable", "building requires the signing identity: "+signerErr.Error())
		}
	}
	raw, err := json.Marshal(args)
	if err != nil || len(raw) > appbuild.MaxChangeBytes {
		if scope.Mode == "tools/8" {
			return agentToolFailure("invalid_args", "serialized source-change arguments exceed 256 KiB or are invalid JSON; use precise replace edits for large existing files, or accumulate changes with successive apps.stage calls using each latest draft_ref as base_ref, then finalize once with apps.build")
		}
		return agentToolFailure("invalid_args", "serialized build arguments exceed 256 KiB or are invalid JSON; change a large existing file with replace operations (exact search and replacement) instead of a whole-file write, or split the change across builds")
	}
	var input agentBuildInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err = decoder.Decode(&input); err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	var execution *appbuild.PlanExecution
	var planManager *stackmanager.Manager
	_, hasPlan := args["plan_ref"]
	_, hasPlanRevision := args["plan_revision"]
	if hasPlan || hasPlanRevision {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "project build plans require tools/8")
		}
		if !hasPlan || !hasPlanRevision || input.PlanRef == "" || input.PlanRevision == 0 {
			return agentToolFailure("invalid_args", "plan_ref and its exact positive plan_revision must be supplied together")
		}
		if _, runtimeSupplied := args["runtime"]; runtimeSupplied {
			return agentToolFailure("invalid_args", "the saved project plan owns the runtime; do not combine it with a legacy runtime recipe")
		}
		planManager, err = s.developmentStackManager()
		if err != nil {
			return agentToolFailure("host_unavailable", err.Error())
		}
		resolved, resolveErr := resolveAgentBuildPlan(ctx, planManager, scope.SessionID, input)
		if resolveErr != nil {
			return agentBuildPlanFailure(resolveErr)
		}
		if !stage {
			resolved.PublisherAttestation = signer.Attestation
		}
		execution = &resolved
	}
	if scope.Mode != "tools/8" {
		// Presence matters: even an empty/null new field must not expand frozen
		// contracts when a trusted caller invokes the adapter directly.
		var fields struct {
			Changes []map[string]json.RawMessage `json:"changes"`
		}
		if err = json.Unmarshal(raw, &fields); err != nil {
			return agentToolFailure("invalid_args", err.Error())
		}
		for _, change := range fields.Changes {
			if _, supplied := change["edits"]; supplied {
				return agentToolFailure("unsupported_mode", "batched replacements require tools/8; use search and replacement in this conversation")
			}
		}
	}
	if _, supplied := args["fork_ref"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "forking a package requires tools/8")
		}
		if input.ForkRef == "" || input.BaseRef != "" {
			return agentToolFailure("invalid_args", "fork_ref must be a nonempty source/candidate reference and cannot be combined with base_ref")
		}
	}
	if _, supplied := args["version"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "choosing an exact package version requires tools/8")
		}
		if input.Version == nil || len(*input.Version) > 128 || !moduleVersionRe.MatchString(*input.Version) || strings.Contains(*input.Version, "..") || strings.HasSuffix(*input.Version, ".") {
			return agentToolFailure("invalid_args", "version must be an exact package version such as 1.0.0 or 2.0.0-beta.1 (at most 128 characters); omit it for automatic version selection")
		}
	}
	if _, supplied := args["type"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "changing the package classification requires tools/8")
		}
		if input.Type == nil {
			return agentToolFailure("invalid_args", "type must be app, tool or skill; omit it to preserve the existing classification")
		}
	}
	if _, supplied := args["api"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "authoring an API declaration requires tools/8")
		}
		if input.API == nil {
			return agentToolFailure("invalid_args", "api must be a non-empty list of complete versioned declarations; omit it to preserve the existing declaration")
		}
		input.API, _, err = appcontract.ValidateContracts(input.App, input.API)
		if err != nil {
			return agentToolFailure("invalid_contract", err.Error())
		}
	}
	if _, supplied := args["runtime"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "changing the managed runtime requires tools/8")
		}
		if input.Runtime == nil {
			return agentToolFailure("invalid_args", "runtime must be a complete Go or Node recipe; omit it to preserve the existing runtime")
		}
	}
	if !moduleNameRe.MatchString(input.App) || len(input.App) > 128 || input.Changes == nil {
		return agentToolFailure("invalid_args", "an exact local application alias and changes array are required")
	}
	target, targetErr := s.conversationEditTarget(scope.SessionID)
	if targetErr != nil {
		return agentToolFailure("host_unavailable", targetErr.Error())
	}
	if input.DisplayName != nil && strings.TrimSpace(*input.DisplayName) == "" {
		return agentToolFailure("invalid_args", "display_name cannot be empty")
	}
	binding := appbuild.Binding{App: input.App, MustNotExist: true}
	manifest := installer.Manifest{Name: input.App, DisplayName: input.App, Version: "0.1.0", Type: "app", Frontend: true, Icon: "icon.svg", Platforms: []string{"all"}, Runtime: installer.RuntimeInfo{Mode: "web"}, Index: "index.html"}
	var base appbuild.Artifact
	sourceRef := input.BaseRef
	if input.ForkRef != "" {
		sourceRef = input.ForkRef
	}
	if sourceRef != "" {
		base, err = workspace.Load(ctx, scope.SessionID, sourceRef)
		if err != nil {
			return agentToolFailure("unknown_ref", err.Error())
		}
		if base.Kind == "draft" && scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "draft references require tools/8")
		}
		if input.ForkRef == "" && base.Binding.App != input.App {
			return agentToolFailure("invalid_args", "base_ref belongs to a different application")
		}
		if input.ForkRef != "" {
			if base.Binding.App == input.App {
				return agentToolFailure("invalid_args", "a fork requires a new alias; use base_ref to edit the same package")
			}
			manifest, err = appbuild.ForkManifest(base.Manifest, input.App)
			if err != nil {
				return agentToolFailure("invalid_contract", err.Error())
			}
		} else {
			binding, manifest = base.Binding, base.Manifest
		}
	}
	if target != nil && target.App != input.App {
		forkAllowed := input.ForkRef != "" && base.Binding.App == target.App
		repairAllowed := input.BaseRef != "" && base.Binding.MustNotExist && base.ForkedFrom != nil && base.ForkedFrom.App == target.App
		if !forkAllowed && !repairAllowed {
			return agentToolFailure("scope_conflict", "this conversation is pinned to a different application")
		}
	}
	var preserveAnchor *appbuild.Artifact
	if execution != nil {
		if err := validateBuildPlanSource(ctx, workspace, scope.SessionID, execution.Spec.BaseRef, base); err != nil {
			return agentBuildPlanFailure(err)
		}
		if len(execution.Spec.PreserveTargets) > 0 {
			anchor := base
			if anchor.Ref != execution.Spec.BaseRef {
				loadedAnchor, loadErr := workspace.Load(ctx, scope.SessionID, execution.Spec.BaseRef)
				if loadErr != nil {
					return agentBuildPlanFailure(loadErr)
				}
				anchor = loadedAnchor
			}
			preserveAnchor = &anchor
			execution.PreserveBase = preserveAnchor
		}
	}
	if input.Type != nil {
		manifest, err = appbuild.WithPackageType(manifest, *input.Type)
		if err != nil {
			return agentToolFailure("invalid_args", err.Error())
		}
	}
	if input.Runtime != nil {
		manifest, err = appbuild.WithRuntime(manifest, *input.Runtime)
		if err != nil {
			return agentToolFailure("invalid_args", err.Error())
		}
	}
	if execution != nil {
		manifest, err = appbuild.PlannedDraftManifest(manifest, *execution)
		if err != nil {
			return agentToolFailure("invalid_build_plan", err.Error())
		}
	} else if manifest.Package != nil || base.BuildSpec != nil {
		return agentToolFailure("build_plan_required", "this project requires a ready plan_ref and its exact plan_revision; open or configure its project plan before building")
	}
	if input.API != nil {
		// A new/static web package has no HTTP server. Existing executable or
		// script packages keep their runtime and can author its HTTP contract.
		if len(manifest.Executable) == 0 && manifest.Command == "" && (execution == nil || !execution.Spec.Backend) {
			if input.API.Transport != "frame" {
				return agentToolFailure("invalid_contract", "a static web API requires transport: frame; provide a Go or Node runtime recipe and server sources to create an HTTP backend")
			}
			for _, tool := range input.API.Tools {
				if tool.Transport != "frame" {
					return agentToolFailure("invalid_contract", "static web API tools must use frame transport")
				}
			}
		}
		manifest.API = input.API
	}
	if execution != nil {
		client := manifest.Console != nil && manifest.Console.Interactive()
		if declared := manifest.API.Current(); declared != nil && declared.Console != nil && declared.Console.Supported != client {
			return agentToolFailure("invalid_contract", "api console.supported must match the plan's interfaces; the host writes the manifest console section when they include cli (projects.configure answers interfaces)")
		}
	}
	activeVersion, failureCode, err := s.checkAgentBuildBinding(ctx, binding, manifest)
	if err != nil {
		return agentToolFailure(failureCode, err.Error())
	}
	// A requested version is exact, even below the latest release. Without it,
	// source edits choose the next free version and candidate repairs retain
	// their resolved version. Every path retains the original active binding.
	if input.Version != nil || input.BaseRef == "" || base.Kind == "source" {
		releases, listErr := s.store.ListReleases(input.App, false, "")
		if listErr != nil {
			return agentToolFailure("archive_unavailable", listErr.Error())
		}
		versions := make([]string, 0, len(releases)+1)
		for _, release := range releases {
			versions = append(versions, release.Version)
		}
		// An installed release can have no archive after a post-commit archive
		// failure. Editing an older source must still advance its active version.
		if activeVersion != "" {
			versions = append(versions, activeVersion)
		}
		baseVersion := ""
		if input.BaseRef != "" {
			baseVersion = base.Manifest.Version
		}
		if input.Version != nil {
			for _, version := range versions {
				// Archives are also used on case-insensitive filesystems.
				if strings.EqualFold(version, *input.Version) {
					return agentToolFailure("version_conflict", fmt.Sprintf("version %q is already installed or archived; choose an unused version or activate the existing archive", *input.Version))
				}
			}
			manifest.Version = *input.Version
		} else {
			manifest.Version, err = agentNextBuildVersion(baseVersion, versions)
			if err != nil {
				return agentToolFailure("unsupported_version", err.Error()+"; supply version explicitly to choose an unused package version")
			}
		}
		if input.BaseRef != "" && base.Kind == "source" {
			manifest.BasedOn = baseVersion
		}
	}
	if execution != nil {
		_, err = appbuild.PlannedDraftManifest(manifest, *execution)
	} else if scope.Mode == "tools/8" {
		err = appbuild.ValidateManifest(manifest)
	} else {
		err = agentWebManifest(manifest)
	}
	if err != nil {
		return agentToolFailure("unsupported_app", err.Error())
	}
	if input.DisplayName != nil {
		manifest.DisplayName = *input.DisplayName
	}
	if input.Description != nil {
		manifest.Description = *input.Description
	}
	if !stage && sourceRef == "" {
		iconProvided := false
		authoredIcon := false
		for _, change := range input.Changes {
			if strings.EqualFold(change.Path, "icon.svg") {
				iconProvided = true
			}
			if change.Path == "icon.svg" && change.Op == "write" && change.Content != nil && strings.TrimSpace(*change.Content) != "" {
				authoredIcon = true
			}
		}
		if scope.Mode == "tools/8" && !authoredIcon {
			receipt := agentToolFailure("invalid_args", "a new package requires its own nonempty icon.svg file")
			receipt.Error.Hint = "No candidate was created. Add a write change for the exact path icon.svg with a self-contained SVG illustrating this app, then call apps.build again. Read the build topic for the icon contract."
			return receipt
		}
		if !iconProvided {
			icon := agentDefaultIconSVG
			input.Changes = append(input.Changes, appbuild.Change{Op: "write", Path: "icon.svg", Content: &icon})
		}
	}
	if !stage && scope.Mode == "tools/8" && base.RequiresAuthoredIcon && !agentDraftIconPresent(base, input.Changes) {
		receipt := agentToolFailure("invalid_args", "the authored draft requires its own nonempty icon.svg before final build")
		receipt.Error.Hint = "The draft remains unchanged. Stage a nonempty icon.svg, or include its write change in apps.build, then finalize the latest draft_ref with apps.build."
		receipt.Error.SchemaPath = "$.changes"
		return receipt
	}
	// Host defaults count toward the existing change budget too.
	normalized, err := json.Marshal(input)
	if err != nil || len(normalized) > appbuild.MaxChangeBytes || len(input.Changes) > appbuild.MaxChanges {
		return agentToolFailure("invalid_args", "build arguments including generated defaults exceed the supported change budget")
	}
	ref := agentArtifactID(scope)
	prepared := map[string]interface{}{"ref": ref, "base_ref": input.BaseRef, "fork_ref": input.ForkRef, "binding": binding, "manifest": manifest, "changes": input.Changes}
	if execution != nil {
		prepared["build_spec"] = execution.Spec
	}
	intentArgs, err := json.Marshal(prepared)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	capability := "apps.build"
	if stage {
		capability = "apps.stage"
	}
	if execution != nil && !stage && strings.HasPrefix(scope.SessionID, "mcp/") && mcpBuildRunsProjectCode(execution.Spec) {
		if denied := s.requireMCPPermission("install"); denied != nil {
			return agent.ToolReceipt{Error: denied}
		}
	}
	if err = commit(agent.ToolIntent{CallID: ref, App: input.App, Capability: capability, Args: intentArgs, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err = ctx.Err(); err != nil {
		receipt := agentToolFailure("cancelled", err.Error())
		receipt.CallID = ref
		return receipt
	}
	if execution != nil && execution.Spec.EnvironmentID != "" && !stage {
		leaseID := "build:" + ref
		defer func() {
			if releaseErr := planManager.Release(scope.SessionID, leaseID); releaseErr != nil {
				finalReceipt.OK = false
				finalReceipt.Error = &agent.ToolError{Code: "environment_release_failed", Message: releaseErr.Error(), Hint: "Inspect the saved candidate and environment lease. Do not blindly repeat the build."}
				finalReceipt.MayHaveExecuted = true
			}
		}()
		if _, err = planManager.Pin(scope.SessionID, leaseID, execution.Spec.EnvironmentID); err != nil {
			receipt := agentBuildPlanFailure(err)
			receipt.CallID = ref
			return receipt
		}
		// Recheck the exact plan and SDK after the lease has fenced removal.
		resolved, resolveErr := resolveAgentBuildPlan(ctx, planManager, scope.SessionID, input)
		if resolveErr != nil {
			receipt := agentBuildPlanFailure(resolveErr)
			receipt.CallID = ref
			return receipt
		}
		resolved.PreserveBase = preserveAnchor
		resolved.PublisherAttestation = signer.Attestation
		execution = &resolved
	}
	request := appbuild.BuildRequest{Ref: ref, Owner: scope.SessionID, BaseRef: input.BaseRef, ForkRef: input.ForkRef, Binding: binding, Manifest: manifest, ExplicitVersion: input.Version != nil, Changes: input.Changes, Execution: execution}
	var built appbuild.BuildResult
	if stage {
		built, err = workspace.Stage(ctx, request)
	} else {
		built, err = workspace.Build(ctx, request)
	}
	if err != nil {
		// A rejected change list left no candidate behind, so the step is an
		// ordinary failure the model can correct instead of an uncertain effect.
		if errors.Is(err, appbuild.ErrInvalidChanges) {
			return agentBuildChangeFailure(ref, input, capability, err)
		}
		failureCode := "build_failed"
		if stage {
			failureCode = "stage_failed"
		}
		receipt := agentToolFailure(failureCode, err.Error())
		receipt.CallID, receipt.MayHaveExecuted = ref, true
		var containerOutcome *appbuild.ContainerBuildOutcomeError
		if errors.As(err, &containerOutcome) {
			receipt.Result, _ = json.Marshal(map[string]any{"operation_id": containerOutcome.OperationID, "outcome_unknown": containerOutcome.Unknown})
			if containerOutcome.Unknown {
				receipt.Error.Code = "outcome_unknown"
				receipt.Error.Hint = "Use apps.build_status with the saved operation_id; do not repeat an unknown Docker build."
			}
		}
		return receipt
	}
	artifact := built.Artifact
	if stage {
		return agentDraftReceipt(ref, artifact, base)
	}
	result := map[string]interface{}{"app": input.App, "candidate_ref": artifact.Ref, "built": false, "version": artifact.Manifest.Version}
	if execution != nil {
		result["build_spec"] = execution.Spec
		result["source_policy"] = execution.Spec.Source.Policy
		result["verified"] = false
	}
	if artifact.ForkedFrom != nil {
		result["forked_from"] = artifact.ForkedFrom
	}
	if scope.Mode == "tools/8" {
		result["type"] = artifact.Manifest.Type
	}
	if built.NoChange {
		delete(result, "candidate_ref")
		result["unchanged"], result["ref"] = true, artifact.Ref
		return agentBuildReceipt(ref, result)
	}
	if artifact.State == "invalid" {
		result["diagnostics"] = artifact.Diagnostics
		return agentBuildReceipt(ref, result)
	}
	if err = ctx.Err(); err == nil {
		var signature installer.SigResult
		err = workspace.WithPackageTree(ctx, scope.SessionID, ref, func(materialized appbuild.Artifact) error {
			var packErr error
			// The package carries this publisher's attestation when the key is
			// attested (QBOX1).
			signature, _, packErr = installer.PackSignedWithAttestation(materialized.TreeDir, materialized.DexPath, signer.Name, signer.Key, signer.Attestation)
			return packErr
		})
		if err == nil {
			var sealed appbuild.Artifact
			sealed, err = workspace.Seal(ctx, scope.SessionID, ref)
			if err == nil && (sealed.Signature.AuthorKey != signature.AuthorKey || sealed.Signature.Fingerprint != signature.Fingerprint) {
				err = errors.New("sealed candidate signer differs from the signer returned by packaging")
			}
			if err == nil {
				result["built"], result["build_ref"], result["package_sha256"] = true, ref, sealed.PackageSHA256
				if execution != nil {
					if usageErr := planManager.RecordSuccessfulBuild(scope.SessionID, ref, execution.Spec, sealed.PackageSHA256); usageErr != nil {
						result["warnings"] = []appbuild.Diagnostic{{Code: "usage_record_failed", Message: usageErr.Error()}}
					}
				}
			}
		}
	}
	if err != nil {
		result["diagnostics"] = []appbuild.Diagnostic{{Code: "package", Message: err.Error()}}
	}
	return agentBuildReceipt(ref, result)
}

// Read the active version and API under the same revision guard. Historical
// sources and unpublished repair candidates must both preserve the published
// API, including when their declaration is inherited. The installer repeats
// these checks while activating the sealed package.
func (s *Server) checkAgentBuildBinding(ctx context.Context, binding appbuild.Binding, next installer.Manifest) (activeVersion, failureCode string, err error) {
	_, release, err := s.moduleOps.acquire(ctx, binding.App)
	if err != nil {
		return "", "storage_unavailable", err
	}
	defer release()
	revision, exists, err := s.currentModuleRevisionLocked(binding.App)
	if err != nil {
		return "", "storage_unavailable", err
	}
	if binding.MustNotExist && exists || !binding.MustNotExist && (!exists || revision != binding.ActiveRevision) {
		return "", "conflict", errors.New("the application no longer matches this create/edit binding; open the current source explicitly")
	}
	if binding.MustNotExist {
		return "", "", nil
	}
	previous, err := s.readInstalledManifest(binding.App)
	if err != nil {
		return "", "storage_unavailable", err
	}
	if err = checkManifestAPICompatibility(binding.App, previous, &next); err != nil {
		return "", "invalid_contract", err
	}
	return previous.Version, "", nil
}

func agentBuildReceipt(id string, result interface{}) agent.ToolReceipt {
	receipt := agentToolResult(result)
	receipt.CallID = id
	if !receipt.OK {
		receipt.MayHaveExecuted = true
	}
	return receipt
}

// Numeric versions are deliberately the supported first slice. No invented
// fallback may overwrite an archived version or silently reset a prerelease.
func agentNextBuildVersion(base string, archived []string) (string, error) {
	parse := func(text string) ([3]uint64, error) {
		var result [3]uint64
		parts := strings.Split(text, ".")
		if len(parts) != 3 {
			return result, fmt.Errorf("unsupported version %q: use three decimal components", text)
		}
		for i, part := range parts {
			value, err := strconv.ParseUint(part, 10, 32)
			if err != nil || strconv.FormatUint(value, 10) != part {
				return result, fmt.Errorf("unsupported version %q", text)
			}
			result[i] = value
		}
		return result, nil
	}
	less := func(left, right [3]uint64) bool {
		for i := range left {
			if left[i] != right[i] {
				return left[i] < right[i]
			}
		}
		return false
	}
	highest := [3]uint64{0, 1, 0}
	bump := false
	if base != "" {
		parsed, err := parse(base)
		if err != nil {
			return "", err
		}
		highest, bump = parsed, true
	}
	for _, version := range archived {
		parsed, err := parse(version)
		if err != nil {
			return "", err
		}
		if !less(parsed, highest) {
			highest, bump = parsed, true
		}
	}
	if bump {
		if highest[2] == 1<<32-1 {
			return "", errors.New("patch version exhausted")
		}
		highest[2]++
	}
	return fmt.Sprintf("%d.%d.%d", highest[0], highest[1], highest[2]), nil
}

func (s *Server) agentAppsInstall(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if s == nil || workspace == nil || commit == nil || scope.SessionID == "" || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "installation requires the artifact workspace and complete durable scope")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	ref, _ := args["build_ref"].(string)
	artifact, err := workspace.Load(ctx, scope.SessionID, ref)
	if err != nil {
		return agentToolFailure("unknown_ref", err.Error())
	}
	if artifact.Kind != "candidate" || artifact.State != "packed" {
		return agentToolFailure("invalid_ref", "apps.install requires a successfully packed build_ref")
	}
	target, targetErr := s.conversationEditTarget(scope.SessionID)
	if targetErr != nil {
		return agentToolFailure("host_unavailable", targetErr.Error())
	}
	if target != nil && target.App != artifact.Binding.App && !(artifact.Binding.MustNotExist && artifact.ForkedFrom != nil && artifact.ForkedFrom.App == target.App) {
		return agentToolFailure("scope_conflict", "this conversation is pinned to a different application")
	}
	snapshot, err := s.snapshotDexPackage(artifact.DexPath)
	if err != nil {
		// Startup cleanup drops the package of a candidate that is already
		// archived; installing it is rejected exactly as it was before.
		if errors.Is(err, os.ErrNotExist) && s.packedCandidateArchived(artifact) {
			return agentToolFailure("install_failed", errVersionArchived(artifact.Manifest.Version).Error())
		}
		return agentToolFailure("package_unavailable", err.Error())
	}
	defer snapshot.Close()
	if hex.EncodeToString(snapshot.SHA256[:]) != artifact.PackageSHA256 {
		return agentToolFailure("package_changed", "candidate package no longer matches the sealed build_ref")
	}
	signature, err := s.enforcePackagePolicy(snapshot.Path)
	if err != nil {
		return agentToolFailure("package_rejected", err.Error())
	}
	if signature.AuthorKey != artifact.Signature.AuthorKey || signature.Fingerprint != artifact.Signature.Fingerprint || !s.isInstanceAuthor(signature) {
		return agentToolFailure("package_changed", "candidate signer differs from its sealed record or the current instance")
	}
	manifest, err := installer.ReadManifestFromDex(snapshot.Path)
	if err != nil {
		return agentToolFailure("package_rejected", err.Error())
	}
	if manifest.Name != artifact.Binding.App || manifest.Version != artifact.Manifest.Version {
		return agentToolFailure("package_changed", "candidate manifest no longer matches the build_ref")
	}
	callID := agentArtifactID(scope)
	executionTarget, _ := args["target"].(string)
	if raw, exists := args["target"]; exists {
		if _, ok := raw.(string); !ok || !stackmanager.ValidTarget(executionTarget) {
			return agentToolFailure("invalid_target", "target must be an exact supported OS/architecture delivery target")
		}
	}
	expectedProviderVersion, _ := args["expected_provider_version"].(string)
	prepared := map[string]interface{}{"target": executionTarget, "expected_provider_version": expectedProviderVersion, "build_ref": ref, "app": manifest.Name, "version": manifest.Version, "package_sha256": artifact.PackageSHA256, "signer": signature, "binding": artifact.Binding}
	raw, err := json.Marshal(prepared)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	if err = commit(agent.ToolIntent{CallID: callID, App: manifest.Name, Capability: "apps.install", Args: raw, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err = ctx.Err(); err != nil {
		receipt := agentToolFailure("cancelled", err.Error())
		receipt.CallID = callID
		return receipt
	}
	if stackmanager.IsProviderPackage(manifest) {
		return s.agentInstallProviderPackage(ctx, scope, callID, snapshot.Path, expectedProviderVersion, manifest)
	}
	expectation := moduleInstallExpectation{executionTarget: executionTarget, mustNotExist: artifact.Binding.MustNotExist, requireRevision: !artifact.Binding.MustNotExist, activeRevision: artifact.Binding.ActiveRevision, startAfterInstall: artifact.Binding.MustNotExist, requireUnusedVersion: true}
	out, err := s.installVerifiedDexPackage(ctx, snapshot.Path, artifact.PackageSHA256, signature, expectation)
	if err != nil {
		receipt := agentToolFailure("install_failed", err.Error())
		var choice *executionChoiceRequired
		if errors.As(err, &choice) {
			receipt = agentToolFailure("execution_target_required", err.Error())
			receipt.Result, _ = json.Marshal(choice.response())
		}
		var mutation *installMutationError
		receipt.MayHaveExecuted = errors.As(err, &mutation) && mutation.MayHaveExecuted
		receipt.CallID = callID
		return receipt
	}
	if !out.Committed || out.Result == nil {
		receipt := agentToolFailure("install_unknown", "installer returned no confirmed activation")
		receipt.CallID, receipt.MayHaveExecuted = callID, true
		return receipt
	}
	s.publishInstall(out)
	result := map[string]interface{}{"installed": true, "app": out.Result.Manifest.Name, "version": out.Result.Manifest.Version, "package_sha256": out.PackageDigest, "archived": out.Archived, "restarted": out.Restarted, "verified": false}
	if scope.Mode == "tools/8" {
		result["type"] = out.Result.Manifest.Type
	}
	if scope.Mode == "tools/8" && len(out.PermissionDiff) > 0 {
		result["permission_diff"] = out.PermissionDiff
	}
	if target != nil && !artifact.Binding.MustNotExist {
		result["next_edit_requires_source_open"] = true
	}
	warnings := map[string]string{}
	for key, warning := range map[string]error{"archive": out.ArchiveErr, "cleanup": out.CleanupErr, "restart": out.RestartErr} {
		if warning != nil {
			warnings[key] = warning.Error()
		}
	}
	if len(warnings) > 0 {
		result["warnings"] = warnings
	}
	return agentBuildReceipt(callID, result)
}
