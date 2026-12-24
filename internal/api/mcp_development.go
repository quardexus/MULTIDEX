// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/securematerial"
)

const mcpDevelopmentRecordLimit = 4 << 20
const mcpDevelopmentTimeout = 30 * time.Minute
const mcpDevelopmentMaxActive = 8

var mcpDevelopmentOwnerPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// MCP uses the native developer adapters, but owns its transport-independent
// operation journal. A JSON-RPC connection disappearing must never duplicate
// an installation, a network write or an accepted DOM action.
type mcpDevelopmentRuntime struct {
	mu     sync.Mutex
	root   string
	host   agent.ToolHost
	active map[string]*mcpDevelopmentRecord
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	// Substitution is used by bounded dispatch tests; production always uses
	// the native adapters and app-bus below.
	execute func(context.Context, agent.CallScope, string, map[string]interface{}, map[string]interface{}, func(agent.ToolIntent) error) agent.ToolReceipt
}

type mcpDevelopmentRecord struct {
	Format          string             `json:"format"`
	Owner           string             `json:"owner"`
	RequestID       string             `json:"request_id"`
	Fingerprint     string             `json:"fingerprint"`
	Name            string             `json:"name"`
	Arguments       json.RawMessage    `json:"arguments"`
	State           string             `json:"state"`
	CreatedAt       time.Time          `json:"created_at"`
	UpdatedAt       time.Time          `json:"updated_at"`
	Intent          *agent.ToolIntent  `json:"intent,omitempty"`
	Receipt         *agent.ToolReceipt `json:"receipt,omitempty"`
	CancelRequested bool               `json:"cancel_requested,omitempty"`
	// Process-local controls never become saved request identity.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func mcpDevelopmentAllowed(name string) bool {
	switch name {
	case "stacks.list", "stacks.probe", "stacks.attach", "stacks.prepare", "stacks.status", "stacks.cancel", "stacks.remove", "stacks.preferences", "stacks.register", "stacks.update", "stacks.import", "stacks.resource", "projects.plan", "projects.configure", "projects.status":
		return true
	case "apps.list", "apps.describe", "apps.call", "sources.versions", "sources.open", "sources.list", "sources.read", "sources.search", "apps.stage", "apps.dependencies", "apps.build", "apps.build_status", "apps.install", "ui.windows", "ui.call", "host.call", "main_agent.call":
		return true
	}
	return false
}

func (s *Server) getMCPDevelopmentRuntime() (*mcpDevelopmentRuntime, error) {
	if s == nil || s.securityDir == "" || s.appBus == nil {
		return nil, errors.New("protected development storage and the application bus are required")
	}
	s.mcpDevelopmentMu.Lock()
	defer s.mcpDevelopmentMu.Unlock()
	if s.mcpDevelopment != nil {
		return s.mcpDevelopment, nil
	}
	if s.mcpDevelopmentClosed {
		return nil, errors.New("the developer runtime is shutting down")
	}
	root := filepath.Join(s.securityDir, "mcp-development", "requests")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if err := mcpDevelopmentRealDirectory(root); err != nil {
		return nil, err
	}
	if err := securematerial.SyncDirectory(filepath.Dir(root)); err != nil {
		return nil, err
	}
	runtimeCtx, cancel := context.WithCancel(context.Background())
	runtime := &mcpDevelopmentRuntime{root: root, host: newAgentDevelopmentToolHost(s), active: make(map[string]*mcpDevelopmentRecord), ctx: runtimeCtx, cancel: cancel}
	if runtime.host == nil {
		cancel()
		return nil, errors.New("native development adapters are unavailable")
	}
	s.mcpDevelopment = runtime
	return runtime, nil
}

func mcpDevelopmentRealDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("development storage is not a real directory")
	}
	return nil
}

func mcpDevelopmentRequestKey(owner, id string) (string, error) {
	if !mcpDevelopmentOwnerPattern.MatchString(owner) || id == "" || len(id) > 256 || strings.TrimSpace(id) != id || strings.ContainsAny(id, "\x00\r\n") {
		return "", errors.New("a valid workspace and a nonempty mdx/dedup_key of at most 256 bytes are required")
	}
	digest := sha256.Sum256([]byte(owner + "\x00" + id))
	return hex.EncodeToString(digest[:]), nil
}

func (runtime *mcpDevelopmentRuntime) save(key string, record *mcpDevelopmentRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err = mcpDevelopmentRealDirectory(runtime.root); err != nil {
		return err
	}
	return securematerial.Write(filepath.Join(runtime.root, key+".json"), raw, mcpDevelopmentRecordLimit)
}

func (runtime *mcpDevelopmentRuntime) load(key, owner, id string) (*mcpDevelopmentRecord, error) {
	path := filepath.Join(runtime.root, key+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("development receipt is not a regular protected record")
	}
	raw, err := securematerial.Read(path, mcpDevelopmentRecordLimit)
	if err != nil {
		return nil, err
	}
	var record mcpDevelopmentRecord
	if json.Unmarshal(raw, &record) != nil || record.Format != "mdx-mcp-development/1" || record.Owner != owner || record.RequestID != id || !mcpDevelopmentAllowed(record.Name) {
		return nil, errors.New("development receipt identity is invalid")
	}
	return &record, nil
}

func mcpDevelopmentPending(record *mcpDevelopmentRecord) agent.ToolReceipt {
	return agentToolResult(map[string]interface{}{"state": "pending", "request_id": record.RequestID, "tool": record.Name, "started_at": record.CreatedAt, "cancel_requested": record.CancelRequested, "next": "Read this request with development__status; do not submit a new request ID."})
}

func mcpDevelopmentUnknown(record *mcpDevelopmentRecord) agent.ToolReceipt {
	receipt := agentToolFailure("outcome_unknown", "The saved operation has no confirmed final receipt. It was not replayed. Inspect the existing artifact, installed package or external action before deciding what to do next.")
	receipt.MayHaveExecuted = record.Intent != nil
	if record.Intent != nil {
		receipt.CallID = record.Intent.CallID
	}
	result := map[string]interface{}{"state": "unknown", "request_id": record.RequestID, "tool": record.Name}
	if record.Receipt != nil {
		// Preserve the exact native evidence (including its error, partial
		// result and call ID) without presenting it as permission to replay.
		result["original_receipt"] = record.Receipt
		receipt.MayHaveExecuted = receipt.MayHaveExecuted || record.Receipt.MayHaveExecuted
		if receipt.CallID == "" {
			receipt.CallID = record.Receipt.CallID
		}
	}
	if recovery := mcpDevelopmentRecovery(record); recovery != nil {
		result["recovery"] = recovery
	}
	receipt.Result, _ = json.Marshal(result)
	return receipt
}

// Expose only identifiers committed before native main-agent dispatch. Never
// infer a request from mutable session state or return prompt/provider bodies.
func mcpDevelopmentRecovery(record *mcpDevelopmentRecord) map[string]string {
	if record.Name != "main_agent.call" || record.Intent == nil || record.Intent.Capability != "main_agent.call:send" {
		return nil
	}
	var intent struct {
		Action   string `json:"action"`
		Recovery struct {
			SessionID string `json:"session_id"`
			RequestID string `json:"native_request_id"`
		} `json:"recovery"`
	}
	if len(record.Intent.Args) > mcpDevelopmentRecordLimit || json.Unmarshal(record.Intent.Args, &intent) != nil || intent.Action != "send" {
		return nil
	}
	validID := func(id string) bool {
		return id != "" && len(id) <= 128 && strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
	}
	if !validID(intent.Recovery.SessionID) || !validID(intent.Recovery.RequestID) || !strings.HasPrefix(intent.Recovery.RequestID, "mcp-") || !mcpDevelopmentOwnerPattern.MatchString(strings.TrimPrefix(intent.Recovery.RequestID, "mcp-")) {
		return nil
	}
	return map[string]string{"session_id": intent.Recovery.SessionID, "native_request_id": intent.Recovery.RequestID}
}

func mcpDevelopmentReceipt(record *mcpDevelopmentRecord, replay bool) agent.ToolReceipt {
	if record.State == "pending" {
		return mcpDevelopmentPending(record)
	}
	if record.State == "unknown" || record.Receipt == nil {
		return mcpDevelopmentUnknown(record)
	}
	receipt := *record.Receipt
	if replay {
		receipt.IdemHit = true
	}
	return receipt
}

func (s *Server) mcpDevelopmentNeedsJournal(name string, args map[string]interface{}) bool {
	if mcpHostNeedsJournal(name, args) {
		return true
	}
	switch name {
	case "sources.open", "apps.stage", "apps.dependencies", "apps.build", "apps.install", "ui.call", "stacks.probe", "stacks.attach", "stacks.prepare", "stacks.cancel", "stacks.remove", "stacks.preferences", "stacks.register", "stacks.update", "stacks.import", "projects.plan", "projects.configure":
		return true
	case "apps.call":
		app, _ := args["app"].(string)
		tool, _ := args["tool"].(string)
		view, exists := s.appBus.Registry().Capability(app, tool)
		return !exists || view.Tool.SideEffects != "read" || view.Tool.Confirm
	}
	return false
}

func (s *Server) mcpDevelopmentCall(ctx context.Context, session *mcpSession, name string, args, meta map[string]interface{}) agent.ToolReceipt {
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", "The MCP request was cancelled before admission")
	}
	if !mcpDevelopmentAllowed(name) {
		return agentToolFailure("unsupported_tool", "Only documented MCP actions are exposed by this adapter")
	}
	if denied := s.authorizeMCPNative(name, args); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	if session == nil || !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return agentToolFailure("workspace_required", "Initialize a development workspace before calling developer tools")
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return agentToolFailure("host_unavailable", "Protected module development storage is unavailable")
	}
	contract, exists := agent.ToolContractForMode(name, "tools/8")
	if !exists {
		contract, exists = mcpHostContract(name)
	}
	if !exists {
		return agentToolFailure("unsupported_tool", "The native tool contract is unavailable")
	}
	raw, err := json.Marshal(args)
	if err != nil || len(raw) > appbus.MaxArgsBytes {
		return agentToolFailure("invalid_args", "Developer arguments must fit the native 256 KiB tool budget")
	}
	normalized, err := agentActionArgs(contract, raw)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	// Approval belongs to transport metadata, never to the operation identity.
	// args.plan_id is supported for native-schema parity but not fingerprinted.
	planID, _ := meta["mdx/plan_id"].(string)
	if argPlan, ok := normalized["plan_id"].(string); ok {
		if planID != "" && argPlan != "" && planID != argPlan {
			return agentToolFailure("invalid_args", "Conflicting approval plan IDs")
		}
		if planID == "" {
			planID = argPlan
		}
		delete(normalized, "plan_id")
	}
	raw, err = json.Marshal(normalized)
	if err != nil {
		return agentToolFailure("invalid_args", "Developer arguments cannot be encoded")
	}
	requestID, _ := meta["mdx/dedup_key"].(string)
	journal := s.mcpDevelopmentNeedsJournal(name, normalized) || requestID != ""
	if !journal {
		runtime.mu.Lock()
		closed := runtime.closed
		runtime.mu.Unlock()
		if closed {
			return agentToolFailure("host_unavailable", "The developer runtime is shutting down")
		}
		scope := agent.CallScope{SessionID: "mcp/" + session.Workspace, TurnID: "mcp-read", StepID: randomSessionID(), Mode: "tools/8"}
		return s.executeMCPDevelopment(ctx, runtime, scope, name, normalized, map[string]interface{}{"mdx/plan_id": planID}, func(agent.ToolIntent) error { return nil })
	}
	key, err := mcpDevelopmentRequestKey(session.Workspace, requestID)
	if err != nil {
		receipt := agentToolFailure("request_id_required", err.Error())
		receipt.Error.Hint = "Ordinary MCP clients can use development__call with tool, arguments and a stable request_id; custom transport metadata is not required."
		return receipt
	}
	fingerprint := sha256.Sum256(append([]byte(name+"\n"), raw...))
	fingerprintText := hex.EncodeToString(fingerprint[:])
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if live := runtime.active[key]; live != nil {
		if live.Fingerprint != fingerprintText {
			return agentToolFailure("request_conflict", "This request ID already belongs to different arguments")
		}
		return mcpDevelopmentPending(live)
	}
	saved, err := runtime.load(key, session.Workspace, requestID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return agentToolFailure("journal_failed", "The saved request could not be verified; no action was dispatched")
	}
	if saved != nil {
		if saved.Fingerprint != fingerprintText {
			return agentToolFailure("request_conflict", "This request ID already belongs to different arguments")
		}
		if saved.State == "pending" {
			// A restarted host has no live worker for this record. No operation is
			// reissued merely because its original connection/worker disappeared.
			saved.State, saved.UpdatedAt = "unknown", time.Now().UTC()
			_ = runtime.save(key, saved)
		}
		refreshPlan := saved.Receipt != nil && saved.Receipt.Error != nil && (saved.Receipt.Error.Code == "confirm_expired" || saved.Receipt.Error.Code == "confirm_mismatch" || s.mcpPlanGone(saved.Receipt))
		if saved.State != "awaiting_approval" || planID == "" && !refreshPlan {
			return mcpDevelopmentReceipt(saved, true)
		}
	}
	if runtime.closed {
		return agentToolFailure("host_unavailable", "The developer runtime is shutting down")
	}
	if len(runtime.active) >= mcpDevelopmentMaxActive {
		return agentToolFailure("busy", "The bounded developer operation queue is full; wait for an existing request")
	}
	stamp := time.Now().UTC()
	record := &mcpDevelopmentRecord{Format: "mdx-mcp-development/1", Owner: session.Workspace, RequestID: requestID, Fingerprint: fingerprintText, Name: name, Arguments: raw, State: "pending", CreatedAt: stamp, UpdatedAt: stamp}
	if saved != nil {
		record.CreatedAt = saved.CreatedAt
	}
	if err = runtime.save(key, record); err != nil {
		return agentToolFailure("journal_failed", "The request could not be durably accepted; no action was dispatched")
	}
	record.ctx, record.cancel = context.WithTimeout(runtime.ctx, mcpDevelopmentTimeout)
	record.done = make(chan struct{})
	runtime.active[key] = record
	scope := agent.CallScope{SessionID: "mcp/" + session.Workspace, TurnID: "mcp-request", StepID: key, Mode: "tools/8"}
	go s.runMCPDevelopment(runtime, key, record, scope, normalized, map[string]interface{}{"mdx/plan_id": planID, "mdx/dedup_key": requestID})
	return mcpDevelopmentPending(record)
}

func (s *Server) runMCPDevelopment(runtime *mcpDevelopmentRuntime, key string, record *mcpDevelopmentRecord, scope agent.CallScope, args, meta map[string]interface{}) {
	ctx := record.ctx
	defer record.cancel()
	var receipt agent.ToolReceipt
	func() {
		defer func() {
			if recover() != nil {
				receipt = agentToolFailure("tool_panic", "The developer operation stopped unexpectedly; inspect its existing outcome before repeating")
				receipt.MayHaveExecuted = true
			}
		}()
		if ctx.Err() != nil {
			receipt = agentToolFailure("cancelled", "The operation was cancelled before execution")
			return
		}
		receipt = s.executeMCPDevelopment(ctx, runtime, scope, record.Name, args, meta, func(intent agent.ToolIntent) error {
			runtime.mu.Lock()
			defer runtime.mu.Unlock()
			if record.Intent != nil {
				return errors.New("the operation already committed its dispatch intent")
			}
			record.Intent, record.UpdatedAt = &intent, time.Now().UTC()
			return runtime.save(key, record)
		})
	}()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	record.Receipt, record.State, record.UpdatedAt = &receipt, "complete", time.Now().UTC()
	// App-bus commits normalized intent before checking confirmation. Its
	// trusted MayHaveExecuted flag, not the presence of that intent, proves
	// that an approval refusal never dispatched the external operation.
	if receipt.Error != nil && !receipt.MayHaveExecuted && mcpDevelopmentApprovalPending(receipt.Error.Code) {
		record.State = "awaiting_approval"
	}
	if receipt.MayHaveExecuted && !receipt.OK {
		record.State = "unknown"
	}
	if err := runtime.save(key, record); err != nil {
		// The previous durable pending record remains the reconciliation boundary.
		// Never acknowledge an outcome whose receipt was not durably saved.
		record.State, record.Receipt = "unknown", nil
	}
	delete(runtime.active, key)
	close(record.done)
}

// mcpPlanGone reports that the approval a saved request waits for has expired
// or was lost with a restart: only a new one can ever be decided.
func (s *Server) mcpPlanGone(receipt *agent.ToolReceipt) bool {
	var waiting struct {
		Plan struct {
			ID string `json:"plan_id"`
		} `json:"plan"`
	}
	if s.appBus == nil || json.Unmarshal(receipt.Result, &waiting) != nil || waiting.Plan.ID == "" {
		return false
	}
	return !slices.ContainsFunc(s.appBus.PendingPlans(), func(plan appbus.Plan) bool { return plan.PlanID == waiting.Plan.ID })
}

func mcpDevelopmentApprovalPending(code string) bool {
	switch code {
	case "confirm_required", "not_approved", "confirm_expired", "confirm_mismatch":
		return true
	}
	return false
}

func (s *Server) executeMCPDevelopment(ctx context.Context, runtime *mcpDevelopmentRuntime, scope agent.CallScope, name string, args, meta map[string]interface{}, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if denied := s.authorizeMCPNative(name, args); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	protectedCommit := commit
	commit = func(intent agent.ToolIntent) error {
		if denied := s.authorizeMCPNative(name, args); denied != nil {
			return errors.New(denied.Message)
		}
		return protectedCommit(intent)
	}
	if runtime.execute != nil {
		return runtime.execute(ctx, scope, name, args, meta, commit)
	}
	if receipt, handled := s.executeMCPHostOperation(ctx, scope, name, args, commit); handled {
		return receipt
	}
	if name != "apps.call" {
		raw, err := json.Marshal(args)
		if err != nil {
			return agentToolFailure("invalid_args", "Developer arguments cannot be encoded")
		}
		return runtime.host.Call(ctx, scope, agent.ToolRequest{Name: name, Args: raw}, commit)
	}
	app, _ := args["app"].(string)
	tool, _ := args["tool"].(string)
	if !agentLocalAppName(app) || tool == "" || strings.TrimSpace(tool) != tool {
		return agentToolFailure("invalid_target", "Use an exact local app and capability from apps.describe")
	}
	handlerArgs, _ := args["args"].(map[string]interface{})
	planID, _ := meta["mdx/plan_id"].(string)
	dedup, _ := meta["mdx/dedup_key"].(string)
	owner := strings.TrimPrefix(scope.SessionID, "mcp/")
	response := s.appBus.Call(ctx, "agent:mcp/"+owner, appbus.CallRequest{To: app, Tool: tool, Args: handlerArgs, TrustedMCPAuthorization: s.mcpBusAuthorization, Meta: appbus.CallMeta{PlanID: planID, DedupKey: dedup, TraceID: scope.StepID}, BeforeDispatch: func(intent appbus.DispatchIntent) error {
		raw, err := json.Marshal(intent.Args)
		if err != nil {
			return err
		}
		contract, err := json.Marshal(intent.Capability)
		if err != nil {
			return err
		}
		return commit(agent.ToolIntent{CallID: intent.CallID, App: intent.Target, Capability: intent.Capability.Tool.Name, Args: raw, Contract: contract})
	}})
	receipt := agent.ToolReceipt{OK: response.OK, CallID: response.CallID, ElapsedMS: response.ElapsedMS, IdemHit: response.IdemHit, MayHaveExecuted: response.MayHaveExecuted}
	if response.Error != nil {
		receipt.Error = &agent.ToolError{Code: response.Error.Code, Message: response.Error.Message, SchemaPath: response.Error.SchemaPath, Hint: response.Error.Hint, Retryable: response.Error.Retryable}
	}
	if response.Result != nil {
		encoded := agentToolResult(response.Result)
		if !encoded.OK {
			receipt.OK, receipt.Error = false, encoded.Error
		} else {
			receipt.Result = encoded.Result
		}
	}
	if response.Plan != nil {
		receipt.Result = agentToolResult(map[string]interface{}{"plan": response.Plan}).Result
	}
	return receipt
}

func (s *Server) mcpDevelopmentStatus(session *mcpSession, requestID string) agent.ToolReceipt {
	if denied := s.requireMCPWorkflowPermission(); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	if session == nil {
		return agentToolFailure("workspace_required", "A development workspace is required")
	}
	key, err := mcpDevelopmentRequestKey(session.Workspace, requestID)
	if err != nil {
		return agentToolFailure("invalid_request_id", err.Error())
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return agentToolFailure("host_unavailable", "Protected module development storage is unavailable")
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if live := runtime.active[key]; live != nil {
		return mcpDevelopmentPending(live)
	}
	record, err := runtime.load(key, session.Workspace, requestID)
	if errors.Is(err, os.ErrNotExist) {
		return agentToolFailure("request_not_found", "No request with that ID exists in this workspace")
	}
	if err != nil {
		return agentToolFailure("journal_failed", "The saved request could not be verified")
	}
	if record.State == "pending" {
		record.State, record.UpdatedAt = "unknown", time.Now().UTC()
		_ = runtime.save(key, record)
	}
	return mcpDevelopmentReceipt(record, false)
}

func (s *Server) closeMCPDevelopment() {
	if s == nil {
		return
	}
	s.mcpDevelopmentMu.Lock()
	defer s.mcpDevelopmentMu.Unlock()
	s.mcpDevelopmentClosed = true
	runtime := s.mcpDevelopment
	if runtime != nil {
		runtime.mu.Lock()
		runtime.closed = true
		runtime.cancel()
		runtime.mu.Unlock()
	}
}
