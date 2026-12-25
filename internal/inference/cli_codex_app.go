// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/codexapp"
)

// Only a public native request with OnSteer or OnQuestion uses app-server. Plain
// CLI calls and isolated structured workers retain their existing exec path.
// Registry-owned calls retain a healthy app-server between host tool actions.
type nativeCodexClient interface {
	Request(context.Context, string, any, any) error
	Notifications() <-chan codexapp.Notification
	Done() <-chan struct{}
	Err() error
	Close() error
	CloseGracefully(context.Context) error
}

type nativeCodexStarter func(context.Context, string, codexapp.ClientInfo, codexapp.StartOptions) (nativeCodexClient, error)

func (p *cliProvider) runCodexAppAttempt(ctx context.Context, system string, messages []Message, onDelta func(string), native NativeSessionRequest, managed bool, action, id string) (attempt nativeAttempt, resultErr error) {
	attempt.id = id
	attempt.inputNotSent = true
	prompt := codexNativeInput(system, messages, native, managed, action)
	if err := validateCodexIntake(prompt); err != nil {
		return attempt, err
	}
	var lease *codexAppLease
	var runtime *codexAppRuntime
	if p.codexPool != nil {
		var err error
		lease, err = p.codexPool.acquire(ctx, id, p.codexRuntimeConfig(system, native, managed))
		if err != nil {
			return attempt, err
		}
		runtime = lease.runtime
		defer func() { p.codexPool.release(lease, attempt.runtimeReusable && resultErr == nil) }()
	}
	reused := runtime != nil
	if runtime == nil && lease != nil {
		runtime = newCodexAppRuntime()
	}
	if runtime != nil {
		defer func() {
			if !attempt.runtimeReusable || resultErr != nil {
				_ = runtime.close(false)
			}
		}()
	}
	removeArtifact := p.removeIsolationArtifact
	if removeArtifact == nil {
		removeArtifact = removeCLIIsolationArtifact
	}
	args := []string{"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`}
	var descendants *codexDescendants
	if runtime != nil {
		descendants = runtime.descendants
	} else {
		descendants = newCodexDescendants(ctx)
		defer descendants.close()
	}
	var questions *codexQuestionBridge
	if native.OnQuestion != nil {
		questions = newCodexQuestionBridge(ctx, native.OnQuestion)
		questions.descendants = descendants
		defer questions.cancel()
		args = append(args, "--enable", "default_mode_request_user_input")
	}
	instructionPath := ""
	var cleanup func() error
	if reused {
		// Process configuration is part of the lease fingerprint. The resident
		// root and its original instruction artifact remain in force.
	} else if managed && native.Imported {
		args = append(args, "--disable", "shell_tool")
	} else if managed {
		overrides, removeInstructions, err := codexManagedArgs(system, removeArtifact)
		if err != nil {
			return attempt, err
		}
		cleanup = removeInstructions
		if runtime != nil {
			runtime.cleanup = cleanup
		} else {
			defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(overrides[1], "model_instructions_file=")), &instructionPath); err != nil {
			return attempt, err
		}
		args = append(args, overrides...)
	}
	var client nativeCodexClient
	if reused {
		client = runtime.client
	} else {
		command := &exec.Cmd{Path: p.path, Args: append([]string{p.path, "app-server", "--listen", "stdio://"}, args...), Dir: native.WorkDir}
		if err := p.recordCLIDispatch(ctx, "codex", command, "", instructionPath, nil, ""); err != nil {
			return attempt, err
		}
		options := codexapp.StartOptions{Cwd: native.WorkDir, Args: args}
		if questions != nil {
			options.OnUserInput = questions.request
			if runtime != nil {
				options.OnUserInput = runtime.question
			}
		}
		if p.commandContext != nil {
			options.Command = func(path string, args ...string) *exec.Cmd {
				return p.commandContext(context.WithoutCancel(ctx), path, args...)
			}
		}
		start := p.codexAppStart
		if start == nil {
			start = func(ctx context.Context, path string, info codexapp.ClientInfo, options codexapp.StartOptions) (nativeCodexClient, error) {
				return codexapp.StartWithOptions(ctx, path, info, options)
			}
		}
		var err error
		client, err = start(ctx, p.path, codexapp.ClientInfo{Name: "quardexus_multidex", Title: "Multidex", Version: "1"}, options)
		if err != nil {
			if runtime != nil {
				_ = runtime.close(false)
			}
			return attempt, fmt.Errorf("%s: app-server launch: %w", p.name, err)
		}
		if runtime != nil {
			runtime.client = client
			if err := p.codexPool.install(lease, runtime); err != nil {
				_ = runtime.close(false)
				return attempt, err
			}
		}
	}
	var call *codexAppCall
	if runtime != nil {
		call = runtime.attach(p, questions)
		client = call
		defer call.detach("")
		if !reused {
			runtime.descendants.lookup = runtime.lookup
			go runtime.pump()
		}
	} else {
		defer client.Close()
	}
	if runtime == nil {
		descendants.lookup = func(lookupCtx context.Context, threadID string) (codexThreadMetadata, error) {
			params := map[string]any{"threadId": threadID, "includeTurns": false}
			var response struct {
				Thread codexThreadMetadata `json:"thread"`
			}
			if err := p.recordCodexAppDispatch(lookupCtx, "thread/read", params); err != nil {
				return response.Thread, err
			}
			err := client.Request(lookupCtx, "thread/read", params, &response)
			return response.Thread, err
		}
	}
	var pending []codexapp.Notification
	request := func(method string, params any, result any) error {
		if err := p.recordCodexAppDispatch(ctx, method, params); err != nil {
			return err
		}
		return codexAppRequest(ctx, client, method, params, result, &pending)
	}
	if !reused {
		params := map[string]any{"cwd": native.WorkDir, "sandbox": "read-only", "approvalPolicy": "never"}
		if p.model != "" {
			params["model"] = p.model
		}
		config := map[string]any{}
		if questions != nil {
			config["features.default_mode_request_user_input"] = true
		}
		if p.effort != "" {
			config["model_reasoning_effort"] = p.effort
		}
		if managed {
			config["features.shell_tool"] = false
			if !native.Imported {
				params["baseInstructions"] = system
				config["model_instructions_file"] = instructionPath
			}
		}
		if len(config) != 0 {
			params["config"] = config
		}
		method := "thread/start"
		if action == NativeActionResume {
			method, params["threadId"] = "thread/resume", id
			params["excludeTurns"] = true
		}
		var thread struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
			Cwd            string `json:"cwd"`
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        struct {
				Type string `json:"type"`
			} `json:"sandbox"`
		}
		if err := request(method, params, &thread); err != nil {
			if classified := agentkit.ClassifySessionFailure(agentkit.KindCodex, err.Error(), nil, id); classified != nil {
				return attempt, classified
			}
			return attempt, fmt.Errorf("%s: %s: %w", p.name, method, err)
		}
		if err := agentkit.ValidateNativeID(agentkit.KindCodex, thread.Thread.ID); err != nil {
			return attempt, fmt.Errorf("Codex app-server returned an invalid thread id: %w", err)
		}
		if err := agentkit.ClassifySessionFailure(agentkit.KindCodex, "", []string{thread.Thread.ID}, id); err != nil {
			return attempt, err
		}
		sameFolder := filepath.Clean(thread.Cwd) == filepath.Clean(native.WorkDir) || agentkit.SameWorkingDirectory(thread.Cwd, native.WorkDir)
		if !sameFolder || thread.ApprovalPolicy != "never" || thread.Sandbox.Type != "readOnly" {
			return attempt, fmt.Errorf("Codex app-server did not confirm the requested workspace and read-only policy")
		}
		attempt.id = thread.Thread.ID
		descendants.bindRoot(attempt.id)
		if lease != nil {
			if err := p.codexPool.bind(lease, attempt.id); err != nil {
				return attempt, err
			}
		}
		if native.OnID != nil && attempt.id != id {
			if err := native.OnID(attempt.id); err != nil {
				return attempt, fmt.Errorf("record Codex native session: %w", err)
			}
		}
	}
	turnParams := map[string]any{"threadId": attempt.id, "input": codexAppTextInput(prompt), "cwd": native.WorkDir,
		"approvalPolicy": "never", "sandboxPolicy": map[string]string{"type": "readOnly"}}
	if p.model != "" {
		turnParams["model"] = p.model
	}
	if p.effort != "" {
		turnParams["effort"] = p.effort
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	attempt.inputNotSent = false // An RPC send without a reply is ambiguous.
	if err := request("turn/start", turnParams, &started); err != nil {
		var rejection *codexapp.RPCError
		if errors.As(err, &rejection) {
			if quota := cliQuotaMessage(rejection.Message); quota != nil {
				quota.Cause = fmt.Errorf("Codex app-server turn/start: %w", err)
				closeErr := closeCodexAppTerminal(ctx, client, "shutdown after turn/start rejection")
				attempt.exitedCleanly = closeErr == nil && ctx.Err() == nil
				if closeErr == nil && ctx.Err() == nil && codexQuotaBootstrapOnly(pending, attempt.id) {
					quota.RetryMode = "unsubmitted"
				}
				return attempt, errors.Join(quota, closeErr, ctx.Err())
			}
		}
		return attempt, fmt.Errorf("Codex app-server turn/start: %w", err)
	}
	if strings.TrimSpace(started.Turn.ID) == "" || len(started.Turn.ID) > 256 {
		return attempt, fmt.Errorf("Codex app-server returned an invalid active turn id")
	}
	steerer := &codexNativeSteerer{ctx: ctx, client: client, provider: p, threadID: attempt.id, turnID: started.Turn.ID, active: true}
	if questions != nil {
		questions.activate(attempt.id, started.Turn.ID)
	}
	if native.OnSteer != nil {
		native.OnSteer(steerer)
	}
	// The host's nil callback can wait for an in-flight RPC and its durable
	// receipt. It must never run on AgentKit's RPC reader goroutine.
	var clearOnce sync.Once
	clearSteerer := func() {
		clearOnce.Do(func() {
			done := make(chan struct{})
			go func() {
				steerer.finish()
				if native.OnSteer != nil {
					native.OnSteer(nil)
				}
				close(done)
			}()
			// A late receipt can arrive behind terminal notifications. Keep
			// draining while the host commits it, so the bounded RPC reader
			// cannot deadlock against this completion barrier.
			for {
				select {
				case <-done:
					return
				case _, ok := <-client.Notifications():
					if !ok {
						<-done
						return
					}
				}
			}
		})
	}
	defer clearSteerer()
	state := codexAppTurn{threadID: attempt.id, turnID: started.Turn.ID, progress: &compactionProgress{report: p.reportProgress}, descendants: descendants}
	terminal := false
	var err error
	for !terminal && err == nil {
		var event codexapp.Notification
		if len(pending) != 0 {
			event, pending = pending[0], pending[1:]
		} else {
			select {
			case <-ctx.Done():
				interruptCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = client.Request(interruptCtx, "turn/interrupt", map[string]string{"threadId": attempt.id, "turnId": started.Turn.ID}, nil)
				cancel()
				err = ctx.Err()
				continue
			// Closed on every exit, after the last event. Watching Done as well
			// could miss a terminal event that is still queued.
			case eventValue, ok := <-client.Notifications():
				if !ok {
					err = errors.Join(ErrIncompleteResponse, codexAppExit(ctx, client))
					continue
				}
				event = eventValue
			}
		}
		terminal, err = state.apply(event)
	}
	if runtime == nil {
		descendants.close()
	}
	if questions != nil {
		questions.cancel()
	}
	clearSteerer()
	// Once nil has fenced the host's receipt, no accepted message can race the
	// native cursor. A transport ambiguity must also make that cursor suspect.
	if steerer.uncertain {
		err = errors.Join(err, ErrNativeSteerUncertain)
	}
	attempt.reply, attempt.usage, attempt.compacted = state.text, state.usage(), state.progress.occurred
	if terminal && err == nil && ctx.Err() == nil && runtime != nil && runtime.alive() {
		// A native terminal is sufficient for the next turn on this still-live
		// runtime. Do not claim an OS process exit that has not happened.
		attempt.runtimeReusable = true
		call.detach(started.Turn.ID)
	} else if terminal {
		closeErr := closeCodexAppTerminal(ctx, client, "post-turn shutdown")
		attempt.exitedCleanly = closeErr == nil && ctx.Err() == nil
		err = errors.Join(err, closeErr)
	}
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	// Do not infer FailureSettled from app-server's terminal plus status 0.
	// AgentKit CloseGracefully drains/discards notifications after stdin closes;
	// that unobserved tail cannot prove absence of later native actions. Existing
	// quota continuation keeps its separate, narrower admission contract.
	if terminal && state.quota != nil {
		quota := *state.quota
		quota.Cause = err
		if ctx.Err() == nil && attempt.exitedCleanly && !steerer.uncertain && !state.quotaUnsafe && attempt.reply == "" {
			quota.RetryMode = "continue"
		}
		err = &quota
	}
	if err == nil && onDelta != nil && attempt.reply != "" {
		onDelta(attempt.reply)
		attempt.forwarded = true
	}
	return attempt, err
}

func codexAppTextInput(text string) []map[string]any {
	return []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
}

func (p *cliProvider) recordCodexAppDispatch(ctx context.Context, method string, params any) error {
	return p.recordDispatch(ctx, "cli-rpc", map[string]any{"agent": "codex", "method": method, "params": params})
}

// codexAppExit returns why the app-server ended, which is known only a moment
// after its last event.
func codexAppExit(ctx context.Context, client nativeCodexClient) error {
	select {
	case <-client.Done():
	case <-ctx.Done():
	}
	return client.Err()
}

// Drain notifications during bootstrap RPCs too: AgentKit's bounded output
// channel must not block a large resumed thread before its RPC reply arrives.
func codexAppRequest(ctx context.Context, client nativeCodexClient, method string, params, result any, pending *[]codexapp.Notification) error {
	bytes := 0
	for _, event := range *pending {
		bytes += len(event.Params)
	}
	done := make(chan error, 1)
	go func() { done <- client.Request(ctx, method, params, result) }()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-client.Notifications():
			if !ok {
				select {
				case err := <-done:
					return err
				default:
				}
				return errors.Join(io.EOF, codexAppExit(ctx, client))
			}
			bytes += len(event.Params)
			if len(*pending) >= 1024 || bytes > 16<<20 {
				return fmt.Errorf("Codex app-server bootstrap event limit exceeded")
			}
			*pending = append(*pending, event)
		}
	}
}

type codexNativeSteerer struct {
	mu                sync.Mutex
	ctx               context.Context
	client            nativeCodexClient
	provider          *cliProvider
	threadID, turnID  string
	active, uncertain bool
}

func (s *codexNativeSteerer) finish() { s.mu.Lock(); s.active = false; s.mu.Unlock() }

func (s *codexNativeSteerer) Steer(ctx context.Context, messages []Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.ctx.Err() != nil || ctx.Err() != nil || len(messages) == 0 {
		return ErrNativeSteerUnavailable
	}
	for _, message := range messages {
		if message.Role != "user" {
			return fmt.Errorf("%w: only new user input is accepted", ErrNativeSteerUnavailable)
		}
	}
	if err := s.provider.ValidateAttachments(ctx, messageAttachments(messages)); err != nil {
		return fmt.Errorf("%w: %v", ErrNativeSteerUnavailable, err)
	}
	text := nativeDeltaText(messages)
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: empty input", ErrNativeSteerUnavailable)
	}
	if err := validateCodexIntake(text); err != nil {
		return errors.Join(ErrNativeSteerUnavailable, err)
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	stop := context.AfterFunc(s.ctx, cancel)
	defer func() { stop(); cancel() }()
	params := map[string]any{"threadId": s.threadID, "expectedTurnId": s.turnID, "input": codexAppTextInput(text)}
	if err := s.provider.recordCodexAppDispatch(callCtx, "turn/steer", params); err != nil {
		return fmt.Errorf("%w: %v", ErrNativeSteerUnavailable, err)
	}
	if callCtx.Err() != nil {
		return ErrNativeSteerUnavailable
	}
	var receipt struct {
		TurnID string `json:"turnId"`
	}
	err := s.client.Request(callCtx, "turn/steer", params, &receipt)
	if err == nil && receipt.TurnID == s.turnID {
		return nil
	}
	var rejected *codexapp.RPCError
	if errors.As(err, &rejected) && (rejected.Code == -32600 || rejected.Code == -32601 || rejected.Code == -32602) {
		return fmt.Errorf("%w: %v", ErrNativeSteerUnavailable, err)
	}
	s.uncertain = true
	return fmt.Errorf("%w: no exact active-turn receipt", ErrNativeSteerUncertain)
}

type codexAppItem struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Phase string `json:"phase"`
}

type codexAppTurn struct {
	threadID, turnID, text, notice string
	message                        bool
	progress                       *compactionProgress
	baseline, totals               map[string]json.RawMessage
	context, window                *int64 // the last model call's input and the model's window
	quota                          *CLIQuotaError
	quotaUnsafe                    bool
	descendants                    *codexDescendants
}

func (s *codexAppTurn) item(item codexAppItem) {
	if item.Type != "userMessage" {
		s.quotaUnsafe = true
	}
	if item.Type == "contextCompaction" {
		s.progress.set(true)
		s.progress.set(false)
	}
	if item.Type == "agentMessage" && item.Phase != "commentary" {
		s.text, s.message = item.Text, true
	}
}

func (s *codexAppTurn) apply(event codexapp.Notification) (bool, error) {
	if s.descendants == nil {
		s.descendants = newCodexDescendants(context.Background())
		s.descendants.bindRoot(s.threadID)
	}
	if s.descendants.observe(event) {
		// Native children and unrelated background threads never supply this
		// turn's answer, terminal, usage, errors or compaction progress.
		s.quotaUnsafe = true
		return false, nil
	}
	type turnData struct {
		ID     string          `json:"id"`
		Status string          `json:"status"`
		Items  []codexAppItem  `json:"items"`
		Error  json.RawMessage `json:"error"`
	}
	type errorData struct {
		Message string `json:"message"`
	}
	type usageData struct {
		Total  map[string]json.RawMessage `json:"total"`
		Last   map[string]json.RawMessage `json:"last"`
		Window json.RawMessage            `json:"modelContextWindow"`
	}
	type identity struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	type threadData struct {
		ID string `json:"id"`
	}
	var params struct {
		identity
		Thread     threadData
		Item       codexAppItem `json:"item"`
		Turn       turnData
		Error      errorData
		TokenUsage usageData
	}
	// Decode only the fields defined for this method. Service notifications may
	// legitimately reuse names with different shapes, such as an MCP startup
	// notification's string error versus a turn error's message object.
	var target any
	switch event.Method {
	case "turn/started", "turn/completed":
		target = &struct {
			ThreadID *string   `json:"threadId"`
			Turn     *turnData `json:"turn"`
		}{&params.ThreadID, &params.Turn}
	case "item/started", "item/completed":
		target = &struct {
			*identity
			Item *codexAppItem `json:"item"`
		}{&params.identity, &params.Item}
	case "thread/tokenUsage/updated":
		target = &struct {
			*identity
			TokenUsage *usageData `json:"tokenUsage"`
		}{&params.identity, &params.TokenUsage}
	case "error":
		target = &struct {
			*identity
			Error *errorData `json:"error"`
		}{&params.identity, &params.Error}
	case "thread/started":
		target = &struct {
			Thread *threadData `json:"thread"`
		}{&params.Thread}
	case "thread/compacted":
		target = &params.identity
	case "thread/status/changed":
		target = &struct {
			ThreadID *string `json:"threadId"`
		}{&params.ThreadID}
	case "account/rateLimits/updated":
		// Account status does not execute an action or carry turn identity.
		return false, nil
	default:
		// Unknown and service events must not abort a turn, but cannot prove that
		// continuing after a quota failure is safe.
		s.quotaUnsafe = true
		return false, nil
	}
	if err := json.Unmarshal(event.Params, target); err != nil {
		// Method is bounded by the switch above; no provider payload reaches the
		// diagnostic. Preserve protocol slashes and camelCase for troubleshooting.
		return false, fmt.Errorf("Codex app-server malformed %s event", event.Method)
	}
	if params.ThreadID != "" && params.ThreadID != s.threadID || params.Thread.ID != "" && params.Thread.ID != s.threadID {
		return false, fmt.Errorf("Codex app-server event belongs to another thread")
	}
	switch event.Method {
	case "turn/started", "turn/completed":
		if params.ThreadID != s.threadID || params.Turn.ID != s.turnID {
			return false, fmt.Errorf("Codex app-server turn event omitted its exact identity")
		}
	case "item/started", "item/completed", "thread/tokenUsage/updated":
		if params.ThreadID != s.threadID || params.TurnID == "" {
			return false, fmt.Errorf("Codex app-server item event omitted its exact identity")
		}
	}
	if event.Method == "thread/tokenUsage/updated" && params.TurnID != s.turnID {
		s.baseline = params.TokenUsage.Total
		return false, nil
	}
	if params.TurnID != "" && params.TurnID != s.turnID || params.Turn.ID != "" && params.Turn.ID != s.turnID {
		return false, fmt.Errorf("Codex app-server event belongs to another active turn")
	}
	switch event.Method {
	case "item/started":
		if params.Item.Type != "userMessage" {
			s.quotaUnsafe = true
		}
		s.progress.set(params.Item.Type == "contextCompaction")
	case "item/completed":
		s.item(params.Item)
	case "thread/compacted":
		s.quotaUnsafe = true
		s.progress.set(true)
		s.progress.set(false)
	case "thread/tokenUsage/updated":
		lastUsage, _ := json.Marshal(params.TokenUsage.Last)
		if !cliQuotaZeroUsage(lastUsage) {
			s.quotaUnsafe = true
		}
		if s.baseline == nil {
			s.baseline = codexUsageDifference(params.TokenUsage.Total, params.TokenUsage.Last)
		}
		s.totals = params.TokenUsage.Total
		// The last call's input (cached share included) is what the thread's
		// context now holds.
		if input := positiveUsageCount(params.TokenUsage.Last["inputTokens"]); input != nil {
			s.context = input
		}
		if window := positiveUsageCount(params.TokenUsage.Window); window != nil {
			s.window = window
		}
	case "error":
		s.notice = clipDiagnosticHead(params.Error.Message)
	case "turn/completed":
		for _, item := range params.Turn.Items {
			s.item(item)
		}
		s.progress.set(false)
		if params.Turn.Status != "completed" {
			var failure struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(params.Turn.Error, &failure)
			if params.Turn.Status == "failed" {
				s.quota = decodeCLIQuota(params.Turn.Error)
			}
			return true, fmt.Errorf("Codex turn %s: %s", cliVocabularyName(params.Turn.Status), clipDiagnosticHead(failure.Message))
		}
		if !s.message {
			return true, fmt.Errorf("Codex app-server: %w", ErrIncompleteResponse)
		}
		return true, nil
	case "turn/started", "thread/started", "thread/status/changed":
		// Session status does not execute an action.
	default:
		s.quotaUnsafe = true
	}
	return false, nil
}

func codexUsageDifference(total, previous map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, key := range []string{"inputTokens", "cachedInputTokens", "cacheWriteInputTokens", "outputTokens"} {
		a, b := optionalUsageCount(total[key]), optionalUsageCount(previous[key])
		if a != nil && b != nil && *a >= *b {
			out[key], _ = json.Marshal(*a - *b)
		}
	}
	return out
}

func (s *codexAppTurn) usage() *CompletionUsage {
	counts := codexUsageDifference(s.totals, s.baseline)
	if len(counts) == 0 && s.context == nil {
		return nil
	}
	return &CompletionUsage{Source: "codex.app_server_turn", Precision: "reported", InputTokens: optionalUsageCount(counts["inputTokens"]),
		OutputTokens: optionalUsageCount(counts["outputTokens"]), CacheReadTokens: optionalUsageCount(counts["cachedInputTokens"]), CacheWriteTokens: optionalUsageCount(counts["cacheWriteInputTokens"]),
		ContextTokens: s.context, ContextWindowTokens: s.window}
}
