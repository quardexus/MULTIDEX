// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"strings"

	"github.com/quardexus/agentkit"
)

type effortValidator interface {
	ValidateEffort(context.Context, string, string, string) error
}

// Validation is an adapter capability check, never permission to silently
// disable thinking or replace the requested effort with a different value.
func (s *Service) validateEffort(ctx context.Context, provider, model, effort string) error {
	if effort == "" {
		return nil
	}
	if validator, ok := s.deps.Completer.(effortValidator); ok {
		if err := validator.ValidateEffort(ctx, provider, model, effort); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &Error{Code: "invalid", Detail: err.Error()}
		}
		return nil
	}
	// Compatibility for embedders predating the optional inference capability.
	// Native AgentKit has a known contract; other adapters must expose one.
	if strings.HasPrefix(provider, "cli:") {
		if err := agentkit.ValidateEffort(agentkit.Kind(strings.TrimPrefix(provider, "cli:")), effort); err != nil {
			return &Error{Code: "invalid", Detail: err.Error()}
		}
		return nil
	}
	return &Error{Code: "invalid", Detail: "selected inference adapter does not support explicit effort"}
}
