// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"strings"
)

// Host memory uses a fresh, structured, tool-restricted completion. Supporting
// an agent's public conversation does not imply support for that worker policy.
func supportedMemoryProvider(provider string) bool {
	kind, route, ok := strings.Cut(provider, ":")
	if !ok || strings.TrimSpace(route) == "" {
		return false
	}
	switch kind {
	case "api", "builtin", "local":
		return true
	case "cli":
		return route == "claude" || route == "codex" || route == "agy"
	}
	return false
}

func memoryProviderError(provider string) string {
	if provider == "" || supportedMemoryProvider(provider) {
		return ""
	}
	return fmt.Sprintf("Smart Memory is unavailable for provider %q: isolated memory workers support Claude Code, Codex CLI, Antigravity, and direct LLM providers.", provider)
}

// A route selected while idle belongs to the next accepted turn; one already
// bound to this turn stays pinned. This is the existing route fence, not a
// persistent independent provider preference.
func memoryRouteForTurn(snapshot MemorySnapshot, turnID, provider, model string) (string, string, string) {
	if snapshot.Dialog != nil {
		route := snapshot.Dialog.Route
		if route.Provider != "" && (route.TurnID == turnID || route.Source == "selected" && route.TurnID == "") {
			return route.Provider, route.Model, route.Source
		}
	}
	return provider, model, "turn"
}

func (s *Service) memoryProviderForTurn(sessionID string, turn Turn) string {
	route := executionRoute(turn)
	if s.memory == nil {
		return route.Provider
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	if s.memory.initialized {
		if store, err := s.memory.storeForSessionLocked(sessionID); err == nil {
			if snapshot, err := store.Snapshot(sessionID); err == nil {
				provider, _, _ := memoryRouteForTurn(snapshot, turn.ID, route.Provider, route.Model)
				return provider
			}
		}
	}
	return route.Provider
}

// Bind the accepted parent route even with autosearch disabled or an empty
// note tree. This keeps status truthful for API callers that did not first
// send the UI's route acknowledgement. Disabled memory never enters this path.
func (s *Service) prepareMemoryParentTurn(ctx context.Context, conv *conversation, run *activeTurn, turn Turn) error {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	conv.writes.Lock()
	defer conv.writes.Unlock()
	conv.mu.Lock()
	valid := conv.active == run && run.id == turn.ID && !conv.live.Stopping && run.cause == "" && !systemWorker(conv.meta)
	sessionID := conv.meta.ID
	conv.mu.Unlock()
	if !valid {
		return context.Canceled
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	enabled, err := s.memory.reconcilePreferenceLocked()
	if err != nil || !enabled {
		return err
	}
	s.kickMemoryRegroupLocked()
	route := executionRoute(turn)
	_, err = s.initializeMemoryRouteLocked(sessionID, turn.ID, route.Provider, route.Model)
	return err
}

func guardedMemoryWorker(request WorkerRequest, options workerStartOptions) bool {
	return options.guard != nil && request.ToolScope == workerToolScopeNone && request.OutputSchema != "" &&
		(request.Purpose == memoryRecordPurpose || request.Purpose == memoryRecallPurpose) && supportedMemoryProvider(request.Provider)
}

type memoryProviderPreflight interface {
	ValidateMemoryProvider(context.Context, string, string) error
}

func (s *Service) preflightMemoryProvider(ctx context.Context, provider, model string) error {
	if detail := memoryProviderError(provider); detail != "" {
		return &Error{Code: "unavailable", Detail: detail}
	}
	if checker, ok := s.deps.Completer.(memoryProviderPreflight); ok {
		if err := checker.ValidateMemoryProvider(ctx, provider, model); err != nil {
			return &Error{Code: "unavailable", Detail: err.Error()}
		}
	}
	return ctx.Err()
}
