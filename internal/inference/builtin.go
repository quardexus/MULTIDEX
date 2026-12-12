// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// builtin.go — the built-in inference entry. Built-in models run only in the
// native hosted engine (builtinhost.go: Bonsai in a Multidex-owned WebView2
// window, Q1 and Bonsai 2 weight builds). The retired bonsai-local-api bridge
// (OpenAI-compatible, http://127.0.0.1:1234) is no longer a chat transport:
// that port belongs to LM Studio and other unrelated servers, so a builtin:
// call without a connected engine page is refused (builtin_unavailable.go).
// A build without an engine dist reports the entry as absent and probes
// nothing.
package inference

import (
	"context"
	"errors"
	"sync"
)

const (
	builtinID    = "bonsai"
	builtinName  = "Bonsai 27B"
	builtinModel = "bonsai-27b"
)

// builtinBridgeRoot is the address of the retired bonsai-local-api bridge,
// also the default port of LM Studio and other OpenAI-compatible servers.
// Nothing in the built-in path contacts it: no model call, status or download.
// It stays as the one place that names the address, so tests can put their
// listener there and prove that nothing arrives.
var builtinBridgeRoot = "http://127.0.0.1:1234"

// BuiltinStatus is everything the panel needs to render the built-in entry
// and its download button.
type BuiltinStatus struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	BaseURL     string  `json:"base_url"`
	Model       string  `json:"model"`
	Alive       bool    `json:"alive"`
	State       string  `json:"state"` // offline|idle|queued|loading|recovering|loaded|error
	Progress    float64 `json:"progress"`
	LoadedBytes int64   `json:"loaded_bytes"`
	TotalBytes  int64   `json:"total_bytes"`
	Error       string  `json:"error,omitempty"`
	Transport   string  `json:"transport,omitempty"` // hosted|hosted-idle|absent

	// Variants lists the hosted weight builds (Q1, Bonsai 2); empty in a build
	// without the engine.
	Variants []BuiltinVariantStatus `json:"variants,omitempty"`
}

// BuiltinVariantStatus is one selectable weight build row in the panel.
type BuiltinVariantStatus struct {
	ID          string  `json:"id"` // "q1" | "v25_pq2" | "v25_ptq1"
	Label       string  `json:"label"`
	Bytes       int64   `json:"bytes"`
	State       string  `json:"state"` // idle|downloading|downloaded|loading|loaded|error
	Progress    float64 `json:"progress"`
	LoadedBytes int64   `json:"loaded_bytes"`
	TotalBytes  int64   `json:"total_bytes"`
	// Repairing means the displayed byte counters cover only damaged shards
	// currently being fetched again, not the already-valid model cache.
	Repairing bool `json:"repairing,omitempty"`
	// Repair metadata is a bounded, non-forensic explanation for the orange
	// automatic-repair notice. Revision is opaque to JavaScript.
	RepairRevision    string `json:"repair_revision,omitempty"`
	RepairReason      string `json:"repair_reason,omitempty"`
	RepairShardNumber int    `json:"repair_shard_number,omitempty"`
	RepairShardCount  int    `json:"repair_shard_count,omitempty"`
	Error             string `json:"error,omitempty"`
	// FailureCategory is a closed, machine-readable load failure class. The
	// human engine detail stays in Error; FailureRequirement carries only a
	// bounded feature/limit identifier when one exists.
	FailureCategory    string `json:"failure_category,omitempty"`
	FailureRequirement string `json:"failure_requirement,omitempty"`
	// FailureCode is the allowlisted WaveCut protocol code. FailureDetails is
	// a typed, allowlisted projection of the protocol details: raw worker JSON,
	// native log lines and backend reports are deliberately never returned by
	// the status API.
	FailureCode    string                 `json:"failure_code,omitempty"`
	FailureDetails *BuiltinFailureDetails `json:"failure_details,omitempty"`
	Recovery       *BuiltinRecoveryStatus `json:"recovery,omitempty"`
	Active         bool                   `json:"active"`
	// Downloaded reports the weights present on disk regardless of the
	// current State: a load that failed leaves State "error" while the build
	// stays cached, and the panel must then offer "Load model", not a
	// pointless re-download.
	Downloaded bool `json:"downloaded,omitempty"`
	// Probing marks the boot-time cache check still running for this
	// variant: its real state (cached or not) is unknown yet, so the panel
	// hides the action button instead of flashing a misleading "Download".
	Probing bool `json:"probing,omitempty"`
	// Unloading marks the unload RPC still draining in the worker: the panel
	// locks the button as "Unloading…" until the GPU is actually free.
	Unloading bool `json:"unloading,omitempty"`
	// Applied load facts are exposed only for the current resident engine epoch.
	// RequestedContext records intent; LoadedContext records native allocation.
	RequestedContext int    `json:"requested_context,omitempty"`
	LoadedContext    int    `json:"loaded_context,omitempty"`
	ExecutionMode    string `json:"execution_mode,omitempty"`
	Placement        string `json:"placement,omitempty"`
	ContextLimited   bool   `json:"context_limited,omitempty"`
}

// BuiltinFailureShard identifies a manifest-relative cached model shard. The
// host only exposes paths which pass its bounded relative-GGUF allowlist.
type BuiltinFailureShard struct {
	Index int    `json:"index"`
	Path  string `json:"path"`
}

// BuiltinFailureDetails is the public, non-forensic subset of a WaveCut load
// failure. Pointer scalars preserve meaningful false/zero values while
// omitting fields which do not belong to a particular failure Kind.
type BuiltinFailureDetails struct {
	Kind                 string                `json:"kind"`
	Stage                string                `json:"stage,omitempty"`
	Trap                 string                `json:"trap,omitempty"`
	Precision            string                `json:"precision,omitempty"`
	Cache                string                `json:"cache,omitempty"`
	AllocatedBufferBytes *int64                `json:"allocated_buffer_bytes,omitempty"`
	ExplicitOOM          *bool                 `json:"explicit_oom,omitempty"`
	Evidence             string                `json:"evidence,omitempty"`
	ModelID              string                `json:"model_id,omitempty"`
	ShardCount           *int                  `json:"shard_count,omitempty"`
	Shards               []BuiltinFailureShard `json:"shards,omitempty"`
	Truncated            *bool                 `json:"truncated,omitempty"`
	Recoverable          *bool                 `json:"recoverable,omitempty"`
	NextAction           string                `json:"next_action,omitempty"`
	CPUFallbackAvailable *bool                 `json:"cpu_fallback_available,omitempty"`
	DeviceReason         *int64                `json:"device_reason,omitempty"`
}

// BuiltinRecoveryStatus is retained after an automatic load recovery reaches
// a terminal outcome so the polled GUI and debug API cannot miss it. Revision
// is a decimal string: JavaScript must not lose uint64 precision.
type BuiltinRecoveryStatus struct {
	Revision     string `json:"revision"`
	Phase        string `json:"phase"`         // load|soft_reload|restart_reinit
	Outcome      string `json:"outcome"`       // running|recovered|failed
	LoadAttempt  int    `json:"load_attempt"`  // >=1, saturated at MaxInt32
	RestartCount int    `json:"restart_count"` // >=0, saturated at MaxInt32
}

// BuiltinCachedLoadAdmission describes only the bounded host-side admission
// of a cache-only activation. Completion remains observable through Status:
// loading eventually becomes loaded or error.
type BuiltinCachedLoadAdmission string

const (
	BuiltinCachedLoadLoaded   BuiltinCachedLoadAdmission = "loaded"
	BuiltinCachedLoadAccepted BuiltinCachedLoadAdmission = "accepted"
	BuiltinCachedLoadPending  BuiltinCachedLoadAdmission = "pending"
)

// ── Native engine host ───────────────────────────────────────────────────────
// The built-in entry's only chat transport is the native hosted engine
// (builtinhost.go); without it a builtin: call is refused, never bridged.

var (
	builtinHostMu sync.Mutex
	builtinHost   *BuiltinHost
)

// InitBuiltinHost wires the native engine host when an engine dist is
// available (embedded into the binary or on disk). Safe to call once at
// startup; a missing dist is not an error — built-in calls are then refused
// as unavailable. contextSize <= 0 keeps the built-in default (160k).
func InitBuiltinHost(engineDir string, contextSize int) error {
	fsys, src := DiscoverBuiltinEngine(engineDir)
	if fsys == nil {
		return nil
	}
	host, err := NewBuiltinHostFS(fsys, src)
	if err != nil {
		return err
	}
	if contextSize > 0 {
		host.contextSize = contextSize
	}
	host.EnableBootCacheProbe()
	host.EnableAutoRecoverGenerate()
	builtinHostMu.Lock()
	builtinHost = host
	builtinHostMu.Unlock()
	// The engine window is NOT spawned here: starting a hidden GPU process
	// is the user's explicit call — the panel shows "Start engine" and boots
	// it on click (POST /api/v1/agent/builtin/engine). The boot cache probe
	// runs once that window connects, so a cached build then activates
	// automatically without a second click.
	return nil
}

// CloseBuiltinHost releases the built-in engine's loopback listener (and with
// it the fixed engine port, hostedEnginePort). The self-update watchdog calls
// this before starting the new version: the old process lingers to
// health-check the new one, and holding the port hostage would push the new
// instance onto a random ephemeral port — a different browser origin, so the
// engine's cached model shards would look empty for that entire run.
func CloseBuiltinHost() {
	builtinHostMu.Lock()
	host := builtinHost
	builtinHostMu.Unlock()
	if host != nil {
		host.Close()
	}
}

// GetBuiltinHost returns the native host, or nil when this build has no
// engine dist.
func GetBuiltinHost() *BuiltinHost {
	builtinHostMu.Lock()
	defer builtinHostMu.Unlock()
	return builtinHost
}

// BuiltinChatProvider returns a chat provider bound to the given hosted
// variant; the diagnostic harness (cmd/enginetest) drives it directly.
func BuiltinChatProvider(variantID string) (ChatProvider, error) {
	host := GetBuiltinHost()
	if host == nil {
		return nil, errors.New("no built-in engine host initialized")
	}
	return newHostedVariantChatProvider(host, variantID), nil
}

// BuiltinCombinedStatus is the panel-facing status of the built-in entry.
// When the native engine ships with the app its variants are ALWAYS
// the built-in rows (idle ones start the engine on demand). A build without
// the engine (development builds with --no-builtin-engine) reports the entry
// as absent and probes nothing: the retired bonsai-local-api bridge can no
// longer serve a built-in model.
func BuiltinCombinedStatus(ctx context.Context) BuiltinStatus {
	if host := GetBuiltinHost(); host != nil {
		st := host.Status()
		if st.Alive {
			st.Transport = "hosted"
			return st
		}
		// Engine window not started yet: the variants still render so the
		// picker shows both builds, but Alive stays HONEST — the panel's
		// button offers "Start engine" for this state, and lying alive=true
		// here would make it skip straight to Download/Load actions that
		// have no engine to talk to.
		//
		// A start that already FAILED (ENGINE_PORT_IN_USE, ENGINE_UDF_IN_USE,
		// a refused spawn) keeps its error state: the polled status is the
		// only surface that explains why the engine never came up, and
		// flattening it to "idle" leaves the panel inviting another click
		// that will fail the same way.
		if st.State != "error" {
			st.State = "idle"
		}
		st.Transport = "hosted-idle"
		return st
	}
	return BuiltinStatus{ID: builtinID, Name: builtinName, Model: builtinModel, State: "offline", Transport: "absent"}
}
