// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"errors"
	"net/http"
	"runtime"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

type executionChoiceRequired struct {
	Candidate map[string]string   `json:"candidate"`
	Execution moduleExecutionView `json:"execution"`
}

func (e *executionChoiceRequired) Error() string {
	return "Choose an available execution target from the signed package."
}
func (e *executionChoiceRequired) response() map[string]any {
	return map[string]any{"code": "execution_target_required", "error": e.Error(), "candidate": e.Candidate, "execution": e.Execution}
}
func writeExecutionChoiceError(w http.ResponseWriter, err error) bool {
	var choice *executionChoiceRequired
	if !errors.As(err, &choice) {
		return false
	}
	jsonStatus(w, http.StatusPreconditionRequired, choice.response())
	return true
}

func writeModuleMutationUnknown(w http.ResponseWriter, err error) bool {
	var mutation *installMutationError
	if !errors.As(err, &mutation) || !mutation.MayHaveExecuted {
		return false
	}
	jsonStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error(), "code": "outcome_unknown", "may_have_executed": true})
	return true
}

func (s *Server) moduleExecutionOptions(ctx context.Context, manifest *installer.Manifest) []moduleExecutionOption {
	options := []moduleExecutionOption{}
	if manifest == nil || manifest.Package == nil {
		return options
	}
	for _, target := range manifest.Package.Targets {
		option := moduleExecutionOption{Target: target.ID, ReasonCode: "target_mismatch", Message: "This delivery target needs a different host OS or CPU architecture."}
		if target.ID == runtime.GOOS+"-"+runtime.GOARCH || qdex.ContainerTarget(target.ID) {
			resolved, err := s.stackInstallOptions(ctx, manifest, target.ID)
			if err == nil {
				err = validateQBOX2ExecutionSupport(manifest, target.ID)
			}
			if err == nil {
				err = installer.ValidateInstallOptions(manifest, resolved)
			}
			if err == nil {
				option.Available = true
				option.ReasonCode = ""
				option.Message = ""
			} else {
				option.ReasonCode = "execution_unavailable"
				option.Message = err.Error()
				var admission *installer.AdmissionError
				var failure *stackmanager.Failure
				if errors.As(err, &admission) {
					option.ReasonCode = admission.Code
				} else if errors.As(err, &failure) {
					option.ReasonCode = failure.Code
				}
			}
		}
		options = append(options, option)
	}
	return options
}

func (s *Server) requireExecutionChoice(ctx context.Context, manifest *installer.Manifest, digest, target string) error {
	if manifest.Package == nil || target != "" {
		return nil
	}
	if s.moduleLineages != nil {
		if previous, ok := s.moduleLineages.entry(manifest.Name); ok && !previous.Tombstoned {
			return nil
		}
	}
	// Native-only packages retain the ordinary one-click install workflow.
	hasContainer := false
	hasNative := false
	for _, candidate := range manifest.Package.Targets {
		hasContainer = hasContainer || qdex.ContainerTarget(candidate.ID)
		hasNative = hasNative || candidate.ID == runtime.GOOS+"-"+runtime.GOARCH
	}
	if !hasContainer {
		return nil
	}
	options := s.moduleExecutionOptions(ctx, manifest)
	available := 0
	nativeAvailable := false
	for _, option := range options {
		if option.Available {
			available++
			if option.Target == runtime.GOOS+"-"+runtime.GOARCH {
				nativeAvailable = true
			}
		}
	}
	if hasNative && nativeAvailable && available <= 1 {
		return nil
	}
	return &executionChoiceRequired{Candidate: map[string]string{"name": manifest.Name, "version": manifest.Version, "sha256": digest}, Execution: moduleExecutionView{Options: options}}
}
