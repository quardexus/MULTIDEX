// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"

	"github.com/quardexus/multidex/internal/inference"
)

// A transport can stay resident between host actions. Closing it never deletes
// native history, and a stale Stop must not close a newer turn's transport.
type nativeRuntimeCloser interface {
	CloseNativeRuntime(string) error
}

type nativeRuntimeFinalizer interface {
	FinalizeNativeRuntime(context.Context, string) error
}

func (s *Service) finalizeNativeRuntime(ctx context.Context, result inference.Result) error {
	if result.Native == nil || !result.Native.RuntimeReusable {
		return nil
	}
	finalizer, ok := s.deps.Completer.(nativeRuntimeFinalizer)
	if !ok {
		return fmt.Errorf("resident native runtime cannot confirm saved conversation history")
	}
	if err := finalizer.FinalizeNativeRuntime(ctx, result.Native.ID); err != nil {
		return fmt.Errorf("save native conversation history: %w", err)
	}
	return nil
}

// Call with conversation writes held (or the exclusive admissions gate for
// deletion), without conv.mu. Reading the durable binding avoids waiting for
// the native slot held by an in-flight provider call during cancellation.
func (s *Service) closeNativeRuntime(sessionID, turnID string) {
	closer, ok := s.deps.Completer.(nativeRuntimeCloser)
	if !ok {
		return
	}
	binding := s.store.loadNativeBinding(sessionID, "codex")
	if binding == nil || binding.NativeID == "" {
		return
	}
	if turnID != "" {
		owner := binding.PendingTurnID
		if owner == "" && binding.Delivered != nil {
			owner = binding.Delivered.TurnID
		}
		if owner != turnID {
			return
		}
	}
	_ = closer.CloseNativeRuntime(binding.NativeID)
	if turnID == "" {
		for _, retired := range binding.Retired {
			_ = closer.CloseNativeRuntime(retired.NativeID)
		}
	}
}
