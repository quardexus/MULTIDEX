// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"errors"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/stackmanager"
)

func resolveAgentBuildPlan(ctx context.Context, manager *stackmanager.Manager, owner string, input agentBuildInput) (appbuild.PlanExecution, error) {
	spec, err := manager.ReadySpec(ctx, owner, input.PlanRef, input.PlanRevision)
	if err != nil {
		return appbuild.PlanExecution{}, err
	}
	if spec.Project != input.App {
		return appbuild.PlanExecution{}, &stackmanager.Failure{Code: "plan_project_mismatch", Message: "This build plan belongs to another project."}
	}
	provider, err := manager.ProviderVersion(spec.ProviderID, spec.ProviderVersion)
	if err != nil {
		return appbuild.PlanExecution{}, err
	}
	if provider.Version != spec.ProviderVersion {
		return appbuild.PlanExecution{}, &stackmanager.Failure{Code: "plan_provider_changed", Message: "The provider changed after this project plan was saved. Review the plan again."}
	}
	execution := appbuild.PlanExecution{Spec: spec, Provider: provider}
	if stackmanager.HasContainerTargets(stackmanager.BuildTargets(spec)) {
		execution.Docker, err = manager.ResolveDocker(ctx, spec.Docker)
		if err != nil {
			return appbuild.PlanExecution{}, err
		}
	}
	if spec.EnvironmentID != "" {
		execution.Environment, err = manager.ResolveByID(ctx, spec.EnvironmentID)
		if err != nil {
			return appbuild.PlanExecution{}, err
		}
		if execution.Environment.ProviderID != spec.ProviderID || execution.Environment.Version != spec.EnvironmentVersion {
			return appbuild.PlanExecution{}, &stackmanager.Failure{Code: "plan_environment_changed", Message: "The selected environment differs from this project's pinned SDK."}
		}
	}
	return execution, nil
}

func agentBuildPlanFailure(err error) agent.ToolReceipt {
	receipt := agentToolFailure("build_plan_unavailable", err.Error())
	var failure *stackmanager.Failure
	if errors.As(err, &failure) {
		receipt.Error.Code, receipt.Error.Retryable = failure.Code, failure.Retryable
		if failure.Code == "outcome_unknown" {
			receipt.MayHaveExecuted = true
		}
	}
	return receipt
}

// A saved edit plan binds its exact starting source. Repairs may use descendants
// of that source, but cannot substitute another snapshot of the same app.
func validateBuildPlanSource(ctx context.Context, workspace *appbuild.Workspace, owner, anchor string, base appbuild.Artifact) error {
	if anchor == "" {
		return nil
	}
	seen := map[string]bool{}
	for i := 0; i < 256 && base.Ref != ""; i++ {
		if base.Ref == anchor {
			return nil
		}
		if seen[base.Ref] || base.ParentRef == "" {
			break
		}
		seen[base.Ref] = true
		var err error
		base, err = workspace.Load(ctx, owner, base.ParentRef)
		if err != nil {
			return err
		}
	}
	return &stackmanager.Failure{Code: "plan_source_mismatch", Message: "This plan is bound to a different source snapshot. Use its source or create a plan for the current snapshot."}
}
