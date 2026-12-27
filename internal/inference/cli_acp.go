// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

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
	req := agentkit.TurnRequest{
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
	}
	var out agentkit.TurnResult
	var err error
	if req.ReadOnly {
		out, err = runManagedACPTurn(ctx, driver.ClientInfo, req)
	} else {
		out, err = driver.RunTurn(ctx, req)
	}
	if err != nil {
		return out.Text, wrapACPError(p.name, err)
	}
	return out.Text, nil
}

func (p *cliProvider) streamACPNative(ctx context.Context, system string, msgs []Message, onDelta func(string), native NativeSessionRequest, managed bool) (CompletionResult, *NativeSessionResult, error) {
	if err := prepareNativeRequestWorkspace(native); err != nil {
		return CompletionResult{}, &NativeSessionResult{ID: native.ID, Action: native.Action, InputNotSent: true}, fmt.Errorf("%s: launch: prepare native workspace: %w", p.name, err)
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
	run := func(sessionID string, messages []Message) (agentkit.TurnResult, error) {
		instructions := system
		if sessionID != "" {
			instructions = "" // the session has read them
		}
		prompt := formatACPPrompt(instructions, messages)
		req := agentkit.TurnRequest{
			Installation: inst,
			SessionID:    sessionID,
			Cwd:          native.WorkDir,
			Model:        p.model,
			Effort:       p.effort,
			Prompt:       prompt,
			ReadOnly:     managed,
			Callbacks: acpCallbacks(onDelta, p.reportReasoning, native.OnID, func() error {
				return p.recordDispatch(ctx, "acp", map[string]any{"provider": "cli:" + p.kind, "model": p.model, "effort": p.effort, "prompt": prompt})
			}),
		}
		if managed {
			return runManagedACPTurn(ctx, driver.ClientInfo, req)
		}
		return driver.RunTurn(ctx, req)
	}
	nativeRes := &NativeSessionResult{Action: native.Action}
	var out agentkit.TurnResult
	var err error
	if native.Action == NativeActionResume {
		out, err = run(native.ID, native.Delta)
		if !native.RequireResume && out.InputNotSent && errors.Is(err, acp.ErrResourceNotFound) {
			nativeRes.Action, nativeRes.Reseeded, nativeRes.ReseedReason = NativeActionCreate, true, "not_found"
		}
	}
	if nativeRes.Action != NativeActionResume {
		out, err = run("", msgs) // a new session knows nothing: it gets the whole conversation
	}
	nativeRes.ID, nativeRes.InputNotSent, nativeRes.ExitedCleanly = out.SessionID, out.InputNotSent, err == nil
	if err != nil {
		return CompletionResult{Text: out.Text}, nativeRes, wrapACPError(p.name, err)
	}
	return CompletionResult{Text: out.Text, FinishReason: out.StopReason}, nativeRes, nil
}

func acpCallbacks(onDelta, onThought func(string), onID func(string) error, onDispatch func() error) agentkit.TurnCallbacks {
	return agentkit.TurnCallbacks{
		OnSession:  onID,
		OnDispatch: onDispatch,
		OnDelta:    onDelta,
		OnThought:  onThought,
	}
}

// selectManagedACPMode picks the safest advertised session mode for managed turns.
func selectManagedACPMode(modes *acp.SessionModeState) string {
	if modes == nil || len(modes.AvailableModes) == 0 {
		return ""
	}
	for _, preferred := range []string{"read-only", "readonly", "plan", "ask"} {
		for _, mode := range modes.AvailableModes {
			id := strings.ToLower(strings.TrimSpace(mode.ID))
			name := strings.ToLower(strings.TrimSpace(mode.Name))
			if id == preferred || name == preferred {
				return mode.ID
			}
		}
	}
	return ""
}

// runManagedACPTurn opens the ACP session directly so it can switch to an
// advertised read-only, plan or ask mode before sending the prompt.
func runManagedACPTurn(ctx context.Context, clientInfo acp.ClientInfo, req agentkit.TurnRequest) (agentkit.TurnResult, error) {
	if !req.Installation.Detected || req.Installation.Path == "" {
		return agentkit.TurnResult{InputNotSent: true}, agentkit.ErrAgentNotDetected
	}
	client, err := acp.Start(ctx, acp.Options{
		Command:    req.Installation.Path,
		Args:       req.Installation.Args,
		Env:        req.Installation.Env,
		Cwd:        req.Cwd,
		ClientInfo: clientInfo,
		Policy: acp.Policy{
			WorkspaceDir:  req.Cwd,
			NoTools:       req.NoTools,
			ReadOnly:      true,
			ApprovalNever: req.Permissions.ApprovalPolicy == "never",
		},
		Kind: req.Installation.Kind,
	})
	if err != nil {
		return agentkit.TurnResult{InputNotSent: true}, err
	}
	defer client.Close()

	initRes, err := client.Initialize(ctx)
	if err != nil {
		return agentkit.TurnResult{InputNotSent: true}, err
	}
	var sessResp acp.SessionResponse
	if req.SessionID != "" {
		if initRes.AgentCapabilities.CanResume() {
			sessResp, err = client.ResumeSession(ctx, req.SessionID, req.Cwd)
		} else if initRes.AgentCapabilities.LoadSession {
			sessResp, err = client.LoadSessionWithMCP(ctx, req.SessionID, req.Cwd, nil)
		} else {
			err = acp.ErrResourceNotFound
		}
	} else {
		sessResp, err = client.NewSessionWithMCP(ctx, req.Cwd, nil)
	}
	if err != nil {
		return agentkit.TurnResult{InputNotSent: true}, err
	}
	if req.Callbacks.OnSession != nil && sessResp.SessionID != "" {
		if err := req.Callbacks.OnSession(sessResp.SessionID); err != nil {
			return agentkit.TurnResult{SessionID: sessResp.SessionID, InputNotSent: true}, err
		}
	}
	if mode := selectManagedACPMode(sessResp.Modes); mode != "" && (sessResp.Modes == nil || sessResp.Modes.CurrentModeID != mode) {
		if err := client.SetMode(ctx, sessResp.SessionID, mode); err != nil {
			return agentkit.TurnResult{SessionID: sessResp.SessionID, InputNotSent: true}, err
		}
	}
	_, _, modelCfgID, _, _, effortCfgID := acp.ExtractModels(sessResp.ConfigOptions, sessResp.Models)
	if req.Model != "" && modelCfgID != "" {
		updated, err := client.SetConfigOption(ctx, sessResp.SessionID, modelCfgID, req.Model)
		if err != nil {
			return agentkit.TurnResult{SessionID: sessResp.SessionID, InputNotSent: true}, err
		}
		if len(updated) > 0 {
			_, _, _, _, _, effortCfgID = acp.ExtractModels(updated, sessResp.Models)
		}
	}
	if req.Effort != "" && effortCfgID != "" {
		if _, err := client.SetConfigOption(ctx, sessResp.SessionID, effortCfgID, req.Effort); err != nil {
			return agentkit.TurnResult{SessionID: sessResp.SessionID, InputNotSent: true}, err
		}
	}
	var (
		mu      sync.Mutex
		text    strings.Builder
		thought strings.Builder
	)
	client.SetUpdateHandler(func(sessionID string, update acp.SessionUpdate) {
		if sessionID != "" && sessionID != sessResp.SessionID {
			return
		}
		switch update.SessionUpdate {
		case "agent_message_chunk":
			if update.Content != nil && update.Content.Text != "" {
				mu.Lock()
				text.WriteString(update.Content.Text)
				mu.Unlock()
				if req.Callbacks.OnDelta != nil {
					req.Callbacks.OnDelta(update.Content.Text)
				}
			}
		case "agent_thought_chunk":
			if update.Content != nil && update.Content.Text != "" {
				mu.Lock()
				thought.WriteString(update.Content.Text)
				mu.Unlock()
				if req.Callbacks.OnThought != nil {
					req.Callbacks.OnThought(update.Content.Text)
				}
			}
		}
	})
	dispatched := false
	res, err := client.Prompt(ctx, sessResp.SessionID, []acp.ContentBlock{{Type: "text", Text: req.Prompt}}, func() error {
		if req.Callbacks.OnDispatch != nil {
			if err := req.Callbacks.OnDispatch(); err != nil {
				return err
			}
		}
		dispatched = true
		return nil
	})
	mu.Lock()
	out := agentkit.TurnResult{
		SessionID:    sessResp.SessionID,
		Text:         text.String(),
		Thought:      thought.String(),
		StopReason:   res.StopReason,
		InputNotSent: !dispatched,
	}
	mu.Unlock()
	return out, err
}

func wrapACPError(name string, err error) error {
	if errors.Is(err, acp.ErrAuthRequired) {
		return fmt.Errorf("%s: authentication required — sign in via the agent CLI first (%w)", name, err)
	}
	return fmt.Errorf("%s: %w", name, err)
}
