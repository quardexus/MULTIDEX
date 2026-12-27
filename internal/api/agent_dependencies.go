// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

type agentDependencyInput struct {
	App          string `json:"app"`
	BaseRef      string `json:"base_ref"`
	PlanRef      string `json:"plan_ref"`
	PlanRevision uint64 `json:"plan_revision"`
	Refresh      bool   `json:"refresh,omitempty"`
}

type dependencyPreparer func(context.Context, appbuild.DependencyRequest) (appbuild.DependencyResult, error)

func (s *Server) agentAppsDependencies(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if workspace == nil {
		return agentToolFailure("host_unavailable", "dependency preparation requires the source workspace")
	}
	return s.agentAppsDependenciesWithPrepare(ctx, workspace, scope, args, contract, commit, workspace.PrepareDependencies)
}

// Both agent and MCP dispatch use this adapter and their existing durable
// intent journal. Preparation is neither a second build nor an installation.
func (s *Server) agentAppsDependenciesWithPrepare(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error, prepare dependencyPreparer) (receipt agent.ToolReceipt) {
	if scope.Mode != "tools/8" {
		return agentToolFailure("unsupported_mode", "dependency preparation requires tools/8")
	}
	if s == nil || s.store == nil || workspace == nil || prepare == nil || commit == nil || scope.SessionID == "" || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "dependency preparation requires a source workspace and complete durable scope")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	raw, err := json.Marshal(args)
	if err != nil || len(raw) > appbuild.MaxChangeBytes {
		return agentToolFailure("invalid_args", "dependency preparation arguments exceed the bounded tool contract")
	}
	var input agentDependencyInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	if refresh, supplied := args["refresh"]; supplied {
		if _, valid := refresh.(bool); !valid {
			return agentToolFailure("invalid_args", "refresh must be an explicit boolean")
		}
	}
	if !moduleNameRe.MatchString(input.App) || len(input.App) > 128 || input.BaseRef == "" || len(input.BaseRef) > 256 || input.PlanRef == "" || len(input.PlanRef) > 256 || input.PlanRevision == 0 {
		return agentToolFailure("invalid_args", "app, exact base_ref draft and ready plan_ref with positive plan_revision are required")
	}
	base, err := workspace.Load(ctx, scope.SessionID, input.BaseRef)
	if err != nil {
		return agentToolFailure("unknown_ref", err.Error())
	}
	if base.Kind != "draft" || base.Binding.App != input.App {
		return agentToolFailure("invalid_args", "base_ref must be an immutable draft of this application")
	}
	target, err := s.conversationEditTarget(scope.SessionID)
	if err != nil {
		return agentToolFailure("host_unavailable", err.Error())
	}
	if target != nil && target.App != input.App && !(base.Binding.MustNotExist && base.ForkedFrom != nil && base.ForkedFrom.App == target.App) {
		return agentToolFailure("scope_conflict", "this conversation is pinned to a different application")
	}
	manager, err := s.developmentStackManager()
	if err != nil {
		return agentToolFailure("host_unavailable", err.Error())
	}
	planInput := agentBuildInput{App: input.App, BaseRef: input.BaseRef, PlanRef: input.PlanRef, PlanRevision: input.PlanRevision}
	execution, err := resolveAgentBuildPlan(ctx, manager, scope.SessionID, planInput)
	if err != nil {
		return agentBuildPlanFailure(err)
	}
	if err := validateBuildPlanSource(ctx, workspace, scope.SessionID, execution.Spec.BaseRef, base); err != nil {
		return agentBuildPlanFailure(err)
	}
	if execution.Spec.EnvironmentID == "" || stackmanager.HasContainerTargets(execution.Spec.Targets) || !dependencyProfileSupported(execution.Spec.ProfileID) {
		return agentToolFailure("dependency_profile_unsupported", "dependency preparation requires a native Composer, Maven or Gradle profile with a pinned development environment")
	}
	if _, code, err := s.checkAgentBuildBinding(ctx, base.Binding, base.Manifest); err != nil {
		return agentToolFailure(code, err.Error())
	}
	baseDigest, err := dependencySourceDigest(base)
	if err != nil {
		return agentToolFailure("invalid_source", err.Error())
	}
	ref := agentArtifactID(scope)
	intentArgs, err := json.Marshal(map[string]any{"ref": ref, "base_ref": base.Ref, "base_source_sha256": baseDigest, "build_spec": execution.Spec, "refresh": input.Refresh})
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	if strings.HasPrefix(scope.SessionID, "mcp/") && mcpBuildRunsProjectCode(execution.Spec) {
		if denied := s.requireMCPPermission("install"); denied != nil {
			return agent.ToolReceipt{Error: denied}
		}
	}
	if err := commit(agent.ToolIntent{CallID: ref, App: input.App, Capability: "apps.dependencies", Args: intentArgs, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err := ctx.Err(); err != nil {
		receipt = agentToolFailure("cancelled", err.Error())
		receipt.CallID = ref
		return receipt
	}
	leaseID := "dependencies:" + ref
	if _, err := manager.Pin(scope.SessionID, leaseID, execution.Spec.EnvironmentID); err != nil {
		receipt = agentBuildPlanFailure(err)
		receipt.CallID = ref
		return receipt
	}
	defer func() {
		if err := manager.Release(scope.SessionID, leaseID); err != nil {
			receipt.OK, receipt.MayHaveExecuted = false, true
			receipt.Error = &agent.ToolError{Code: "environment_release_failed", Message: err.Error(), Hint: "Inspect the saved draft and environment lease. Do not blindly repeat dependency preparation."}
		}
	}()
	// The lease fences removal. Recheck the exact revision and SDK before any
	// package-manager command, including a concurrent project reconfiguration.
	execution, err = resolveAgentBuildPlan(ctx, manager, scope.SessionID, planInput)
	if err != nil {
		receipt = agentBuildPlanFailure(err)
		receipt.CallID = ref
		return receipt
	}
	prepared, err := prepare(ctx, appbuild.DependencyRequest{Ref: ref, Owner: scope.SessionID, BaseRef: base.Ref, Execution: &execution, Refresh: input.Refresh})
	if err != nil {
		receipt = agentToolFailure("dependencies_failed", err.Error())
		receipt.CallID, receipt.MayHaveExecuted = ref, true
		receipt.Error.Hint = "Inspect this original request's saved receipt and draft state before another dependency preparation; never retry an unknown outcome blindly."
		var failure *appbuild.DependencyError
		if errors.As(err, &failure) {
			receipt.Error.Code, receipt.MayHaveExecuted = failure.Code, failure.MayHaveExecuted
			if !failure.MayHaveExecuted {
				receipt.Error.Hint = "No dependency command was dispatched. Correct the reported draft or profile requirement before preparing dependencies again."
			}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			receipt.Error.Code = "cancelled"
		}
		if receipt.MayHaveExecuted {
			// The new draft can already be durable when later scratch cleanup
			// fails. Keep the exact attempted reference without asserting that
			// staging succeeded or that an absent draft proves no effects.
			receipt.Result, _ = json.Marshal(map[string]any{"app": input.App, "base_ref": base.Ref, "ref": ref, "attempted_draft_ref": ref, "base_source_sha256": baseDigest, "outcome_unknown": true})
			receipt.Error.Hint = "Inspect the original request and use sources.list with ref=" + ref + " to reconcile the attempted draft. A missing draft does not establish the outcome of project code; do not blindly repeat dependency preparation."
		}
		return receipt
	}
	receipt = agentDraftReceipt(ref, prepared.Artifact, base)
	if !receipt.OK {
		return receipt
	}
	var result map[string]any
	if err := json.Unmarshal(receipt.Result, &result); err != nil {
		receipt = agentToolFailure("dependencies_result_invalid", err.Error())
		receipt.CallID, receipt.MayHaveExecuted = ref, true
		return receipt
	}
	digest, err := dependencySourceDigest(prepared.Artifact)
	if err != nil {
		receipt = agentToolFailure("dependencies_result_invalid", err.Error())
		receipt.CallID, receipt.MayHaveExecuted = ref, true
		return receipt
	}
	result["dependencies_prepared"], result["installed"], result["verified"] = true, false, false
	result["ref"], result["source_ref"] = prepared.Artifact.Ref, prepared.Artifact.Ref
	result["base_ref"], result["base_source_sha256"], result["source_sha256"] = base.Ref, baseDigest, digest
	result["changed_lock_paths"], result["unchanged"] = prepared.ChangedPaths, prepared.NoChange
	result["plan_ref"], result["plan_revision"] = input.PlanRef, execution.Spec.Revision
	return agentBuildReceipt(ref, result)
}

func dependencyProfileSupported(profile string) bool {
	return profile == "multidex.php/composer-http" || profile == "multidex.jvm/maven-http" || profile == "multidex.jvm/gradle-http"
}

func dependencySourceDigest(artifact appbuild.Artifact) (string, error) {
	files := make([]qdex.SourceFile, 0, len(artifact.Files))
	for _, file := range artifact.Files {
		files = append(files, qdex.SourceFile{Path: file.Path, Size: file.Bytes, SHA256: file.SHA256})
	}
	return qdex.SourceSnapshotSHA256(files)
}
