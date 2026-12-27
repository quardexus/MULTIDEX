// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/appcontract"
)

const (
	MaxArgsBytes   = 256 << 10
	MaxResultBytes = 128 << 10
	MaxEventBytes  = 64 << 10
)

// UnusableResult begins the message of a tool_error after a tool that did its
// work and answered something the caller cannot get.
const UnusableResult = "tool returned a result that"

type CallRequest struct {
	To        string                 `json:"to"`
	Tool      string                 `json:"tool"`
	Args      map[string]interface{} `json:"args"`
	TimeoutMS int                    `json:"timeout_ms,omitempty"`
	Meta      CallMeta               `json:"meta,omitempty"`
	// BeforeDispatch is a synchronous, host-owned local-call barrier. The
	// supplied normalized arguments and contract are read-only snapshots. It
	// runs without bus identity/plan locks, before dedup, confirmation or startup.
	// Returning an error prevents dispatch; JSON callers cannot install a hook.
	BeforeDispatch func(DispatchIntent) error `json:"-"`
	// BeforeExecute is a host-only, read-only admission check after target
	// readiness. It must not repeat durable intent recording or execute work.
	BeforeExecute func() *CallError `json:"-"`
	// TrustedMCPAuthorization is an in-process MCP permission gate, never a wire flag.
	// It is rechecked at dispatch and inherited only by declared skill steps.
	TrustedMCPAuthorization func(target, tool string) *CallError `json:"-"`
	// OwnerApproved: the agent's owner has just agreed to exactly this call, which
	// BeforeDispatch compares, so the bus does not ask again. Never a wire flag.
	OwnerApproved bool `json:"-"`
}

type DispatchIntent struct {
	CallID     string
	Principal  string
	Target     string
	Capability CapabilityView
	Args       map[string]interface{}
	Meta       CallMeta

	TargetIdentity uint64 // Bus.TargetIdentity at admission
}

type CallMeta struct {
	TraceID   string `json:"trace_id,omitempty"`
	DedupKey  string `json:"dedup_key,omitempty"`
	PlanID    string `json:"plan_id,omitempty"`
	CallDepth int    `json:"call_depth,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`

	// These fields are set only by the in-process skill executor. They cannot
	// be supplied through JSON and carry the trusted approval of the outer
	// skill call into its declared component calls.
	skillApproved      bool
	skillMaxEffects    string
	skillRootPrincipal string
	externalGrant      bool
	mcpAuthorization   func(target, tool string) *CallError
}

type CallResponse struct {
	OK        bool        `json:"ok"`
	Result    interface{} `json:"result,omitempty"`
	Error     *CallError  `json:"error,omitempty"`
	CallID    string      `json:"call_id"`
	ElapsedMS int64       `json:"elapsed_ms"`
	IdemHit   bool        `json:"idem_hit,omitempty"`
	Plan      *Plan       `json:"plan,omitempty"`
	// Host-only outcome metadata. Once dispatch begins, an error does not
	// prove that the handler (or an earlier skill step) made no changes.
	MayHaveExecuted bool `json:"-"`
}

// TargetFailed reports that the target itself answered with an error, so the
// call was delivered and its failure is known.
func (r CallResponse) TargetFailed() bool {
	if r.OK || r.Error == nil || !r.MayHaveExecuted {
		return false
	}
	switch r.Error.Code {
	case "tool_error":
		return !strings.HasPrefix(r.Error.Message, UnusableResult)
	case "provider_error", "current_unavailable", "unknown_target", "invalid_arguments": // the host's providers app
		return true
	}
	return false
}

type CallError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	SchemaPath string `json:"schema_path,omitempty"`
	Hint       string `json:"hint,omitempty"`
	Retryable  bool   `json:"retryable"`
}

type Plan struct {
	Principal   string                 `json:"principal"`
	TraceID     string                 `json:"trace_id,omitempty"`
	PlanID      string                 `json:"plan_id"`
	App         string                 `json:"app"`
	Tool        string                 `json:"tool"`
	Title       string                 `json:"title"`
	Consequence string                 `json:"consequence,omitempty"`
	Args        map[string]interface{} `json:"args"`
	ExpiresAt   time.Time              `json:"expires_at"`
	State       string                 `json:"state"`
}

type NativeTarget func(app string) (port int, token string, ok bool)
type VirtualCall func(ctx context.Context, principal, target, tool string, args map[string]interface{}) CallResponse
type RemoteCall func(ctx context.Context, principal, peer, app, tool string, args map[string]interface{}, meta CallMeta) CallResponse
type AppLineage func(app string) string

// PrepareTarget starts a local physical module and waits for its handler. It
// must revalidate under the host's lifecycle lock before admitting a start.
// It never sends the actual application request.
type PrepareTarget func(ctx context.Context, target string, capability CapabilityView, revalidate func() *CallError) *CallError

type Options struct {
	Registry        *Registry
	PolicyMode      string
	GrantFile       string
	ConsentFile     string
	PermissionFile  string
	SeedFile        string
	JournalFile     string
	JournalPayloads bool
	Secret          []byte
	NativeTarget    NativeTarget
	PrepareTarget   PrepareTarget
	VirtualCall     VirtualCall
	RemoteCall      RemoteCall
	Notify          func(name string, payload interface{})
	AppLineage      AppLineage
	// AppIdentity binds permission review to the admitted package receipt.
	AppIdentity                func(app string) string
	PermissionIdentitySnapshot func() PermissionIdentityView
	// MainAgentSession resolves trusted local session metadata. Call arguments
	// and decoded request metadata cannot supply or override this authority.
	MainAgentSession func(sessionID string) bool
}

type Bus struct {
	registry                   *Registry
	policyMu                   sync.RWMutex
	policyMode                 string
	grants                     *GrantStore
	consents                   *ConsentStore
	seeds                      *SeedStore
	journal                    *Journal
	inbox                      *Inbox
	secret                     []byte
	nativeTarget               NativeTarget
	prepareTarget              PrepareTarget
	virtualCall                VirtualCall
	remoteCall                 RemoteCall
	notify                     func(string, interface{})
	appLineage                 AppLineage
	appIdentity                func(string) string
	permissionIdentitySnapshot func() PermissionIdentityView
	permissions                *permissionPersistence
	mainAgentSession           func(string) bool
	events                     *EventHub
	client                     *http.Client
	targetSlots                sync.Map

	idemMu sync.Mutex
	idem   map[string]idemEntry

	planMu sync.Mutex
	plans  map[string]*pendingPlan

	grantNoticeMu sync.Mutex
	grantNotices  map[string]time.Time
	grantRequests map[string]pendingGrantRequest

	// identityGate serializes durable authorization mutations with an app
	// identity rotation. A publisher takeover must remove every decision for
	// the old caller/target before the new executable can become observable.
	identityGate  sync.RWMutex
	rotationMu    sync.RWMutex
	rotating      map[string]bool
	identityEpoch map[string]uint64
}

type idemEntry struct {
	Response CallResponse
	Request  string // fingerprint of the arguments
	Expires  time.Time
}

// maxOpenPlans bounds the approvals one caller can leave waiting.
const maxOpenPlans = 64

type pendingPlan struct {
	Plan
	Principal  string
	ArgsHash   string
	ConfirmMAC string
}

func New(options Options) (*Bus, error) {
	if options.Registry == nil {
		return nil, fmt.Errorf("appbus registry is required")
	}
	if options.PolicyMode != "declared" && options.PolicyMode != "grants" {
		options.PolicyMode = "open"
	}
	grants, consents, permissions, err := newPermissionStores(options)
	if err != nil {
		return nil, err
	}
	seeds, err := NewSeedStore(options.SeedFile)
	if err != nil {
		return nil, err
	}
	options.Registry.setTargetPreparation(options.PrepareTarget != nil)
	return &Bus{
		registry: options.Registry, policyMode: options.PolicyMode,
		grants: grants, consents: consents, seeds: seeds,
		journal: NewJournal(options.JournalFile, options.JournalPayloads),
		inbox:   NewInbox(),
		secret:  append([]byte(nil), options.Secret...), nativeTarget: options.NativeTarget,
		virtualCall:   options.VirtualCall,
		prepareTarget: options.PrepareTarget,
		remoteCall:    options.RemoteCall,
		notify:        options.Notify, events: newEventHub(options.Registry),
		appLineage:                 options.AppLineage,
		appIdentity:                options.AppIdentity,
		permissionIdentitySnapshot: options.PermissionIdentitySnapshot,
		permissions:                permissions,
		mainAgentSession:           options.MainAgentSession,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			// A declared native capability has one admitted loopback endpoint.
			// Never forward its envelope/token again after that dispatch boundary.
			return http.ErrUseLastResponse
		}},
		idem: make(map[string]idemEntry), plans: make(map[string]*pendingPlan),
		grantNotices:  make(map[string]time.Time),
		rotating:      make(map[string]bool),
		identityEpoch: make(map[string]uint64),
	}, nil
}

func (b *Bus) Registry() *Registry     { return b.registry }
func (b *Bus) Inbox() *Inbox           { return b.inbox }
func (b *Bus) Events() *EventHub       { return b.events }
func (b *Bus) Grants() *GrantStore     { return b.grants }
func (b *Bus) Consents() *ConsentStore { return b.consents }
func (b *Bus) Seeds() *SeedStore       { return b.seeds }
func (b *Bus) Journal() *Journal       { return b.journal }

func (b *Bus) Call(ctx context.Context, principal string, request CallRequest) CallResponse {
	started := time.Now()
	callID := randomID("c")
	effects := ""
	dispatched := false
	var identity appIdentitySnapshot
	identityCaptured := false
	var validate callGuard
	finish := func(response CallResponse) CallResponse {
		response.MayHaveExecuted = response.MayHaveExecuted || dispatched
		response.CallID = callID
		response.ElapsedMS = time.Since(started).Milliseconds()
		b.journal.Append(principal, request, response, effects)
		if response.OK && strings.HasPrefix(principal, "app:") {
			if target := seedTarget(request.To); target != "" {
				// A successful old-generation call must not create a seed for a
				// replacement identity. The read gate is held through the durable
				// write, so a concurrent takeover either purges this seed or waits.
				_, releaseIdentity := b.holdIdentityRead(ctx)
				if identityCaptured && b.identitySnapshotCurrent(identity) && validateCallGuards(ctx, validate) == nil {
					_ = b.seeds.Record(b.scopeCaller(strings.TrimPrefix(principal, "app:")), target, request.Tool)
				}
				releaseIdentity()
			}
		}
		return response
	}
	if request.TrustedMCPAuthorization != nil {
		if !strings.HasPrefix(principal, "agent:mcp/") {
			return finish(failure("denied", "trusted MCP authorization requires the MCP principal", "", "use the authenticated MCP adapter"))
		}
		request.Meta.mcpAuthorization = request.TrustedMCPAuthorization
	}
	if request.OwnerApproved && (request.BeforeDispatch == nil || !strings.HasPrefix(principal, "agent:") || strings.HasPrefix(principal, "agent:mcp/")) {
		return finish(failure("denied", "owner approval belongs to a checked call of an agent", "", "call without it"))
	}
	if principal == "" {
		return finish(failure("denied", "caller identity is missing", "", "authenticate through the platform transport"))
	}
	target := normalizeTarget(request.To)
	peer, remoteApp, remote := parseRemoteTarget(request.To)
	if remote && strings.HasPrefix(principal, "peer:") {
		// A paired device may use this one, not the devices paired with it.
		return finish(failure("unknown_target", "target is not registered", "$.to", "call apps.list to refresh available applications"))
	}
	if remote {
		target = remoteApp
	}
	if target == "" {
		return finish(failure("unknown_target", "target application is invalid", "$.to", "use an installed app name"))
	}
	identityTarget := target
	if remote {
		identityTarget = ""
	}
	var identityOK bool
	identity, identityOK = b.captureIdentitySnapshot(principal, identityTarget)
	identityCaptured = true
	if !identityOK {
		return finish(failure("identity_changed", "caller or target identity is being replaced", "", "retry after the application update finishes"))
	}
	if request.Meta.CallDepth > 4 {
		return finish(failure("call_depth_exceeded", "maximum call depth exceeded", "$.meta.call_depth", "stop the recursive call chain"))
	}
	rawArgs, err := json.Marshal(request.Args)
	if err != nil {
		return finish(failure("invalid_args", "arguments are not JSON encodable", "$.args", "send a JSON object"))
	}
	if len(rawArgs) > MaxArgsBytes {
		return finish(failure("args_too_large", "arguments exceed 256 KB", "$.args", "send a smaller value or an object reference"))
	}
	if remote {
		if request.BeforeDispatch != nil || request.BeforeExecute != nil || request.Meta.mcpAuthorization != nil {
			return finish(failure("before_dispatch_unsupported", "a normalized dispatch hook requires a local target", "$.to", "use an installed local application"))
		}
		if b.remoteCall == nil {
			return finish(failure("peer_unreachable", "remote application transport is unavailable", "$.to", "pair the peer and retry"))
		}
		if request.Meta.CallDepth >= 4 {
			return finish(failure("call_depth_exceeded", "maximum call depth exceeded", "$.meta.call_depth", "stop the recursive call chain"))
		}
		if denied := b.authorizeRemote(principal, peer+":"+remoteApp, request.Tool); denied != nil {
			return finish(CallResponse{Error: denied})
		}
		_, releaseIdentity := b.holdIdentityRead(ctx)
		current := b.identitySnapshotCurrent(identity)
		releaseIdentity() // another device may take minutes to answer
		if !current {
			return finish(failure("identity_changed", "caller identity changed before dispatch", "", "request a fresh authorization"))
		}
		dispatched = true
		response := b.remoteCall(ctx, principal, peer, remoteApp, request.Tool, request.Args, request.Meta)
		if response.OK && !b.identitySnapshotCurrent(identity) {
			response = failure("identity_changed", "caller identity changed during the call", "", "request a fresh authorization")
		}
		return finish(response)
	}
	view, ok := b.registry.Capability(target, request.Tool)
	if !ok {
		if _, exists := b.registry.Describe(target); !exists {
			return finish(failure("unknown_target", "target is not registered", "$.to", "call apps.list to refresh available applications"))
		}
		return finish(failure("unknown_tool", "capability is not declared by the target", "$.tool", "call apps.describe to refresh the contract"))
	}
	if request.Meta.skillMaxEffects != "" &&
		capabilityEffectRank(view.Tool.SideEffects) > capabilityEffectRank(request.Meta.skillMaxEffects) {
		return finish(failure(
			"skill_effect_mismatch",
			"component capability became more dangerous than its containing skill",
			"$.tool",
			"refresh the declarations and publish a skill with matching side_effects",
		))
	}
	effects = view.Tool.SideEffects
	normalized, err := appcontract.ApplyDefaultsAndValidate(view.Tool.Input, request.Args)
	if err != nil {
		validation, _ := err.(*appcontract.ValidationError)
		path := "$.args"
		message := err.Error()
		if validation != nil {
			path = validation.SchemaPath
			message = validation.Message
		}
		return finish(failure("invalid_args", message, path, "fix the arguments to match apps.describe"))
	}
	request.Args, _ = normalized.(map[string]interface{})
	if request.Args == nil {
		request.Args = map[string]interface{}{}
	}
	if denied := b.authorize(principal, target, view.Tool, request.Meta); denied != nil {
		return finish(CallResponse{Error: denied})
	}
	validate = b.callAuthorizationGuard(identity, principal, target, view, request.Meta)
	if request.Meta.DryRun && !view.Tool.DryRun {
		return finish(failure("dry_run_unsupported", "tool does not declare dry-run support", "$.meta.dry_run", "retry without dry_run or use a preview tool"))
	}
	if needsDedup(principal, view.Tool.SideEffects) && strings.TrimSpace(request.Meta.DedupKey) == "" {
		return finish(failure("invalid_args", "dedup_key is required for this write call", "$.__idem", "retry with a stable dedup_key"))
	}
	if request.BeforeDispatch != nil {
		if err := ctx.Err(); err != nil {
			return finish(failure("cancelled", "call cancelled before dispatch", "", "start a new call when needed"))
		}
		if err := request.BeforeDispatch(DispatchIntent{CallID: callID, Principal: principal, Target: target, Capability: view, Args: request.Args, Meta: request.Meta, TargetIdentity: identity.targetEpoch}); err != nil {
			return finish(failure("before_dispatch_failed", err.Error(), "", "inspect the caller's dispatch barrier before retrying"))
		}
		if err := ctx.Err(); err != nil {
			return finish(failure("cancelled", "call cancelled before dispatch", "", "start a new call when needed"))
		}
	}
	if request.Meta.DedupKey != "" {
		_, releaseIdentity := b.holdIdentityRead(ctx)
		if denied := validateCallGuards(ctx, validate); denied != nil {
			releaseIdentity()
			return finish(CallResponse{Error: denied})
		}
		cached, ok := b.idempotentResponse(principal, target, request)
		releaseIdentity()
		if ok && cached.Request != requestFingerprint(request.Args) {
			return finish(failure("dedup_conflict", "dedup_key already belongs to a call with other arguments", "$.meta.dedup_key", "use a new dedup_key when the arguments change"))
		}
		if ok {
			cached.Response.IdemHit = true
			return finish(cached.Response)
		}
	}
	destructiveConfirmation := view.Tool.SideEffects == "destructive" && !strings.HasPrefix(principal, "app:") && !b.actorFromPrincipal(principal).MainAgent && request.Meta.mcpAuthorization == nil
	if !request.Meta.skillCovers(view.Tool) && (destructiveConfirmation || view.Tool.Confirm) {
		approved, response := b.confirm(ctx, identity, principal, target, view.Tool, request)
		if !approved {
			return finish(response)
		}
		if view.Kind == "skill" {
			request.Meta.skillApproved = true
			request.Meta.skillMaxEffects = view.Tool.SideEffects
		}
	}
	validate = b.callAuthorizationGuard(identity, principal, target, view, request.Meta)
	timeout := view.Tool.TimeoutMS
	// The caller's budget covers module startup as well as the handler. Only
	// trusted provider inference projections may declare an unbounded call.
	if view.Kind == "tool" && b.virtualCall != nil && b.registry.IsVirtual(target) &&
		target == "providers" && (request.Tool == "agent" || request.Tool == "infer") {
		timeout = 0
	}
	if request.TimeoutMS >= 100 && (timeout == 0 || request.TimeoutMS < timeout) {
		timeout = request.TimeoutMS
	}
	// Capped at the 24 h backstop: a larger value overflows time.Duration.
	const maxCallTimeoutMS = 24 * 3_600_000
	if timeout > maxCallTimeoutMS {
		timeout = maxCallTimeoutMS
	}
	callCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
		defer cancel()
	}
	if b.prepareTarget != nil && view.Kind == "tool" && !b.registry.IsVirtual(target) {
		revalidate := func() *CallError {
			_, release := b.holdIdentityRead(ctx)
			defer release()
			if stopped := undispatchedContextError(callCtx); stopped != nil {
				return stopped
			}
			return validateCallGuards(ctx, validate)
		}
		if denied := revalidate(); denied != nil {
			return finish(CallResponse{Error: denied})
		}
		if denied := b.prepareTarget(callCtx, target, view, revalidate); denied != nil {
			return finish(CallResponse{Error: denied})
		}
		if denied := revalidate(); denied != nil {
			return finish(CallResponse{Error: denied})
		}
		view, _ = b.registry.Capability(target, request.Tool)
	}
	if !view.Available {
		if view.Kind == "tool" && view.Tool.Transport == "frame" {
			if app, exists := b.registry.Describe(target); exists && app.API != nil &&
				(app.API.Background || app.API.StartOnCall) {
				if b.notify != nil {
					b.notify("bus_frame_start_required", map[string]interface{}{"app": target})
				}
				waitUntil := time.Now().Add(3 * time.Second)
				for time.Now().Before(waitUntil) {
					select {
					case <-callCtx.Done():
						return finish(failure("timeout", "frame startup was cancelled", "", "open the target application and retry"))
					case <-time.After(50 * time.Millisecond):
					}
					refreshed, found := b.registry.Capability(target, request.Tool)
					if found && refreshed.Available {
						view = refreshed
						break
					}
				}
			}
		}
	}
	if !view.Available {
		code := view.Reason
		if code == "" {
			code = "not_running"
		}
		hint := availabilityHint(code)
		if dependency := view.BlockedDependency; dependency != nil {
			hint = availabilityHint(dependency.Reason)
			switch dependency.Reason {
			case "not_running":
				hint = "start application " + dependency.App
			case "app_not_open", "ui_absent":
				hint = "open application " + dependency.App + " and retry"
			case "handler_missing":
				hint = "repair application " + dependency.App + " so it registers " + dependency.Capability
			}
			hint = "dependency " + dependency.App + "." + dependency.Capability + ": " + hint
		}
		return finish(failure(code, "tool handler is unavailable", "", hint))
	}
	traceID := request.Meta.TraceID
	if traceID == "" {
		traceID = callID
		request.Meta.TraceID = traceID
	}
	envelope := Envelope{
		V: 1, ID: callID, Type: "rpc.call", Channel: "modules.rpc",
		From: principal, To: "app:" + target, TS: time.Now().UTC(), TTL: 1,
		CorrelationID: callID,
		Payload: Payload{Tool: request.Tool, Args: request.Args, Meta: EnvelopeMeta{
			Actor: b.actorFromPrincipal(principal), TraceID: traceID,
			DedupKey: request.Meta.DedupKey, PlanID: request.Meta.PlanID,
			CallDepth: request.Meta.CallDepth + 1, TimeoutMS: timeout, DryRun: request.Meta.DryRun,
		}},
	}
	slot := b.targetSlot(target)
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	default:
		return finish(failure("busy", "target concurrency limit reached", "", "retry after another call finishes"))
	}
	if request.BeforeExecute != nil {
		if denied := request.BeforeExecute(); denied != nil {
			return finish(CallResponse{Error: denied})
		}
	}
	// Hold the read side through the actual dispatch boundary, not through a
	// handler's wait. Native handlers can call another app over a fresh HTTP
	// context; holding this global gate until their response would deadlock that
	// nested startup behind any pending identity writer. Revalidate successful
	// results after reacquiring the gate, as frame calls and skills already do.
	ungatedCallCtx := callCtx
	gatedCallCtx, releaseIdentity := b.holdIdentityRead(callCtx)
	callCtx = gatedCallCtx
	if !b.identitySnapshotCurrent(identity) {
		releaseIdentity()
		return finish(failure("identity_changed", "caller or target identity changed before dispatch", "", "request a fresh authorization"))
	}
	if denied := validateCallGuards(ctx, validate); denied != nil {
		releaseIdentity()
		return finish(CallResponse{Error: denied})
	}
	if stopped := undispatchedContextError(callCtx); stopped != nil {
		releaseIdentity()
		return finish(CallResponse{Error: stopped})
	}
	var response CallResponse
	identityHeld := true
	if view.Kind == "skill" && view.Skill != nil {
		releaseIdentity()
		identityHeld = false
		childCtx := withCallGuard(ungatedCallCtx, validate)
		response = b.executeSkill(childCtx, principal, target, *view.Skill, request, traceID)
		dispatched = response.MayHaveExecuted
		callCtx, releaseIdentity = b.holdIdentityRead(childCtx)
		identityHeld = true
		if denied := validateCallGuards(ctx, validate); denied != nil {
			response = CallResponse{Error: denied, MayHaveExecuted: response.MayHaveExecuted}
		}
	} else if b.virtualCall != nil && b.registry.IsVirtual(target) {
		dispatched = true
		if target == "plexus" || target == "providers" && (request.Tool == "agent" || request.Tool == "infer") {
			// A long wait for a model or another device must not hold the identity gate; its result is revalidated.
			releaseIdentity()
			identityHeld = false
			response = b.virtualCall(ungatedCallCtx, principal, target, request.Tool, request.Args)
			if response.OK {
				callCtx, releaseIdentity = b.holdIdentityRead(ungatedCallCtx)
				_ = callCtx
				identityHeld = true
				if denied := validateCallGuards(ctx, validate); denied != nil {
					response = CallResponse{Error: denied}
				}
			}
		} else {
			response = b.virtualCall(callCtx, principal, target, request.Tool, request.Args)
		}
	} else if view.Tool.Transport == "http" {
		dispatched = true
		var nativeReleaseOnce sync.Once
		nativeRelease := releaseIdentity
		releaseWritten := func() { nativeReleaseOnce.Do(nativeRelease) }
		response = b.callNative(ungatedCallCtx, target, view.Tool, envelope, releaseWritten)
		releaseWritten() // Also release on a pre-write transport/setup failure.
		identityHeld = false
		if response.OK {
			callCtx, releaseIdentity = b.holdIdentityRead(ungatedCallCtx)
			identityHeld = true
			if denied := validateCallGuards(ctx, validate); denied != nil {
				response = CallResponse{Error: denied}
			}
		}
	} else {
		result := b.enqueueFrame(target, envelope)
		dispatched = true
		releaseIdentity()
		identityHeld = false
		callCtx = ungatedCallCtx
		response = b.awaitFrame(callCtx, envelope.ID, result)
		if response.OK {
			callCtx, releaseIdentity = b.holdIdentityRead(callCtx)
			_ = callCtx
			identityHeld = true
			if denied := validateCallGuards(ctx, validate); denied != nil {
				response = CallResponse{Error: denied}
			}
		}
	}
	if response.OK {
		rawResult, marshalErr := json.Marshal(response.Result)
		if marshalErr != nil {
			response = failure("tool_error", UnusableResult+" is not JSON encodable", "", "repair the target application handler")
		} else if len(rawResult) > MaxResultBytes {
			response = failure("result_too_large", "tool result exceeds 128 KB", "", "return a smaller value or an object reference")
		}
	}
	if response.OK {
		if _, err := appcontract.ApplyDefaultsAndValidate(view.Tool.Output, response.Result); err != nil {
			response = failure("tool_error", UnusableResult+" violates its declared output", "", "repair the target application contract or handler")
		}
	}
	if request.Meta.DedupKey != "" && response.OK {
		b.storeIdempotentResponse(principal, target, request, response)
	}
	if identityHeld {
		releaseIdentity()
	}
	return finish(response)
}

// AuthorizeAppTool applies the bus's app-to-app policy to one declared
// capability of target for the named app caller, without executing a call.
// The /api/v1/providers/ data plane reuses it so a raw HTTP request can never
// reach a capability the same app's bus call would be denied.
func (b *Bus) AuthorizeAppTool(caller, target, tool string) *CallError {
	return b.authorizeDeclared(caller, target, tool, CallMeta{})
}

// AuthorizeAppToolWithScopedGrant applies declaration, consent, signature,
// side-effect and rate policy while leaving the final grant decision to a
// narrower backend scope. Provider inference uses this to avoid an uninformed
// generic providers.infer grant before its exact provider/model fingerprint.
func (b *Bus) AuthorizeAppToolWithScopedGrant(caller, target, tool string) *CallError {
	return b.authorizeDeclared(caller, target, tool, CallMeta{externalGrant: true})
}

func (b *Bus) authorizeDeclared(caller, target, tool string, meta CallMeta) *CallError {
	view, ok := b.registry.Capability(target, tool)
	if !ok {
		return errorOnly("unknown_tool", "capability is not declared by the target", "$.tool", "call apps.describe to refresh the contract")
	}
	return b.authorize("app:"+caller, target, view.Tool, meta)
}

func (b *Bus) authorize(principal, target string, tool appcontract.Tool, meta CallMeta) *CallError {
	if b.identityRotating(principal, target) {
		return errorOnly("identity_changed", "caller or target identity is being replaced", "", "retry after the application update finishes")
	}
	if meta.mcpAuthorization != nil {
		return meta.mcpAuthorization(target, tool.Name)
	}
	b.policyMu.RLock()
	policyMode := b.policyMode
	b.policyMu.RUnlock()
	switch {
	case strings.HasPrefix(principal, "peer:"):
		if !b.grants.Allowed(principal, target, tool.Name) &&
			!b.grants.Allowed(principalClass(principal), target, tool.Name) {
			b.notifyGrantRequired(principal, target, tool)
			return errorOnly("not_granted", "peer calls require an explicit export grant", "", "grant this peer access in Multidex")
		}
		if destructivePolicyBlocked(principal, tool) {
			return errorOnly("denied", "peer destructive calls are disabled in v1", "", "perform this action from a human-controlled local principal")
		}
	case strings.HasPrefix(principal, "app:"):
		caller := strings.TrimPrefix(principal, "app:")
		grantPrincipal := b.scopePrincipal(principal)
		consentCaller := b.scopeCaller(caller)
		if caller == target {
			return nil
		}
		if tool.RequireGrant && !meta.externalGrant && !b.grants.Allowed(grantPrincipal, target, tool.Name) {
			b.notifyGrantRequired(grantPrincipal, target, tool)
			return errorOnly("not_granted", "target requires an explicit grant", "", "approve this app-to-app capability in Multidex")
		}
		switch policyMode {
		case "declared":
			if !b.registry.Signed(caller) {
				return errorOnly("not_granted", "declared capabilities require a signed active caller manifest", "", "install a valid signed package")
			}
			if !b.registry.AllowedByDeclaration(caller, target, tool.Name) {
				return errorOnly("not_granted", "call is absent from the caller's signed uses declaration", "", "add the dependency to manifest api.uses")
			}
			if tool.SideEffects != "read" && !meta.externalGrant && !b.consents.Allowed(consentCaller, target, tool.Name) {
				if b.notify != nil {
					b.notify("bus_consent_required", map[string]interface{}{
						"notice_id": randomID("notice"), "caller": caller,
						"app": target, "tool": tool.Name, "side_effects": tool.SideEffects,
					})
				}
				return errorOnly("not_granted", "declared write capability is pending user consent", "", "approve the permission diff in Multidex")
			}
		case "grants":
			if meta.externalGrant {
				break
			}
			if !b.grants.Allowed(grantPrincipal, target, tool.Name) {
				b.notifyGrantRequired(grantPrincipal, target, tool)
				return errorOnly("not_granted", "call has no active grant", "", "approve this capability in Multidex")
			}
		}
	}
	return nil
}

// authorizeRemote lets a module use a paired device only with a saved grant for
// that device, application and tool: nothing here knows the remote contract.
func (b *Bus) authorizeRemote(principal, target, tool string) *CallError {
	if !strings.HasPrefix(principal, "app:") || b.PolicyMode() == "open" {
		return nil
	}
	principal = b.scopePrincipal(principal)
	if b.grants.Allowed(principal, target, tool) {
		return nil
	}
	b.RecordGrantRequest(GrantRequest{Principal: principal, App: target, Tool: tool, Title: tool}, func() bool { return b.PolicyMode() != "open" })
	return errorOnly("not_granted", "a call to a paired device requires an explicit grant", "", "approve this access in Multidex")
}

func (b *Bus) scopeCaller(caller string) string {
	if b.appLineage == nil {
		return caller
	}
	lineage := strings.TrimSpace(b.appLineage(caller))
	if lineage == "" {
		return caller
	}
	return caller + "@" + lineage
}

func (b *Bus) unscopedCaller(caller string) string {
	if index := strings.IndexByte(caller, '@'); index >= 0 {
		return caller[:index]
	}
	return caller
}

func (b *Bus) scopePrincipal(principal string) string {
	if !strings.HasPrefix(principal, "app:") {
		return principal
	}
	return "app:" + b.scopeCaller(strings.TrimPrefix(principal, "app:"))
}

// GrantPrincipal is the durable least-authority key external data planes use
// for an app. The alias remains the registry identity; reinstall/takeover
// lineage is included only in persisted consent/grant/rate decisions.
func (b *Bus) GrantPrincipal(caller string) string { return b.scopePrincipal("app:" + caller) }

func (b *Bus) notifyGrantRequired(principal, target string, tool appcontract.Tool) {
	b.RecordGrantRequest(GrantRequest{Principal: principal, App: target, Tool: tool.Name,
		Title: tool.Title, SideEffects: tool.SideEffects}, nil)
}

func (b *Bus) notifyApprovalRequired(plan Plan) {
	if b.notify != nil {
		b.notify("bus_approval_required", struct {
			Plan
			NoticeID string `json:"notice_id"`
		}{Plan: plan, NoticeID: randomID("notice")})
	}
}

func (b *Bus) PolicyMode() string {
	b.policyMu.RLock()
	defer b.policyMu.RUnlock()
	return b.policyMode
}

// CheckPolicyMode lets a caller refuse a mode before it changes anything else.
func CheckPolicyMode(mode string) error {
	if mode != "open" && mode != "declared" && mode != "grants" {
		return fmt.Errorf("unknown policy mode %q", mode)
	}
	return nil
}

func (b *Bus) SetPolicyMode(mode string) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	if err := CheckPolicyMode(mode); err != nil {
		return err
	}
	b.policyMu.RLock()
	previous := b.policyMode
	b.policyMu.RUnlock()
	if previous == "declared" && mode == "grants" {
		for _, seed := range b.seeds.List() {
			caller := b.unscopedCaller(seed.Caller)
			if b.scopeCaller(caller) != seed.Caller || !b.registry.Signed(caller) ||
				!b.registry.AllowedByDeclaration(caller, seed.App, seed.Tool) {
				continue
			}
			view, ok := b.registry.Capability(seed.App, seed.Tool)
			if !ok || view.Tool.SideEffects != "read" &&
				!b.consents.Allowed(seed.Caller, seed.App, seed.Tool) {
				continue
			}
			if b.grants.Decided(b.GrantPrincipal(caller), seed.App, seed.Tool) {
				continue // what the user allowed or revoked stays
			}
			if err := b.grants.Set(b.GrantPrincipal(caller), seed.App, seed.Tool, true); err != nil {
				return err
			}
		}
	}
	b.policyMu.Lock()
	b.policyMode = mode
	b.policyMu.Unlock()
	if previous != mode {
		b.permissionsChanged()
	}
	return nil
}

func (b *Bus) ConsentViews(callerFilter string) []ConsentView {
	out := []ConsentView{}
	for _, caller := range b.registry.List() {
		if caller.API == nil ||
			callerFilter != "" && caller.Name != callerFilter {
			continue
		}
		for _, use := range caller.API.Uses {
			for _, toolName := range use.Tools {
				if toolName == "*" {
					continue
				}
				target, ok := b.registry.Capability(use.App, toolName)
				if !ok || target.Tool.SideEffects == "read" {
					continue
				}
				decision, decided := b.consents.Decision(b.scopeCaller(caller.Name), use.App, toolName)
				blocked := b.DestructivePolicyBlocked("app:"+caller.Name, target.Tool)
				reason := ""
				if blocked {
					reason = "destructive_policy"
				}
				out = append(out, ConsentView{
					Consent: Consent{
						Caller: caller.Name, App: use.App, Tool: toolName,
						Allowed: decision.Allowed, UpdatedAt: decision.UpdatedAt,
					},
					Effects: target.Tool.SideEffects, Why: use.Why,
					Decided: decided, Pending: !decided,
					PolicyBlocked: blocked, Reason: reason,
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return recordKey(out[i].Caller, out[i].App, out[i].Tool) <
			recordKey(out[j].Caller, out[j].App, out[j].Tool)
	})
	return out
}

func (b *Bus) DecideConsent(caller, app, tool string, allow bool) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	if b.identityRotating("app:"+caller, app) {
		return fmt.Errorf("caller or target identity is being replaced")
	}
	callerEntry, ok := b.registry.Describe(caller)
	if !ok || callerEntry.API == nil {
		return fmt.Errorf("caller %q has no active API declaration", caller)
	}
	if !b.registry.AllowedByDeclaration(caller, app, tool) {
		return fmt.Errorf("capability %s -> %s.%s is not declared", caller, app, tool)
	}
	target, ok := b.registry.Capability(app, tool)
	if !ok {
		return fmt.Errorf("target capability %s.%s is not registered", app, tool)
	}
	if target.Tool.SideEffects == "read" {
		return fmt.Errorf("read capabilities do not require consent")
	}
	if err := b.consents.Set(b.scopeCaller(caller), app, tool, allow); err != nil {
		return err
	}
	b.permissionsChanged()
	return nil
}

// SetGrant persists a trusted UI/admin decision while excluding an app
// identity-rotation transaction. Production handlers use this instead of
// mutating the store directly so a decision made for an old publisher cannot
// land after the replacement transaction has already purged it.
func (b *Bus) SetGrant(principal, app, tool string, allowed bool) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	if b.identityRotating(principal, app) {
		return fmt.Errorf("caller or target identity is being replaced")
	}
	b.grantNoticeMu.Lock()
	if err := b.grants.Set(principal, app, tool, allowed); err != nil {
		b.grantNoticeMu.Unlock()
		return err
	}
	b.clearGrantRequestsLocked(principal, app, tool)
	b.grantNoticeMu.Unlock()
	b.permissionsChanged()
	return nil
}

// SetPeerExport applies the multi-principal peer export decision under the
// same identity gate as generic grants, so an app replacement cannot land a
// stale export after its old identity state has been purged.
func (b *Bus) SetPeerExport(principal, app, tool string, allowed bool) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	if b.identityRotating(principal, app) {
		return fmt.Errorf("caller or target identity is being replaced")
	}
	b.grantNoticeMu.Lock()
	if err := b.grants.SetPeerExport(principal, app, tool, allowed); err != nil {
		b.grantNoticeMu.Unlock()
		return err
	}
	b.grantNoticeMu.Unlock()
	b.permissionsChanged()
	return nil
}

func (b *Bus) SeedViews() []SeedView {
	seeds := b.seeds.List()
	out := make([]SeedView, 0, len(seeds))
	for _, seed := range seeds {
		caller := b.unscopedCaller(seed.Caller)
		seed.Caller = caller
		out = append(out, SeedView{
			Seed: seed, Signed: b.registry.Signed(caller),
			Declared: b.registry.AllowedByDeclaration(caller, seed.App, seed.Tool),
		})
	}
	return out
}

func (b *Bus) RemoveAppState(app string) error {
	rotation, err := b.PrepareAppIdentityRotation(app)
	if err != nil {
		return err
	}
	rotation.Commit()
	return nil
}

func (b *Bus) confirm(ctx context.Context, identity appIdentitySnapshot, principal, target string, tool appcontract.Tool, request CallRequest) (bool, CallResponse) {
	canonical, _ := json.Marshal(request.Args)
	hash := sha256.Sum256(canonical)
	argsHash := hex.EncodeToString(hash[:])
	now := time.Now().UTC()
	_, releaseIdentity := b.holdIdentityRead(ctx)
	defer releaseIdentity()
	if !b.identitySnapshotCurrent(identity) {
		return false, failure("identity_changed", "caller or target identity changed before approval", "", "request a fresh authorization")
	}
	b.planMu.Lock()
	defer b.planMu.Unlock()
	open := 0
	for id, pending := range b.plans {
		if id != request.Meta.PlanID && now.After(pending.ExpiresAt) {
			delete(b.plans, id)
		} else if pending.Principal == principal && pending.State == "issued" {
			open++
		}
	}
	if request.OwnerApproved {
		if plan, carried := b.plans[request.Meta.PlanID]; carried && plan.Principal == principal && plan.App == target && plan.Tool == tool.Name && plan.ArgsHash == argsHash {
			plan.State = "consumed" // one consent, one call: a plan it carries is used up
			b.permissionsChanged()
		}
		return true, CallResponse{}
	}
	if request.Meta.PlanID == "" {
		for _, pending := range b.plans {
			if pending.State == "issued" && pending.Principal == principal && pending.App == target && pending.Tool == tool.Name &&
				pending.ArgsHash == argsHash && pending.TraceID == request.Meta.TraceID {
				b.notifyApprovalRequired(pending.Plan)
				response := failure("confirm_required", "this call requires trusted UI approval", "", "approve the plan in Multidex, then retry with plan_id")
				response.Plan = &pending.Plan
				return false, response
			}
		}
		if open >= maxOpenPlans {
			return false, failure("busy", "too many calls of this caller already wait for approval", "", "decide the waiting approvals in Multidex, then retry")
		}
		planID := randomID("plan")
		expires := now.Add(10 * time.Minute)
		confirmMAC := b.planMAC(planID, expires, principal, target, tool.Name, canonical)
		pending := &pendingPlan{
			Plan: Plan{
				PlanID: planID, Principal: principal, TraceID: request.Meta.TraceID, App: target, Tool: tool.Name, Title: tool.Title,
				Consequence: tool.Consequence, Args: request.Args,
				ExpiresAt: expires, State: "issued",
			},
			Principal: principal, ArgsHash: argsHash, ConfirmMAC: confirmMAC,
		}
		b.plans[planID] = pending
		b.notifyApprovalRequired(pending.Plan)
		b.permissionsChanged()
		response := failure("confirm_required", "this call requires trusted UI approval", "", "approve the plan in Multidex, then retry with plan_id")
		response.Plan = &pending.Plan
		return false, response
	}
	pending, ok := b.plans[request.Meta.PlanID]
	if !ok {
		return false, failure("confirm_expired", "approval plan does not exist any more", "$.meta.plan_id", "request a fresh plan")
	}
	if now.After(pending.ExpiresAt) {
		delete(b.plans, request.Meta.PlanID)
		return false, failure("confirm_expired", "approval plan expired", "$.meta.plan_id", "request a fresh plan")
	}
	expected := b.planMAC(pending.PlanID, pending.ExpiresAt, principal, target, tool.Name, canonical)
	if pending.Principal != principal || pending.App != target || pending.Tool != tool.Name ||
		pending.ArgsHash != argsHash || !hmac.Equal([]byte(pending.ConfirmMAC), []byte(expected)) {
		return false, failure("confirm_mismatch", "call does not match the approved plan", "$.meta.plan_id", "request a plan for these exact arguments")
	}
	if pending.State != "approved" {
		if pending.State == "issued" {
			b.notifyApprovalRequired(pending.Plan)
		}
		response := failure("not_approved", "the trusted UI has not approved this plan", "$.meta.plan_id", "approve the plan in Multidex")
		response.Plan = &pending.Plan
		return false, response
	}
	pending.State = "consumed"
	pending.Plan.State = "consumed"
	b.permissionsChanged()
	return true, CallResponse{}
}

func (m CallMeta) skillCovers(tool appcontract.Tool) bool {
	return m.skillApproved && m.skillMaxEffects != "" &&
		capabilityEffectRank(m.skillMaxEffects) >= capabilityEffectRank(tool.SideEffects)
}

func (b *Bus) PendingPlans() []Plan {
	b.planMu.Lock()
	defer b.planMu.Unlock()
	out := make([]Plan, 0, len(b.plans))
	for _, pending := range b.plans {
		if pending.State != "consumed" && time.Now().Before(pending.ExpiresAt) {
			out = append(out, pending.Plan)
		}
	}
	return out
}

func (b *Bus) DecidePlan(planID string, allow bool) error {
	b.planMu.Lock()
	defer b.planMu.Unlock()
	pending, ok := b.plans[planID]
	if !ok || time.Now().After(pending.ExpiresAt) {
		return fmt.Errorf("approval plan not found or expired")
	}
	if pending.State != "issued" {
		return fmt.Errorf("approval plan is already %s", pending.State)
	}
	state := "denied"
	if allow {
		state = "approved"
	}
	pending.State = state
	pending.Plan.State = state
	b.permissionsChanged()
	return nil
}

func (b *Bus) enqueueFrame(target string, envelope Envelope) <-chan CallResponse {
	result := b.inbox.Enqueue(target, envelope)
	if b.notify != nil {
		b.notify("bus_nudge", map[string]interface{}{"app": target})
	}
	return result
}

func (b *Bus) awaitFrame(ctx context.Context, requestID string, result <-chan CallResponse) CallResponse {
	select {
	case <-ctx.Done():
		b.inbox.Cancel(requestID)
		if ctx.Err() == context.DeadlineExceeded {
			return failure("timeout", "tool call timed out", "", "inspect the target app and retry only if the operation is safe")
		}
		return failure("transport_error", "tool call was cancelled", "", "retry if the operation is safe")
	case response := <-result:
		return response
	}
}

func (b *Bus) callNative(ctx context.Context, target string, tool appcontract.Tool, envelope Envelope, releaseWritten func()) CallResponse {
	if b.nativeTarget == nil {
		return failure("not_running", "native transport is unavailable", "", "start the target application")
	}
	port, token, ok := b.nativeTarget(target)
	if !ok || port == 0 || token == "" {
		return failure("not_running", "native target is not running", "", "start the target application")
	}
	body, _ := json.Marshal(envelope)
	base := ""
	if app, exists := b.registry.Describe(target); exists && app.API != nil {
		base = strings.Trim(app.API.HTTPBase, "/")
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/%s/%s", port, base, tool.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return failure("internal", err.Error(), "", "report this platform error")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Multidex-Bus-Token", token)
	// The lease pins authorization until headers and body have reached the
	// socket. The handler may now re-enter the host for another cold module.
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		// A failed write on a reused connection may be retried by Transport
		// before any bytes were sent. Keep the lease through that retry too.
		if info.Err == nil {
			releaseWritten()
		}
	}}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	resp, err := b.client.Do(req)
	releaseWritten() // Custom transports may not emit the net/http trace.
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return failure("timeout", "native tool call timed out", "", "retry only if the operation is safe")
		}
		return failure("transport_error", "native tool transport failed", "", "check the target process logs")
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, MaxResultBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return failure("transport_error", "cannot read native tool response", "", "check the target process logs")
	}
	if len(raw) > MaxResultBytes {
		return failure("result_too_large", "tool result exceeds 128 KB", "", "return a summary or object reference")
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return failure("denied", "native target rejected its bus token", "", "restart the target application")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := "native target returned HTTP " + strconv.Itoa(resp.StatusCode)
		// Only the explicitly failed handler's message is diagnostic data.
		// Classification, retryability and dispatch outcome remain host-owned.
		var diagnostic struct {
			OK    *bool `json:"ok"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &diagnostic) == nil && diagnostic.OK != nil && !*diagnostic.OK && diagnostic.Error != nil {
			if detail := sanitizeAuthorText(diagnostic.Error.Message); detail != "" {
				message += ": " + detail
				if runes := []rune(message); len(runes) > 512 {
					message = string(runes[:512])
				}
			}
		}
		return failure("tool_error", message, "", "check the target process logs")
	}
	// An unusable answer leaves the outcome unknown, unlike a tool_error.
	var result CallResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return failure("invalid_response", "native target returned malformed JSON", "", "repair the target handler")
	}
	if !result.OK && result.Error == nil {
		return failure("invalid_response", "native target returned no result or error", "", "repair the target handler")
	}
	if result.Error != nil {
		result.Error.Message = sanitizeAuthorText(result.Error.Message)
		if len([]rune(result.Error.Message)) > 512 {
			result.Error.Message = string([]rune(result.Error.Message)[:512])
		}
		result.Error.Code = "tool_error"
		result.Error.Retryable = false
	}
	// Only this bus's idempotency cache can mark a dedup hit. Native JSON is
	// application data, not proof that dispatch was skipped by the host.
	result.IdemHit = false
	return result
}

func (b *Bus) Emit(principal, event string, payload interface{}) *CallError {
	app := strings.TrimPrefix(principal, "app:")
	if app == principal || app == "" {
		return errorOnly("denied", "only app principals may emit application events", "", "authenticate with an app token")
	}
	if b.identityRotating(principal, "") {
		return errorOnly("identity_changed", "application identity is being replaced", "", "retry after the update finishes")
	}
	entry, ok := b.registry.Describe(app)
	if !ok || entry.API == nil {
		return errorOnly("unknown_target", "application has no capability declaration", "", "declare the event in manifest api.events")
	}
	var declaration *appcontract.Event
	for i := range entry.API.Events {
		if entry.API.Events[i].Name == event {
			declaration = &entry.API.Events[i]
			break
		}
	}
	if declaration == nil {
		return errorOnly("denied", "event is not declared", "$.event", "declare this event before emitting it")
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > MaxEventBytes {
		return errorOnly("invalid_args", "event payload is invalid or too large", "$.payload", "send at most 64 KB matching the event schema")
	}
	if _, err := appcontract.ApplyDefaultsAndValidate(declaration.Payload, payload); err != nil {
		return errorOnly("invalid_args", err.Error(), "$.payload", "match the declared event payload")
	}
	if b.notify != nil {
		b.notify("bus_event", map[string]interface{}{"app": app, "event": event, "payload": payload})
	}
	// App subscribers get the same validated event; fan-out never blocks the
	// emitter (see events.go), so Emit stays fire-and-forget.
	b.events.Publish(app, event, payload)
	return nil
}

func (b *Bus) planMAC(planID string, expires time.Time, principal, app, tool string, canonical []byte) string {
	mac := hmac.New(sha256.New, b.secret)
	for _, part := range [][]byte{[]byte(planID), []byte(expires.Format(time.RFC3339Nano)), []byte(principal), []byte(app), []byte(tool), canonical} {
		mac.Write(part)
		mac.Write([]byte{0})
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (b *Bus) targetSlot(target string) chan struct{} {
	value, _ := b.targetSlots.LoadOrStore(target, make(chan struct{}, 8))
	return value.(chan struct{})
}

func normalizeTarget(target string) string {
	target = strings.TrimSpace(target)
	target = strings.TrimPrefix(target, "app:")
	if appNameRE.MatchString(target) {
		return target
	}
	return ""
}

func parseRemoteTarget(target string) (peer, app string, ok bool) {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "peer:") {
		rest := strings.TrimPrefix(target, "peer:")
		peer, rest, ok = strings.Cut(rest, "/app:")
		if ok && appNameRE.MatchString(rest) && peer != "" {
			return peer, rest, true
		}
	}
	peer, app, ok = strings.Cut(target, ":")
	if ok && peer != "" && appNameRE.MatchString(app) {
		return peer, app, true
	}
	return "", "", false
}

func seedTarget(target string) string {
	if local := normalizeTarget(target); local != "" {
		return local
	}
	if peer, app, ok := parseRemoteTarget(target); ok {
		return peer + ":" + app
	}
	return ""
}

func needsDedup(principal, effects string) bool {
	if effects == "read" {
		return false
	}
	return strings.HasPrefix(principal, "app:") || strings.HasPrefix(principal, "agent:mcp/") || strings.HasPrefix(principal, "peer:")
}

// idemKey separates a preview from the call it previews.
func idemKey(principal, target string, request CallRequest) string {
	return strings.Join([]string{principal, target, request.Tool, request.Meta.DedupKey, strconv.FormatBool(request.Meta.DryRun)}, "\x00")
}

func requestFingerprint(args map[string]interface{}) string {
	raw, _ := json.Marshal(args)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (b *Bus) idempotentResponse(principal, target string, request CallRequest) (idemEntry, bool) {
	cacheKey := idemKey(principal, target, request)
	b.idemMu.Lock()
	defer b.idemMu.Unlock()
	entry, ok := b.idem[cacheKey]
	if !ok || time.Now().After(entry.Expires) {
		delete(b.idem, cacheKey)
		return idemEntry{}, false
	}
	return entry, true
}

func (b *Bus) storeIdempotentResponse(principal, target string, request CallRequest, response CallResponse) {
	cacheKey := idemKey(principal, target, request)
	b.idemMu.Lock()
	if len(b.idem) >= 256 {
		for candidate, entry := range b.idem {
			if time.Now().After(entry.Expires) {
				delete(b.idem, candidate)
			}
		}
		if len(b.idem) >= 256 {
			for candidate := range b.idem {
				delete(b.idem, candidate)
				break
			}
		}
	}
	b.idem[cacheKey] = idemEntry{Response: response, Request: requestFingerprint(request.Args), Expires: time.Now().Add(5 * time.Minute)}
	b.idemMu.Unlock()
}

func failure(code, message, path, hint string) CallResponse {
	return CallResponse{Error: errorOnly(code, message, path, hint)}
}

func errorOnly(code, message, path, hint string) *CallError {
	return &CallError{Code: code, Message: message, SchemaPath: path, Hint: hint, Retryable: retryableCode(code)}
}

func retryableCode(code string) bool {
	switch code {
	case "app_not_open", "ui_absent", "timeout", "busy", "rate_limited", "transport_error", "internal":
		return true
	default:
		return false
	}
}

func availabilityHint(code string) string {
	switch code {
	case "app_not_open", "ui_absent":
		return "open the target application and retry"
	case "handler_missing":
		return "repair the target so it registers the declared handler"
	case "not_running":
		return "start the target application"
	default:
		return "refresh apps.describe and retry"
	}
}

func randomID(prefix string) string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())))
		raw = sum[:16]
	}
	return prefix + "-" + base64.RawURLEncoding.EncodeToString(raw)
}

type Actor struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	MainAgent bool   `json:"main_agent,omitempty"`
}

type EnvelopeMeta struct {
	Actor     Actor  `json:"actor"`
	TraceID   string `json:"trace_id"`
	DedupKey  string `json:"dedup_key,omitempty"`
	PlanID    string `json:"plan_id,omitempty"`
	CallDepth int    `json:"call_depth"`
	TimeoutMS int    `json:"timeout_ms"`
	DryRun    bool   `json:"dry_run,omitempty"`
}

type Payload struct {
	Tool string                 `json:"tool"`
	Args map[string]interface{} `json:"args"`
	Meta EnvelopeMeta           `json:"meta"`
}

type Envelope struct {
	V             int       `json:"v"`
	ID            string    `json:"id"`
	Type          string    `json:"type"`
	Channel       string    `json:"channel"`
	From          string    `json:"from"`
	To            string    `json:"to"`
	TS            time.Time `json:"ts"`
	TTL           int       `json:"ttl"`
	CorrelationID string    `json:"correlation_id"`
	ReplyTo       string    `json:"reply_to,omitempty"`
	Payload       Payload   `json:"payload"`
}

func actorFromPrincipal(principal string) Actor {
	kind := strings.SplitN(principal, ":", 2)[0]
	id := strings.TrimPrefix(principal, kind+":")
	return Actor{Kind: kind, ID: id}
}

func (b *Bus) actorFromPrincipal(principal string) Actor {
	actor := actorFromPrincipal(principal)
	if strings.HasPrefix(principal, "agent:") && actor.ID != "" && b.mainAgentSession != nil {
		actor.MainAgent = b.mainAgentSession(actor.ID)
	}
	return actor
}

func principalClass(principal string) string {
	if strings.HasPrefix(principal, "agent:mcp/") {
		return "agent:mcp"
	}
	if strings.HasPrefix(principal, "peer:") {
		peer := strings.TrimPrefix(principal, "peer:")
		if cut := strings.Index(peer, "/"); cut >= 0 {
			peer = peer[:cut]
		}
		return "peer:" + peer
	}
	return principal
}
