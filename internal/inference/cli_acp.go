// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/acp"
)

func isRetiredCLIProvider(id string) bool {
	switch id {
	case "codex-gui", "cursor-gui", "antigravity", "gemini", "gemini-cli":
		return true
	default:
		return false
	}
}

// IsKnownACPAgent reports whether id belongs to a supported ACP Registry /
// acp.json CLI agent (excluding retired providers and native CLIs).
func IsKnownACPAgent(id string) bool {
	return isKnownACPAgent(id)
}

func isKnownACPAgent(id string) bool {
	if isRetiredCLIProvider(id) {
		return false
	}
	for _, d := range knownCLIAgents {
		if d.ID == id && d.Surface == agentkit.SurfaceCLI && d.Protocol == agentkit.ProtocolACP {
			return true
		}
	}
	return false
}

func formatACPPrompt(system string, msgs []Message) string {
	var b strings.Builder
	if strings.TrimSpace(system) != "" {
		b.WriteString(strings.TrimSpace(system))
		b.WriteString("\n\n")
	}
	for i, m := range msgs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if len(msgs) > 1 && m.Role != "" {
			b.WriteString(m.Role)
			b.WriteString(": ")
		}
		b.WriteString(m.Content)
	}
	return b.String()
}

func (p *cliProvider) runACPStream(ctx context.Context, system string, msgs []Message, onDelta func(string), policy cliStreamPolicy) (string, error) {
	cwd := p.workDir
	noTools := false
	readOnly := false
	if policy.isolation == CLIIsolationFreshNoTools {
		tmp, err := os.MkdirTemp("", "multidex-acp-isolated-*")
		if err != nil {
			return "", fmt.Errorf("%s: create isolated workspace: %w", p.name, err)
		}
		defer os.RemoveAll(tmp)
		cwd = tmp
		noTools = true
		readOnly = true
	}
	if cwd == "" {
		cwd = os.TempDir()
	}

	inst := agentkit.Installation{
		ID:          p.kind,
		Kind:        agentkit.Kind(p.kind),
		DisplayName: p.name,
		Surface:     agentkit.SurfaceCLI,
		Protocol:    agentkit.ProtocolACP,
		Path:        p.path,
		Version:     p.version,
		Detected:    true,
		Args:        p.acpArgs,
		Env:         p.acpEnv,
	}

	driver := acp.Driver{
		ClientInfo: acp.ClientInfo{Name: "multidex", Version: "1.0"},
	}
	out, err := driver.RunTurn(ctx, agentkit.TurnRequest{
		Installation: inst,
		Cwd:          cwd,
		Model:        p.model,
		Effort:       p.effort,
		Prompt:       formatACPPrompt(system, msgs),
		NoTools:      noTools,
		ReadOnly:     readOnly || policy.managedTools,
		Callbacks: acpCallbacks(onDelta, p.reportReasoning, nil, func() error {
			return p.recordDispatch(ctx, "acp", map[string]any{"provider": "cli:" + p.kind, "model": p.model, "effort": p.effort, "prompt": formatACPPrompt(system, msgs)})
		}),
	})
	if err != nil {
		return out.Text, wrapACPError(p.name, err)
	}
	return out.Text, nil
}

func (p *cliProvider) streamACPNative(ctx context.Context, system string, msgs []Message, onDelta func(string), native NativeSessionRequest, managed bool) (CompletionResult, *NativeSessionResult, error) {
	if err := prepareNativeRequestWorkspace(native); err != nil {
		return CompletionResult{}, &NativeSessionResult{ID: native.ID, Action: native.Action, InputNotSent: true}, fmt.Errorf("%s: launch: prepare native workspace: %w", p.name, err)
	}
	promptMsgs := msgs
	sessionID := ""
	if native.Action == NativeActionResume {
		sessionID = native.ID
		promptMsgs = native.Delta
	}

	inst := agentkit.Installation{
		ID:          p.kind,
		Kind:        agentkit.Kind(p.kind),
		DisplayName: p.name,
		Surface:     agentkit.SurfaceCLI,
		Protocol:    agentkit.ProtocolACP,
		Path:        p.path,
		Version:     p.version,
		Detected:    true,
		Args:        p.acpArgs,
		Env:         p.acpEnv,
	}
	driver := acp.Driver{
		ClientInfo: acp.ClientInfo{Name: "multidex", Version: "1.0"},
	}
	out, err := driver.RunTurn(ctx, agentkit.TurnRequest{
		Installation: inst,
		SessionID:    sessionID,
		Cwd:          native.WorkDir,
		Model:        p.model,
		Effort:       p.effort,
		Prompt:       formatACPPrompt(system, promptMsgs),
		ReadOnly:     managed,
		AllowReseed:  !native.RequireResume && native.Action == NativeActionResume,
		Callbacks: acpCallbacks(onDelta, p.reportReasoning, native.OnID, func() error {
			return p.recordDispatch(ctx, "acp", map[string]any{"provider": "cli:" + p.kind, "model": p.model, "effort": p.effort, "prompt": formatACPPrompt(system, promptMsgs)})
		}),
	})
	action := native.Action
	if out.Reseeded {
		action = NativeActionCreate
	}
	nativeRes := &NativeSessionResult{
		ID:            out.SessionID,
		Action:        action,
		Reseeded:      out.Reseeded,
		InputNotSent:  out.InputNotSent,
		ExitedCleanly: err == nil,
	}
	if out.Reseeded {
		nativeRes.ReseedReason = "not_found"
	}
	if err != nil {
		return CompletionResult{Text: out.Text}, nativeRes, wrapACPError(p.name, err)
	}
	return CompletionResult{Text: out.Text}, nativeRes, nil
}

func acpCallbacks(onDelta, onThought func(string), onID func(string) error, onDispatch func() error) agentkit.TurnCallbacks {
	return agentkit.TurnCallbacks{
		OnSession:  onID,
		OnDispatch: onDispatch,
		OnDelta:    onDelta,
		OnThought:  onThought,
	}
}

func wrapACPError(name string, err error) error {
	if errors.Is(err, acp.ErrAuthRequired) {
		return fmt.Errorf("%s: authentication required — sign in via the agent CLI first (%w)", name, err)
	}
	return fmt.Errorf("%s: %w", name, err)
}
