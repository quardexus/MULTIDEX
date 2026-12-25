// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"fmt"
	"strings"
)

// CanLockNativeTools reports whether nothing on a provider's side can act past
// the caller's own tool workflow (managed). Models have no tools, Claude Code and
// Codex can run without theirs, Antigravity and ACP agents cannot.
func CanLockNativeTools(provider string, managed bool) bool {
	kind, id, _ := strings.Cut(provider, ":")
	switch kind {
	case "api", "local", "builtin":
		return true
	case "device":
		// The other device lends an agent's model isolated (LentRequest).
		_, lent, _ := strings.Cut(id, ":")
		return lent != "" && !IsDeviceProvider(lent) && CanLockNativeTools(lent, true)
	case "cli":
		return managed && (id == "claude" || id == "codex")
	}
	return false
}

// validateToolLock repeats the rule at the adapter, so no caller can lose it.
func validateToolLock(request Request) error {
	if request.LockNativeTools && !CanLockNativeTools(request.Provider, request.ManagedTools || request.CLIIsolation == CLIIsolationFreshNoTools) {
		return fmt.Errorf("provider %q cannot run with its own tools switched off", request.Provider)
	}
	return nil
}

// codexLockOverrides leave Codex nothing that acts; the sandbox still refuses
// writes (apply_patch). A version of Codex ignores features that it does not know.
func codexLockOverrides() []string {
	args := []string{"-c", `approval_policy="never"`, "-c", `web_search="disabled"`}
	for _, feature := range []string{"shell_tool", "unified_exec", "apps", "plugins", "remote_plugin", "tool_suggest", "goals", "view_image",
		"multi_agent", "multi_agent_v2", "image_generation", "browser_use", "browser_use_external", "browser_use_full_cdp_access", "in_app_browser",
		"computer_use", "hooks", "skill_search", "skill_mcp_dependency_install", "workspace_dependencies", "sleep_tool"} {
		args = append(args, "-c", "features."+feature+"=false")
	}
	return args
}

// codexUserConfigOff drops the user's configuration with its MCP servers. Codex
// has no such switch for its app-server, so a locked call runs through exec.
var codexUserConfigOff = []string{"--ignore-user-config", "--ignore-rules"}

// settleCodexRuntime ends a resident app-server of the session: it still runs
// the user's servers, and the session file belongs to one process at a time.
func (p *cliProvider) settleCodexRuntime(ctx context.Context, id string) error {
	if p.codexPool == nil || id == "" || !p.codexPool.resident(id) {
		return nil
	}
	return p.codexPool.finish(ctx, id)
}

func (pool *codexAppPool) resident(id string) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	entry := pool.entries[id]
	return entry != nil && entry.runtime != nil
}
