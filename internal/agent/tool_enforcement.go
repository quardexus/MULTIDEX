// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"fmt"

	"github.com/quardexus/multidex/internal/inference"
)

// ToolEnforcement says whether the host can hold a conversation's route to its
// tool policy.
type ToolEnforcement struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

func unenforceableReason(provider string) string {
	return fmt.Sprintf("%s has tools of its own that Multidex cannot switch off, so the tool permissions of this agent cannot be kept there. Choose another provider (an API, local or built-in model, Claude Code or Codex) or lift the restriction.", provider)
}

// lockTools decides before a model call whether its route can be held to the
// tool policy: a command line agent could otherwise act past the host.
func (s *Service) lockTools(conv *conversation, provider string, managedTools bool, isolation inference.CLIIsolationPolicy) (bool, error) {
	if !restricts(s.boundPolicy(conv)) {
		return false, nil
	}
	if !inference.CanLockNativeTools(provider, managedTools || isolation == inference.CLIIsolationFreshNoTools) {
		return false, &Error{Code: "tool_policy_unenforceable", Detail: unenforceableReason(provider)}
	}
	return true, nil
}

func (s *Service) toolEnforcement(conv *conversation, policy *ToolPolicy, err error) ToolEnforcement {
	if !restricts(policy, err) {
		return ToolEnforcement{OK: true}
	}
	switch provider := s.currentProvider(conv); {
	case provider == "":
		return ToolEnforcement{OK: true, Reason: "No provider is chosen yet. Every model call is checked before it starts."}
	case !inference.CanLockNativeTools(provider, isToolsMode(conv.meta.Mode)):
		return ToolEnforcement{Reason: unenforceableReason(provider)}
	}
	return ToolEnforcement{OK: true}
}

// currentProvider is the provider of the running turn, or else the one the next
// message takes by default. Only the last resort reads the whole history.
func (s *Service) currentProvider(conv *conversation) string {
	conv.mu.Lock()
	provider := ""
	s.loadComposerRouteLocked(conv)
	switch last := len(conv.turns) - 1; {
	case conv.active != nil && last >= 0:
		provider = executionRoute(conv.turns[last]).Provider
	case conv.composerRoute != nil && conv.composerRoute.Provider != "":
		provider = conv.composerRoute.Provider
	case conv.meta.Instance != nil && conv.meta.Instance.Provider != "":
		provider = conv.meta.Instance.Provider
	case conv.meta.Native != nil:
		provider = conv.meta.Native.Provider
	}
	conv.mu.Unlock()
	if provider != "" {
		return provider
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if last := len(conv.turns) - 1; last >= 0 {
		return conv.turns[last].Provider
	}
	return ""
}
