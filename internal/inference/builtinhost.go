// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// builtinhost.go — the native built-in inference host. The patched Bonsai
// WebGPU engine (a wllama worker) runs inside a Multidex-owned WebView2
// window; this file is the Go half of the pair:
//
//   - a private loopback HTTP server on a fixed port (hostedEnginePort, kept
//     stable because the engine's shard cache is partitioned by origin) serves
//     the engine dist at its root (the worker expects root-absolute /wasm/...
//     paths) with cross-origin-isolation headers, plus a tiny host page;
//   - the host page relays the engine worker protocol: an SSE stream carries
//     engine-bound requests, small POSTs carry worker events/responses back;
//   - Go exposes the pair as a ChatProvider and a load/status surface for the
//     agent panel. That page is the only transport of a built-in model call:
//     without it (no engine dist embedded or on disk, the page not connected,
//     or lost mid-call) the call ends as BuiltinUnavailableError, never on
//     another endpoint.
package inference

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/inference/enginedist"
)

// Built-in engine defaults: Bonsai 27B with a context sized so the q4_0 KV
// cache stays around ~3 GB (250k ctx measured 4.6 GB → 160k ≈ 3.0 GB). Both
// offered weight builds (binary Q1_0 and Bonsai 2 PQ2) run with the same context.
// nBatch == nUbatch deliberately: the native reader only returns a decode
// batch after all of it is ready. At the Q1 runtime's observed ~2 tok/s a
// 64-token batch left the UI silent for roughly 30 seconds and then dumped
// the whole reasoning paragraph at once. Eight keeps delivery and Stop within
// a few seconds without turning every token into a separate WASM round-trip.
const (
	hostedContextSize = 163_840
	hostedNBatch      = 8
	hostedNUbatch     = 8
	hostedMaxTokens   = 16_384
)

// hostedVariant is one selectable built-in weight build.
type hostedVariant struct {
	ID      string // panel-facing: "q1" | "v25_pq2" | "v25_ptq1"
	ModelID string // engine manifest id: "27b" | "27b_v25_pq2" | "27b_v25_ptq1"
	Label   string
	Bytes   int64 // full download size
}

func (v hostedVariant) runtimeContextSize(configured int) int {
	if configured <= 0 {
		configured = hostedContextSize
	}
	return configured
}

func (v hostedVariant) runtimeMaxTokens(profile GenerationProfile) int {
	return profileMaxTokens(profile, hostedMaxTokens, hostedMaxTokens)
}

func (v hostedVariant) loadParameters(manifestURL string, configuredContext int) map[string]interface{} {
	params := map[string]interface{}{
		"manifestUrl": manifestURL,
		"modelId":     v.ModelID,
		"backend":     "webgpu",
		"contextSize": v.runtimeContextSize(configuredContext),
		"benchmarkTuning": map[string]interface{}{
			"flashMode":   "auto",
			"kvCacheType": "q4_0",
			"wasmFlavor":  "auto",
			"nBatch":      hostedNBatch,
			"nUbatch":     hostedNUbatch,
		},
	}
	return params
}

// hostedVariantState tracks one variant through
// idle → downloading → downloaded → loading → loaded (or error).
type hostedVariantState struct {
	State               string
	Progress            float64
	LoadedBytes         int64
	TotalBytes          int64
	Repairing           bool
	RepairRevision      string
	RepairReason        string
	RepairShardNumber   int
	RepairShardCount    int
	Error               string
	FailureCategory     string
	FailureRequirement  string
	FailureCode         string
	FailureDetails      *BuiltinFailureDetails
	Recovery            *BuiltinRecoveryStatus
	LoadedContext       int
	LoadedContextAtMS   int64
	LoadedContextEpoch  uint64
	RequestedContext    int
	LoadedExecutionMode string
	LoadedPlacement     string
	// Downloaded is the sticky fact that this variant's shards are on disk.
	// State is transient — a failed load parks the variant at "error" — but
	// the weights survive it, so a retry must load instead of downloading
	// the whole build again.
	Downloaded bool
}

// markDownloaded records weights present on disk and nothing resident on the
// GPU: the state every path lands on after a completed download, a cache-probe
// hit, an unload, a crash, or a page swap.
func (vs *hostedVariantState) markDownloaded() {
	vs.State = "downloaded"
	vs.Progress = 1
	vs.Repairing = false
	vs.RepairReason = ""
	vs.RepairShardNumber = 0
	vs.RepairShardCount = 0
	vs.Downloaded = true
	vs.LoadedContext = 0
	vs.LoadedContextAtMS = 0
	vs.LoadedContextEpoch = 0
}

func (vs *hostedVariantState) clearFailure() {
	vs.Error = ""
	vs.FailureCategory = ""
	vs.FailureRequirement = ""
	vs.FailureCode = ""
	vs.FailureDetails = nil
}

func cloneBuiltinFailureDetails(details *BuiltinFailureDetails) *BuiltinFailureDetails {
	if details == nil {
		return nil
	}
	copy := *details
	copy.Shards = append([]BuiltinFailureShard(nil), details.Shards...)
	return &copy
}

// engineManifestFile is one shard entry in manifest/models.json.
type engineManifestFile struct {
	Path string `json:"path"`
	URL  string `json:"url"`
}

// engineManifestModel is the part of one engine manifest entry the host reads.
type engineManifestModel struct {
	ID            string               `json:"id"`
	DownloadBytes int64                `json:"downloadBytes"`
	Files         []engineManifestFile `json:"files"`
}

type engineManifestRepository struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

func engineManifest(fsys fs.FS) (engineManifestRepository, []engineManifestModel, bool) {
	raw, err := fs.ReadFile(fsys, "manifest/models.json")
	if err != nil {
		return engineManifestRepository{}, nil, false
	}
	var manifest struct {
		Repository engineManifestRepository `json:"repository"`
		Models     []engineManifestModel    `json:"models"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return engineManifestRepository{}, nil, false
	}
	return manifest.Repository, manifest.Models, true
}

func engineManifestModels(fsys fs.FS) ([]engineManifestModel, bool) {
	_, models, ok := engineManifest(fsys)
	return models, ok
}

// unofferedVariantsFromManifest collects every model present in manifest/models.json
// that is not offered in the picker (known retired builds first with their canonical
// IDs, followed by any other non-offered manifest entries). Startup cache upkeep
// evicts these automatically so obsolete downloaded weights never linger on disk.
func unofferedVariantsFromManifest(fsys fs.FS, offered []hostedVariant) []hostedVariant {
	models, ok := engineManifestModels(fsys)
	if !ok {
		return nil
	}
	offeredModels := make(map[string]bool, len(offered))
	for _, v := range offered {
		offeredModels[v.ModelID] = true
	}
	seenModels := make(map[string]bool)
	unoffered := []hostedVariant{}
	for _, candidate := range retiredVariantsFromManifest(fsys) {
		if offeredModels[candidate.ModelID] || seenModels[candidate.ModelID] {
			continue
		}
		seenModels[candidate.ModelID] = true
		unoffered = append(unoffered, candidate)
	}
	for _, m := range models {
		if m.ID == "" || offeredModels[m.ID] || seenModels[m.ID] {
			continue
		}
		seenModels[m.ID] = true
		unoffered = append(unoffered, hostedVariant{
			ID:      m.ID,
			ModelID: m.ID,
			Label:   m.ID,
			Bytes:   m.DownloadBytes,
		})
	}
	return unoffered
}

func encodeManifestPath(rawPath string) string {
	parts := strings.Split(rawPath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// offeredOPFSCacheKeys computes the exact wllama OPFS cache filenames
// ("<sha1(url)>_<basename>") for every shard of every offered variant.
// Returns nil unless every offered variant declares at least one resolvable
// shard URL, guaranteeing orphan OPFS pruning can never delete offered weights.
func offeredOPFSCacheKeys(fsys fs.FS, offered []hostedVariant) []string {
	if len(offered) == 0 {
		return nil
	}
	repo, models, ok := engineManifest(fsys)
	if !ok {
		return nil
	}
	byID := make(map[string]engineManifestModel, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	seen := make(map[string]bool)
	keys := []string{}
	for _, v := range offered {
		m, found := byID[v.ModelID]
		if !found || len(m.Files) == 0 {
			return nil
		}
		for _, f := range m.Files {
			shardURL := strings.TrimSpace(f.URL)
			if shardURL == "" {
				if repo.ID == "" || repo.Revision == "" || strings.TrimSpace(f.Path) == "" {
					return nil
				}
				shardURL = fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", repo.ID, repo.Revision, encodeManifestPath(f.Path))
			}
			parts := strings.Split(shardURL, "/")
			base := parts[len(parts)-1]
			if base == "" {
				return nil
			}
			sum := sha1.Sum([]byte(shardURL))
			key := fmt.Sprintf("%x_%s", sum, base)
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// retiredHostedVariants are builds Multidex no longer offers. They are never
// resolved, started, probed or listed; the one thing they keep is the explicit
// diagnostic cache eviction, so weights downloaded before a build was retired
// can still be reclaimed from the engine's OPFS cache.
var retiredHostedVariants = []hostedVariant{
	{ID: "q2", ModelID: "27b_q2", Label: "Bonsai 27B Q2"},
	{ID: "v2_pq2", ModelID: "27b_v2_pq2", Label: "Bonsai 2 27B PQ2"},
}

// replacedHostedVariants: a retired build's routes run on its replacement, its weights go once that is verified.
var replacedHostedVariants = map[string]string{"v2_pq2": "v25_pq2"}

// retiredVariantsFromManifest keeps the retired builds the engine dist still
// lists: the engine cannot evict a model id its manifest does not know.
func retiredVariantsFromManifest(fsys fs.FS) []hostedVariant {
	models, _ := engineManifestModels(fsys)
	retired := []hostedVariant{}
	for _, candidate := range retiredHostedVariants {
		for _, m := range models {
			if m.ID == candidate.ModelID {
				candidate.Bytes = m.DownloadBytes
				retired = append(retired, candidate)
				break
			}
		}
	}
	return retired
}

// variantsFromManifest maps the engine manifest onto the supported 27B panel
// variants: the small binary Q1_0 build ("q1") and Bonsai 2.5 in its two
// ternary packings ordered by size, PTQ1_0 ("v25_ptq1") and PQ2_0 ("v25_pq2"). The retired
// Q2_0 ("27b_q2") and Bonsai 2 PQ2 ("27b_v2_pq2") builds may still be listed
// by the engine dist but are deliberately not offered (see
// retiredHostedVariants). WaveCut owns
// the automatic FP16/FP32 WebGPU choice; Multidex keeps selecting the same
// model and cached weights. Downloads of different variants may run in
// parallel; only one is resident in the engine at a time.
func variantsFromManifest(fsys fs.FS) []hostedVariant {
	fallback := []hostedVariant{{ID: "q1", ModelID: "27b", Label: "Bonsai 27B"}}
	models, ok := engineManifestModels(fsys)
	if !ok {
		return fallback
	}
	variants := []hostedVariant{}
	for _, m := range models {
		switch m.ID {
		case "27b":
			variants = append(variants, hostedVariant{ID: "q1", ModelID: "27b", Label: "Bonsai 27B Q1", Bytes: m.DownloadBytes})
		case "27b_v25_pq2":
			variants = append(variants, hostedVariant{ID: "v25_pq2", ModelID: "27b_v25_pq2", Label: "Bonsai 2.5 27B PQ2", Bytes: m.DownloadBytes})
		case "27b_v25_ptq1":
			variants = append(variants, hostedVariant{ID: "v25_ptq1", ModelID: "27b_v25_ptq1", Label: "Bonsai 2.5 27B PTQ1", Bytes: m.DownloadBytes})
		}
	}
	order := map[string]int{"q1": 0, "v25_ptq1": 1, "v25_pq2": 2}
	sort.SliceStable(variants, func(i, j int) bool { return order[variants[i].ID] < order[variants[j].ID] })
	if len(variants) == 0 {
		return fallback
	}
	if len(variants) == 1 && variants[0].ID == "q1" {
		variants[0].Label = "Bonsai 27B"
	}
	return variants
}

// hostedCommand is one message pushed to the engine page over SSE. Payload is
// a complete engine-protocol request; the page forwards it verbatim to the
// worker via postMessage.
type hostedCommand struct {
	Kind    string          `json:"kind"` // "engine"
	Payload json.RawMessage `json:"payload,omitempty"`
	Epoch   uint64          `json:"-"`
}

// hostedResult is what the engine page POSTs back: either a page-level event
// (hello) or a verbatim engine worker message. The page posts extra fields
// (e.g. hello's webgpu flag) that nothing reads; decoding stays tolerant.
type hostedResult struct {
	Kind    string          `json:"kind,omitempty"` // "hello" | "" (engine message)
	Message json.RawMessage `json:"message,omitempty"`
	// Reassert marks a repeated hello from the same live worker (an SSE
	// reopen): it refreshes the epoch mark without demoting the resident model.
	Reassert bool `json:"reassert,omitempty"`
}

type hostedPending struct {
	resolve chan hostedOutcome
	onEvent func(event map[string]interface{})
	epoch   uint64
}

type hostedOutcome struct {
	result json.RawMessage
	err    error
}

const (
	hostedEngineErrorCodeCap    = 128
	hostedEngineErrorMessageCap = 8 << 10
	hostedEngineErrorDetailsCap = 32 << 10
	hostedAdapterNullAttempts   = 3
)

type hostedEngineError struct {
	Code    string
	Message string
	Details json.RawMessage
}

func (e *hostedEngineError) Error() string {
	if e == nil {
		return "engine error"
	}
	if e.Code == "" {
		return e.Message
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

type hostedGateRejection struct {
	Code        string `json:"code"`
	Requirement string `json:"requirement,omitempty"`
}

type hostedGateDecisionDetails struct {
	Rejections []hostedGateRejection `json:"rejections"`
	Adapter    *struct {
		Available         *bool  `json:"available"`
		UnavailableReason string `json:"unavailableReason"`
		Attempts          int    `json:"attempts"`
		ElapsedMS         int    `json:"elapsedMs"`
	} `json:"adapter"`
}

type hostedNativeLoadTrapDetails struct {
	Kind                 string `json:"kind"`
	Stage                string `json:"stage"`
	Trap                 string `json:"trap"`
	Precision            string `json:"precision"`
	Cache                string `json:"cache"`
	AllocatedBufferBytes *int64 `json:"allocatedBufferBytes"`
	ExplicitOOM          *bool  `json:"explicitOom"`
	Evidence             string `json:"evidence"`
}

type hostedCacheUnreadableDetails struct {
	Kind       string `json:"kind"`
	ModelID    string `json:"modelId"`
	ShardCount int    `json:"shardCount"`
	Shards     []struct {
		Index int    `json:"index"`
		Path  string `json:"path"`
	} `json:"shards"`
	Truncated *bool `json:"truncated"`
}

type hostedDeviceLostDetails struct {
	Recoverable          *bool  `json:"recoverable"`
	NextAction           string `json:"nextAction"`
	Stage                string `json:"stage"`
	ModelID              string `json:"modelId"`
	CPUFallbackAvailable *bool  `json:"cpuFallbackAvailable"`
	Signal               struct {
		Reason *int64 `json:"reason"`
	} `json:"signal"`
}

type hostedLoadFailure struct {
	Code        string
	Category    string
	Requirement string
	Details     *BuiltinFailureDetails
}

type hostedAdapterRecoveryFlow struct {
	variantID string
	oldEpoch  uint64
	stop      <-chan struct{}
}

type engineWindowProcess struct {
	cmd     *exec.Cmd
	guard   agentCommandGuard
	done    chan struct{}
	epoch   uint64
	waitErr error
	stderr  *engineDiagnosticTail
	// Only the native WebView host opts in. Closing this exact-owned pipe
	// requests orderly WebView teardown before the Job kill fallback.
	shutdownPipe io.WriteCloser
}

type engineRestartCall struct {
	done      chan struct{}
	restarted bool
	err       error
	owner     *hostedAdapterRecoveryFlow
}

type engineReservation struct {
	host          *BuiltinHost
	owner         uint64
	epoch         uint64
	connectionGen int64
}

type hostedVariantStart struct {
	reservation *engineReservation
	cacheOnly   bool
}

// BuiltinHost owns the loopback engine server and the live page connection.
type BuiltinHost struct {
	engineFS    fs.FS
	engineSrc   string // where the dist came from: a directory path or "embedded"
	workerRel   string // "assets/worker-<hash>.js"
	contextSize int    // 0 = hostedContextSize default
	// bootID names THIS host instance. The engine port is fixed across
	// restarts (hostedEnginePort), so an engine window orphaned by an earlier
	// process reconnects to the CURRENT server — its watchdog sees a healthy
	// /engine/info, and its page then fights the fresh window for the SSE
	// stream every few seconds, splitting requests across two workers (load
	// lands in one, generate in the other → MODEL_NOT_LOADED). Every engine
	// endpoint therefore requires ?boot=<bootID>; a stale page gets 410 and
	// its watchdog treats that as a dead parent.
	bootID string

	engineLifecycleMu    sync.Mutex
	engineStartGateMu    sync.Mutex
	engineStartGate      func() error
	engineStartGateReady bool
	engineEpoch          atomic.Uint64
	stopGen              atomic.Uint64
	debugForceF32        atomic.Bool
	engineFallbackMode   atomic.Int32
	engineProc           *engineWindowProcess
	restartCall          *engineRestartCall
	engineCommand        func(string) *exec.Cmd // test seam; nil uses this executable
	exclusiveAdmission   sync.RWMutex
	serverStartMu        sync.Mutex
	lifecycleStop        chan struct{}
	lifecycleStopped     bool
	lifecycleClosing     bool
	enginePort           int           // 0 = hostedEnginePort; test seam only
	enginePortWait       time.Duration // 0 = hostedEnginePortHandoffTimeout
	testEphemeralPort    bool          // deterministic test harness only

	mu                sync.Mutex
	server            *http.Server
	baseURL           string
	startError        string
	commands          chan hostedCommand
	connected         bool
	connectedEpoch    uint64
	helloEpoch        uint64
	restarting        bool
	pending           map[string]*hostedPending
	seq               int64
	sseGen            int64 // bumps per page connection; stale streams stand down
	slotDirty         bool  // a generation was cancelled mid-flight; next one must clean-prefill
	exclusiveReserved bool  // admits only call-local benchmark generations for one seed block
	exclusiveOwner    uint64
	exclusiveOwnerSeq uint64

	// generationGate serializes every hosted generate (chat, tools, memory and
	// worker jobs, structured calls) for the worker's single native slot in
	// fair FIFO order; see hostedGenerationGate.
	generationGate hostedGenerationGate
	// now is the busy-retry clock; nil means time.Now (test seam only).
	now func() time.Time

	loadMu        sync.Mutex
	variants      []hostedVariant
	vstate        map[string]*hostedVariantState
	busy          map[string]bool // per-variant flow goroutine guard
	probing       map[string]bool // per-variant boot cache-probe guard (see probeVariantCache)
	unloading     map[string]bool // per-variant unload-RPC-in-flight guard (see UnloadActive)
	active        string          // variant that owns the engine (loading or loaded)
	probeEpoch    uint64
	probeFinished map[string]bool
	probeRunning  bool
	probeBlocked  bool
	// An unsettled boot cache probe is an ambiguous OPFS read: the Go caller
	// has stopped waiting, but the old worker may still be reading.  Clearing
	// probing alone would let a real flow overlap it.  Keep the epoch blocked
	// until a user start coalesces a full worker restart; the queued starts are
	// released only after a different, connected epoch exists.
	probeRecoveryEpoch   uint64
	probeRecoveryRunning bool
	probeRecoveryStarts  map[string]hostedVariantStart
	probeSuppressNext    bool
	adapterRecovery      *hostedAdapterRecoveryFlow
	recoveryRevision     uint64
	// restartResumeVariant names the variant whose in-flight flow continues
	// on the replacement epoch of the next restart (the precision fallback).
	// normalizeEngineState consumes it and keeps that variant's running
	// recovery; every other running recovery died with the old epoch.
	restartResumeVariant string
	// retired lists the no-longer-offered builds the engine dist still ships;
	// only EvictVariantCache accepts them.
	retired []hostedVariant
	// unoffered lists every model in manifest/models.json that is not in variants
	// (known retired builds plus any other unlisted manifest entries) for automatic
	// startup eviction.
	unoffered []hostedVariant
	// offeredCacheKeys holds the exact wllama OPFS shard filenames for every
	// offered variant, or nil when manifest URLs are incomplete (disabling
	// orphan OPFS pruning fail-safely).
	offeredCacheKeys []string
	// reclaiming admits one background cleanup of obsolete weights at a time.
	reclaiming atomic.Bool

	// autoProbeCache enables the boot-time cache re-detection probe (see
	// EnableBootCacheProbe). Off by default so the deterministic test harness
	// (which drives StartVariant immediately after connecting a fake engine)
	// never races against a background probe for the same variant.
	autoProbeCache bool

	// autoRecoverGenerate makes a generation that hit an unrecoverable
	// worker state (ENGINE_BUSY wedge or a fatal (ABORT)/device-loss)
	// transparently reset the worker, reload the model, and re-run itself —
	// so any burst of Stops still ends with the message answered and no
	// manual "Load model". Production turns it on (InitBuiltinHost); the
	// deterministic test harness leaves it off so a crash test asserts the
	// bare reset without a 4-minute model-reload wait.
	autoRecoverGenerate bool
}

const (
	engineFallbackAuto int32 = iota
	engineFallbackFP16GPU
	engineFallbackFP32GPU
	engineFallbackFP32Hybrid
	engineFallbackAutoFP32GPU
	engineFallbackAutoFP32Hybrid
	engineFallbackAutoNoF16
)

func engineFallbackModeName(mode int32) string {
	switch mode {
	case engineFallbackFP16GPU:
		return "fp16-gpu"
	case engineFallbackFP32GPU:
		return "fp32-gpu"
	case engineFallbackFP32Hybrid:
		return "fp32-hybrid"
	case engineFallbackAutoFP32GPU:
		return "auto-fp32-gpu"
	case engineFallbackAutoFP32Hybrid:
		return "auto-fp32-hybrid"
	case engineFallbackAutoNoF16:
		return "auto-no-f16"
	default:
		return "auto"
	}
}

// EnableBootCacheProbe turns on the hello-triggered cache probe: production
// wiring calls this once after construction (see InitBuiltinHost) so that a
// full app restart re-detects a model that was already downloaded in an
// earlier run instead of showing "Download" again.
func (h *BuiltinHost) EnableBootCacheProbe() { h.autoProbeCache = true }

// EnableAutoRecoverGenerate turns on transparent generate recovery (see
// autoRecoverGenerate); production wiring calls it once after construction.
func (h *BuiltinHost) EnableAutoRecoverGenerate() { h.autoRecoverGenerate = true }

// SetEngineStartGate installs the process-wide pre-spawn boundary used by the
// desktop host. The gate must finish before any engine window can open OPFS or
// begin a cache probe/download. Production sets it once during server startup.
func (h *BuiltinHost) SetEngineStartGate(gate func() error) {
	h.engineStartGateMu.Lock()
	h.engineStartGate = gate
	h.engineStartGateReady = gate == nil
	h.engineStartGateMu.Unlock()
}

func (h *BuiltinHost) passEngineStartGate() error {
	h.engineStartGateMu.Lock()
	defer h.engineStartGateMu.Unlock()
	if h.engineStartGateReady || h.engineStartGate == nil {
		return nil
	}
	if err := h.engineStartGate(); err != nil {
		return &builtinEngineStartGateError{cause: err}
	}
	h.engineStartGateReady = true
	return nil
}

// NewBuiltinHost prepares (but does not start) a host for the given engine
// dist directory. It fails when the directory does not look like a built
// engine (worker bundle + wasm present).
func NewBuiltinHost(engineDir string) (*BuiltinHost, error) {
	return NewBuiltinHostFS(os.DirFS(engineDir), engineDir)
}

// NewBuiltinHostFS is NewBuiltinHost over any engine dist filesystem (a disk
// directory or the dist embedded into the release binary).
func NewBuiltinHostFS(fsys fs.FS, src string) (*BuiltinHost, error) {
	worker, err := findEngineWorkerFS(fsys, src)
	if err != nil {
		return nil, err
	}
	boot := make([]byte, 16)
	if _, err := rand.Read(boot); err != nil {
		return nil, fmt.Errorf("builtin engine boot id: %w", err)
	}
	variants := variantsFromManifest(fsys)
	h := &BuiltinHost{
		engineFS:         fsys,
		engineSrc:        src,
		workerRel:        worker,
		bootID:           hex.EncodeToString(boot),
		commands:         make(chan hostedCommand, 64),
		pending:          map[string]*hostedPending{},
		variants:         variants,
		retired:          retiredVariantsFromManifest(fsys),
		unoffered:        unofferedVariantsFromManifest(fsys, variants),
		offeredCacheKeys: offeredOPFSCacheKeys(fsys, variants),
		vstate:           map[string]*hostedVariantState{},
		busy:             map[string]bool{},
		probing:          map[string]bool{},
		unloading:        map[string]bool{},
		probeFinished:    map[string]bool{},
		recoveryRevision: uint64(time.Now().UnixNano()),
		lifecycleStop:    make(chan struct{}),
	}
	for _, v := range h.variants {
		h.vstate[v.ID] = &hostedVariantState{State: "idle"}
	}
	return h, nil
}

// variant resolves a panel variant id; unknown or legacy ids ("bonsai", "")
// fall back to the first variant.
func (h *BuiltinHost) variant(id string) hostedVariant {
	if replacement, ok := replacedHostedVariants[id]; ok {
		id = replacement
	}
	for _, v := range h.variants {
		if v.ID == id {
			return v
		}
	}
	return h.variants[0]
}

// ResolveVariantID canonicalizes a picker variant id.
func (h *BuiltinHost) ResolveVariantID(id string) string { return h.variant(id).ID }

// ResolveRequestedVariantID resolves a user-facing activation or chat route.
// The empty and legacy "bonsai" ids keep the first-variant default; any other
// id must name an offered variant, so a retired build (the first-generation
// ternary "q2") is refused instead of silently served by another model.
func (h *BuiltinHost) ResolveRequestedVariantID(id string) (string, bool) {
	if id == "" || id == builtinID {
		return h.variants[0].ID, true
	}
	return h.ResolveExplicitVariantID(id)
}

// ResolveExplicitVariantID accepts only a concrete hosted variant, or a
// retired build whose replacement is offered. Automatic activation must never
// inherit the legacy empty/unknown-to-first fallback used by the user-facing
// download endpoint.
func (h *BuiltinHost) ResolveExplicitVariantID(id string) (string, bool) {
	if replacement, ok := replacedHostedVariants[id]; ok {
		id = replacement
	}
	for _, variant := range h.variants {
		if variant.ID == id {
			return variant.ID, true
		}
	}
	return "", false
}

// findEngineWorker locates the hashed worker bundle inside dist/assets.
func findEngineWorker(dir string) (string, error) {
	return findEngineWorkerFS(os.DirFS(dir), dir)
}

func findEngineWorkerFS(fsys fs.FS, src string) (string, error) {
	entries, err := fs.ReadDir(fsys, "assets")
	if err != nil {
		return "", fmt.Errorf("builtin engine %q: %w", src, err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "worker-") && strings.HasSuffix(name, ".js") {
			if _, err := fs.Stat(fsys, "wasm/wllama.wasm"); err != nil {
				return "", fmt.Errorf("builtin engine %q: wasm/wllama.wasm missing", src)
			}
			return "assets/" + name, nil
		}
	}
	return "", fmt.Errorf("builtin engine %q: no assets/worker-*.js bundle", src)
}

// DiscoverBuiltinEngine resolves the engine dist source: an explicit config
// dir wins, then the dist embedded into the binary (release builds), then the
// developer disk layouts. Returns (nil, "") when nothing usable is found.
func DiscoverBuiltinEngine(configured string) (fs.FS, string) {
	if configured != "" {
		if _, err := findEngineWorker(configured); err == nil {
			return os.DirFS(configured), configured
		}
	}
	if fsys, ok := enginedist.FS(); ok {
		if _, err := findEngineWorkerFS(fsys, "embedded"); err == nil {
			return fsys, "embedded"
		}
	}
	if dir := DiscoverBuiltinEngineDir(); dir != "" {
		return os.DirFS(dir), dir
	}
	return nil, ""
}

// DiscoverBuiltinEngineDir resolves an on-disk engine dist directory next to
// the executable ("builtin-engine"). Explicit config paths and embedded assets
// are handled by DiscoverBuiltinEngine, the single owner of the full order.
func DiscoverBuiltinEngineDir() string {
	candidates := []string{}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "builtin-engine"))
	}
	for _, c := range candidates {
		if _, err := findEngineWorker(c); err == nil {
			return c
		}
	}
	return ""
}

// hostedEnginePort is the loopback port the built-in engine page is served
// on. It MUST be stable across app restarts: the browser's shard cache
// (IndexedDB/Cache Storage inside the WebView2 profile) is partitioned by
// origin, and origin includes the port — a random port makes an already-
// downloaded build look absent and can trigger a multi-gigabyte redownload.
// Production therefore never falls back to an ephemeral port.
const (
	hostedEnginePort                  = 51987
	hostedEnginePortHandoffTimeout    = 8 * time.Second
	hostedEnginePortRetryInterval     = 100 * time.Millisecond
	hostedEngineProfileHandoffTimeout = 8 * time.Second
)

var ErrBuiltinEnginePortInUse = errors.New("ENGINE_PORT_IN_USE")
var ErrBuiltinEngineProfileInUse = errors.New("ENGINE_UDF_IN_USE")

// ErrBuiltinEngineStartBlocked classifies a fail-closed desktop pre-spawn gate
// without replacing its actionable user-facing cause.
var ErrBuiltinEngineStartBlocked = errors.New("BUILTIN_ENGINE_START_BLOCKED")

// The engine page, not the model, is why an engine request was not served:
// it was not connected for the request's epoch, or it dropped its stream
// while the request was pending. A chat call ends as BuiltinUnavailableError.
var (
	errHostedPageNotConnected = errors.New("Built-in engine page is not connected")
	errHostedPageDisconnected = errors.New("Built-in engine page disconnected")
)

type builtinEngineStartGateError struct {
	cause error
}

func (err *builtinEngineStartGateError) Error() string { return err.cause.Error() }
func (err *builtinEngineStartGateError) Unwrap() error { return err.cause }
func (err *builtinEngineStartGateError) Is(target error) bool {
	return target == ErrBuiltinEngineStartBlocked || errors.Is(err.cause, target)
}

func (h *BuiltinHost) configuredEnginePort() int {
	if h.enginePort > 0 {
		return h.enginePort
	}
	return hostedEnginePort
}

func (h *BuiltinHost) configuredEnginePortWait() time.Duration {
	if h.enginePortWait > 0 {
		return h.enginePortWait
	}
	return hostedEnginePortHandoffTimeout
}

func (h *BuiltinHost) listenEngineServer(stop <-chan struct{}) (net.Listener, error) {
	if h.testEphemeralPort {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	port := h.configuredEnginePort()
	address := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(h.configuredEnginePortWait())
	var lastErr error
	for {
		ln, err := net.Listen("tcp", address)
		if err == nil {
			return ln, nil
		}
		lastErr = err
		if !isEngineAddressInUse(err) {
			return nil, fmt.Errorf("bind built-in engine port %d: %w", port, err)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf(
				"%w: built-in engine port %d is still owned by another process; close the older Multidex instance and retry: %v",
				ErrBuiltinEnginePortInUse, port, lastErr,
			)
		}
		timer := time.NewTimer(hostedEnginePortRetryInterval)
		select {
		case <-stop:
			timer.Stop()
			return nil, context.Canceled
		case <-timer.C:
		}
	}
}

// Start binds the loopback server. Idempotent.
func (h *BuiltinHost) Start() (string, error) {
	h.serverStartMu.Lock()
	defer h.serverStartMu.Unlock()

	h.mu.Lock()
	if h.lifecycleClosing {
		h.mu.Unlock()
		return "", errors.New("built-in engine host is closing")
	}
	if h.server != nil {
		base := h.baseURL
		h.mu.Unlock()
		return base, nil
	}
	// Close is reversible for the host object: a later explicit Start opens a
	// fresh lifecycle generation. Recovery goroutines retain the old, closed
	// channel and therefore cannot leak into the new generation.
	if h.lifecycleStopped {
		h.lifecycleStop = make(chan struct{})
		h.lifecycleStopped = false
	}
	stop := h.lifecycleStop
	h.mu.Unlock()

	ln, err := h.listenEngineServer(stop)
	if err != nil {
		if errors.Is(err, ErrBuiltinEnginePortInUse) {
			h.mu.Lock()
			h.startError = boundHostedEngineText(err.Error(), hostedEngineErrorMessageCap)
			h.mu.Unlock()
			log.Printf("builtin engine start failed: %v", err)
		}
		return "", err
	}
	h.mu.Lock()
	if h.lifecycleClosing || lifecycleCancelled(stop) {
		h.mu.Unlock()
		_ = ln.Close()
		return "", context.Canceled
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.handleHostPage)
	mux.HandleFunc("GET /engine/events", h.handleEvents)
	mux.HandleFunc("POST /engine/result", h.handleResult)
	mux.HandleFunc("GET /engine/info", h.handleInfo)
	mux.Handle("GET /", engineMIME(engineDebugFileServer(h.engineFS, h.workerRel, &h.debugForceF32)))
	h.server = &http.Server{Handler: coiHeaders(mux)}
	srv := h.server
	h.baseURL = fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	h.startError = ""
	base := h.baseURL
	h.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return base, nil
}

// Close shuts the loopback server down and frees its port. Safe to call
// multiple times; a later Start would bind afresh.
func (h *BuiltinHost) Close() {
	// Signal first. A recovery restart may currently own engineLifecycleMu;
	// closing its lifecycle channel makes the bounded backoff/readiness waits
	// stand down before Close waits to reap the window process.
	h.mu.Lock()
	if !h.lifecycleStopped {
		close(h.lifecycleStop)
		h.lifecycleStopped = true
	}
	h.lifecycleClosing = true
	h.mu.Unlock()

	h.engineLifecycleMu.Lock()
	h.mu.Lock()
	h.engineEpoch.Add(1)
	h.restarting = true
	h.connected = false
	h.connectedEpoch = 0
	h.helloEpoch = 0
	h.sseGen++
	proc := h.engineProc
	h.mu.Unlock()
	h.failPending(errors.New("Built-in engine host is closing"))
	h.drainCommands()
	if proc != nil {
		if err := h.stopEngineWindowProcess(proc, 5*time.Second); err != nil {
			log.Printf("builtin engine close: %v", err)
		}
	}
	h.mu.Lock()
	srv := h.server
	h.server = nil
	h.baseURL = ""
	h.restarting = false
	h.lifecycleClosing = false
	h.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	h.engineLifecycleMu.Unlock()
}

func (h *BuiltinHost) lifecycleSignal() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lifecycleStop
}

func lifecycleCancelled(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// engineFileServer serves the engine dist from any fs.FS, including the
// zip-backed embedded dist whose files cannot Seek: each file is buffered
// (largest is the ~8 MB wasm) and served with range support. fs.ValidPath
// semantics reject traversal, absolute paths and "..".
func engineFileServer(fsys fs.FS) http.Handler {
	return engineDebugFileServer(fsys, "", nil)
}

func engineDebugFileServer(fsys fs.FS, workerRel string, forceF32 *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if forceF32 != nil && forceF32.Load() && name == workerRel {
			// The engine worker and its embedded native-worker source each probe
			// shader-f16 independently. Adapt the served response for the selected
			// FP32 fallback rung so every probe selects the same precision. This
			// also serves diagnostics; packaged bytes and FP16 responses stay intact.
			replacements := [][2][]byte{
				{[]byte("s=!!(e?.features)?.has(`shader-f16`)"), []byte("s=!1")},
				{[]byte("function pt(e){return e&&!e.features.includes(`shader-f16`)?`webgpu-f32`:`webgpu-f16`}"), []byte("function pt(e){return`webgpu-f32`}")},
				{[]byte("return adapter.features.has(WebGPU.FeatureName[featureEnumValue])"), []byte("return WebGPU.FeatureName[featureEnumValue]===`shader-f16`?!1:adapter.features.has(WebGPU.FeatureName[featureEnumValue])")},
				{[]byte("report(){return{...gn(this.lines),explicitOom:this.explicitOom,webgpuTrace:[...this.webgpuTrace]}}"), []byte("report(){return{...gn(this.lines),explicitOom:this.explicitOom,debugLines:this.lines.slice(-256),webgpuTrace:[...this.webgpuTrace]}}")},
				{[]byte("report(){return{...gn(this.lines),webgpuTrace:[...this.webgpuTrace]}}"), []byte("report(){return{...gn(this.lines),debugLines:this.lines.slice(-256),webgpuTrace:[...this.webgpuTrace]}}")},
			}
			for index, replacement := range replacements {
				if index < 3 && bytes.Count(data, replacement[0]) != 1 {
					http.Error(w, "engine FP32 precision adapter does not match the packaged worker", http.StatusInternalServerError)
					return
				}
				data = bytes.Replace(data, replacement[0], replacement[1], 1)
			}
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
}

// engineMIME pins content types the engine cannot live without: module
// workers require a JavaScript MIME and instantiateStreaming requires
// application/wasm, while Go's detection may defer to a broken Windows
// registry (.js → text/plain).
func engineMIME(next http.Handler) http.Handler {
	types := map[string]string{
		".js":   "text/javascript; charset=utf-8",
		".mjs":  "text/javascript; charset=utf-8",
		".wasm": "application/wasm",
		".json": "application/json; charset=utf-8",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct, ok := types[strings.ToLower(filepath.Ext(r.URL.Path))]; ok {
			w.Header().Set("Content-Type", ct)
		}
		next.ServeHTTP(w, r)
	})
}

// coiHeaders makes every response cross-origin-isolation friendly: the engine
// needs SharedArrayBuffer (COOP+COEP) and its subresources need CORP.
func coiHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		head := w.Header()
		head.Set("Cross-Origin-Opener-Policy", "same-origin")
		head.Set("Cross-Origin-Embedder-Policy", "require-corp")
		head.Set("Cross-Origin-Resource-Policy", "cross-origin")
		head.Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// BaseURL returns the host page origin, empty until Start.
func (h *BuiltinHost) BaseURL() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.baseURL
}

// PageConnected reports whether the engine page currently holds the SSE stream.
func (h *BuiltinHost) PageConnected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connected
}

// ModelLoaded reports whether any variant is resident on the engine.
func (h *BuiltinHost) ModelLoaded() bool {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	return h.active != "" && h.vstate[h.active] != nil && h.vstate[h.active].State == "loaded"
}

// VariantLoaded reports whether the given variant is the resident one.
func (h *BuiltinHost) VariantLoaded(id string) bool {
	v := h.variant(id)
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	return h.active == v.ID && h.vstate[v.ID].State == "loaded"
}

// Status folds the hosted transport into the panel's BuiltinStatus shape:
// the aggregate fields mirror the active variant, Variants carries each row.
func (h *BuiltinHost) Status() BuiltinStatus {
	alive := h.PageConnected()
	epoch := h.engineEpoch.Load()
	ready := h.readyForEpoch(epoch)
	base := h.BaseURL()
	h.mu.Lock()
	startError := h.startError
	h.mu.Unlock()
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	st := BuiltinStatus{
		ID:      builtinID,
		Name:    builtinName,
		BaseURL: base,
		Model:   builtinModel,
		Alive:   alive,
		State:   "idle",
	}
	if startError != "" {
		st.State = "error"
		st.Error = startError
	}
	if h.active != "" {
		if vs := h.vstate[h.active]; vs != nil {
			st.State = vs.State
			st.Progress = vs.Progress
			st.LoadedBytes = vs.LoadedBytes
			st.TotalBytes = vs.TotalBytes
			st.Error = vs.Error
		}
	}
	for _, v := range h.variants {
		vs := h.vstate[v.ID]
		var recovery *BuiltinRecoveryStatus
		if vs.Recovery != nil {
			copy := *vs.Recovery
			recovery = &copy
		}
		variantStatus := BuiltinVariantStatus{
			ID:                 v.ID,
			Label:              v.Label,
			Bytes:              v.Bytes,
			State:              vs.State,
			Progress:           vs.Progress,
			LoadedBytes:        vs.LoadedBytes,
			TotalBytes:         vs.TotalBytes,
			Repairing:          vs.Repairing,
			RepairRevision:     vs.RepairRevision,
			RepairReason:       vs.RepairReason,
			RepairShardNumber:  vs.RepairShardNumber,
			RepairShardCount:   vs.RepairShardCount,
			Error:              vs.Error,
			FailureCategory:    vs.FailureCategory,
			FailureRequirement: vs.FailureRequirement,
			FailureCode:        vs.FailureCode,
			FailureDetails:     cloneBuiltinFailureDetails(vs.FailureDetails),
			Recovery:           recovery,
			Active:             h.active == v.ID,
			Downloaded:         vs.Downloaded,
			Probing:            h.probing[v.ID],
			Unloading:          h.unloading[v.ID],
		}
		if ready && h.epochCurrent(epoch) && h.active == v.ID && vs.State == "loaded" && vs.LoadedContext > 0 && vs.LoadedContextAtMS > 0 && vs.LoadedContextEpoch == epoch {
			variantStatus.RequestedContext = vs.RequestedContext
			variantStatus.LoadedContext = vs.LoadedContext
			variantStatus.ExecutionMode = vs.LoadedExecutionMode
			variantStatus.Placement = vs.LoadedPlacement
			variantStatus.ContextLimited = vs.RequestedContext > vs.LoadedContext
		}
		st.Variants = append(st.Variants, variantStatus)
	}
	if !st.Alive && st.State != "error" {
		st.State = "offline"
	}
	return st
}

// ── Engine page endpoints ────────────────────────────────────────────────────

// checkBoot gates an engine endpoint to pages spawned by THIS host instance:
// the window URL carries ?boot=<bootID> and the page echoes it on every
// request. A mismatch (an orphan window from a previous process reattaching
// through the fixed port) gets 410 Gone — its EventSource stops retrying and
// its watchdog reads the status as a dead parent.
func (h *BuiltinHost) checkBoot(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("boot") == h.bootID {
		expected := h.engineEpoch.Load()
		got, err := strconv.ParseUint(r.URL.Query().Get("epoch"), 10, 64)
		if expected == 0 && r.URL.Query().Get("epoch") == "" {
			return true // legacy in-process test pages, before a process is spawned
		}
		if err == nil && got == expected {
			return true
		}
	}
	http.Error(w, "stale engine page: this Multidex instance is not your parent", http.StatusGone)
	return false
}

func (h *BuiltinHost) requestEpoch(r *http.Request) uint64 {
	epoch, _ := strconv.ParseUint(r.URL.Query().Get("epoch"), 10, 64)
	return epoch
}

func (h *BuiltinHost) epochCurrent(epoch uint64) bool {
	return h.engineEpoch.Load() == epoch
}

func (h *BuiltinHost) readyForEpoch(epoch uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.restarting && h.connected && h.connectedEpoch == epoch && h.helloEpoch == epoch
}

func (h *BuiltinHost) drainCommands() {
	for {
		select {
		case <-h.commands:
		default:
			return
		}
	}
}

func (h *BuiltinHost) handleInfo(w http.ResponseWriter, r *http.Request) {
	if !h.checkBoot(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"worker": "/" + h.workerRel,
	})
}

func (h *BuiltinHost) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !h.checkBoot(w, r) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	epoch := h.requestEpoch(r)
	if h.autoProbeCache {
		h.prepareBootProbeBarrier(epoch)
	}
	h.mu.Lock()
	if h.engineEpoch.Load() != epoch {
		h.mu.Unlock()
		// Nothing has been written yet, so this is a REAL 410: the stale
		// page's EventSource sees a terminal status and stands down instead
		// of retrying a half-open stream. (Flushing the 200 first turned this
		// into a no-op that only logged a superfluous WriteHeader.)
		http.Error(w, "stale engine page", http.StatusGone)
		return
	}
	h.connected = true
	h.connectedEpoch = epoch
	h.sseGen++
	gen := h.sseGen
	commands := h.commands
	h.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	// h.vstate only lives in this process's memory, so a full app restart
	// forgets every variant's "downloaded" state even though the actual
	// shards are still cached in the engine's own storage. Probe each idle
	// variant's cache (read-only — never triggers a real download) so an
	// already-downloaded build shows "Load model" instead of "Download"
	// again after restart. Gated behind autoProbeCache: production turns this
	// on; the test harness leaves it off (see EnableBootCacheProbe).
	//
	// Triggered here (once h.connected is durably true), NOT from the hello
	// POST handler: the page always posts hello BEFORE opening this SSE
	// connection, so h.connected is still false at hello time — a probe
	// started from there would call h.Request and fail instantly on "page is
	// not connected", clearing busy and leaving the variant "idle" forever.
	if h.autoProbeCache {
		go h.startBootProbeBatchWhenReady(epoch)
	}

	defer func() {
		h.mu.Lock()
		current := h.sseGen == gen && h.connectedEpoch == epoch && h.engineEpoch.Load() == epoch
		if current {
			h.connected = false
			h.connectedEpoch = 0
		}
		h.mu.Unlock()
		if !current {
			// Superseded by a newer page: it owns the state now.
			return
		}
		h.failPendingEpoch(epoch, errHostedPageDisconnected)
		// The dead page's worker held the model; nothing is resident now.
		h.loadMu.Lock()
		if h.active != "" {
			if vs := h.vstate[h.active]; vs != nil && vs.State == "loaded" {
				vs.markDownloaded()
				h.active = ""
			}
		}
		h.loadMu.Unlock()
	}()

	requeue := func(cmd hostedCommand) {
		select {
		case h.commands <- cmd:
		default:
		}
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case cmd := <-commands:
			h.mu.Lock()
			current := h.sseGen == gen && h.connectedEpoch == epoch && h.engineEpoch.Load() == epoch
			h.mu.Unlock()
			if !current {
				// A newer page owns the stream; hand the command back.
				requeue(cmd)
				return
			}
			if cmd.Epoch != epoch {
				continue
			}
			payload, err := json.Marshal(cmd)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				requeue(cmd)
				return
			}
			flusher.Flush()
		}
	}
}

// demoteResident parks every loading/loaded variant at "downloaded" (the
// weights stay cached on disk) and frees the engine ownership — called when
// the engine page is replaced: a fresh page always means a fresh worker.
func (h *BuiltinHost) demoteResident() {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	for _, vs := range h.vstate {
		if vs.State == "loading" || vs.State == "loaded" {
			vs.markDownloaded()
		}
	}
	h.active = ""
}

func (h *BuiltinHost) handleResult(w http.ResponseWriter, r *http.Request) {
	if !h.checkBoot(w, r) {
		return
	}
	epoch := h.requestEpoch(r)
	var res hostedResult
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&res); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if res.Kind == "hello" {
		// A page boot's hello means a fresh worker with nothing resident:
		// whatever the previous page had loading/loaded is gone from the GPU
		// (the weights stay cached on disk). A reassert (SSE reopen from the
		// SAME live worker) only refreshes the epoch mark — the resident model
		// must survive it. A reassert that is somehow the epoch's first hello
		// still demotes: without a real boot hello the worker state is unknown.
		h.mu.Lock()
		if h.engineEpoch.Load() != epoch {
			h.mu.Unlock()
			http.Error(w, "stale engine page", http.StatusGone)
			return
		}
		first := h.helloEpoch != epoch
		h.helloEpoch = epoch
		h.mu.Unlock()
		if first || !res.Reassert {
			h.demoteResident()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(res.Message) > 0 {
		h.dispatchEngineMessage(res.Message, epoch)
	}
	w.WriteHeader(http.StatusNoContent)
}

// dispatchEngineMessage routes a verbatim worker message to the pending call.
func (h *BuiltinHost) dispatchEngineMessage(raw json.RawMessage, epoch uint64) {
	var msg struct {
		Type      string          `json:"type"`
		RequestID string          `json:"requestId"`
		Method    string          `json:"method"`
		OK        bool            `json:"ok"`
		Result    json.RawMessage `json:"result"`
		Error     *struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details,omitempty"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.RequestID == "" {
		return
	}
	outcome := hostedOutcome{result: msg.Result}
	if msg.Type == "response" && !msg.OK {
		engineErr := &hostedEngineError{Code: "ENGINE_ERROR", Message: "engine error"}
		if msg.Error != nil {
			engineErr.Code = boundHostedEngineText(msg.Error.Code, hostedEngineErrorCodeCap)
			engineErr.Message = boundHostedEngineText(msg.Error.Message, hostedEngineErrorMessageCap)
			if len(msg.Error.Details) <= hostedEngineErrorDetailsCap {
				engineErr.Details = append(json.RawMessage(nil), msg.Error.Details...)
			}
		}
		outcome.err = engineErr
	}
	h.mu.Lock()
	pending := h.pending[msg.RequestID]
	if pending != nil && pending.epoch != epoch {
		pending = nil
	}
	if msg.Type == "response" && pending != nil {
		delete(h.pending, msg.RequestID)
		// Snapshot ownership while relaying the rejection. A load response can
		// remove its pending entry before this caller wakes; reclassifying then
		// would treat that completed live load as a zombie and retry generation
		// on its newly loaded weights.
		if outcome.err != nil && strings.Contains(outcome.err.Error(), "ENGINE_BUSY") && h.liveBusyBlockersLocked(outcome.err.Error(), epoch) > 0 {
			outcome.err = &liveEngineBusyError{err: outcome.err}
		}
	}
	h.mu.Unlock()
	if pending == nil {
		return
	}
	switch msg.Type {
	case "event":
		if pending.onEvent != nil {
			var event map[string]interface{}
			if json.Unmarshal(raw, &event) == nil {
				pending.onEvent(event)
			}
		}
	case "response":
		select {
		case pending.resolve <- outcome:
		default:
		}
	}
}

func (h *BuiltinHost) failPending(err error) {
	h.mu.Lock()
	pendings := h.pending
	h.pending = map[string]*hostedPending{}
	h.mu.Unlock()
	for _, p := range pendings {
		select {
		case p.resolve <- hostedOutcome{err: err}:
		default:
		}
	}
}

func (h *BuiltinHost) failPendingEpoch(epoch uint64, err error) {
	h.mu.Lock()
	pendings := map[string]*hostedPending{}
	for id, pending := range h.pending {
		if pending.epoch == epoch {
			pendings[id] = pending
			delete(h.pending, id)
		}
	}
	h.mu.Unlock()
	for _, pending := range pendings {
		select {
		case pending.resolve <- hostedOutcome{err: err}:
		default:
		}
	}
}

// sendAbort never silently loses Stop just because the browser command queue
// is momentarily full. The common path stays non-blocking; the fallback waits
// in its own goroutine until the SSE consumer catches up.
func (h *BuiltinHost) sendAbort(targetRequestID, suffix string) {
	h.sendAbortEpoch(targetRequestID, suffix, h.engineEpoch.Load())
}

func (h *BuiltinHost) sendAbortEpoch(targetRequestID, suffix string, epoch uint64) {
	payload, _ := json.Marshal(map[string]interface{}{
		"type": "request", "requestId": targetRequestID + suffix,
		"method": "abort", "params": map[string]string{"targetRequestId": targetRequestID},
	})
	command := hostedCommand{Kind: "engine", Payload: payload, Epoch: epoch}
	select {
	case h.commands <- command:
	default:
		go func() {
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case h.commands <- command:
			case <-timer.C:
				log.Printf("builtin engine: timed out queueing abort for %s", targetRequestID)
			}
		}()
	}
}

// abortPending fails every in-flight engine request AND tells the worker to
// abort the operations behind them. Unload uses it so a running generation
// stops FIRST: the chat stream ends the moment the user confirms, and the
// worker stops burning GPU between chunks instead of finishing the reply.
func (h *BuiltinHost) abortPending(reason string) {
	h.mu.Lock()
	pendings := h.pending
	h.pending = map[string]*hostedPending{}
	h.mu.Unlock()
	for id, p := range pendings {
		h.sendAbortEpoch(id, "-abort", p.epoch)
		select {
		case p.resolve <- hostedOutcome{err: errors.New(reason)}:
		default:
		}
	}
	if len(pendings) > 0 {
		h.markSlotDirty()
	}
}

// markSlotDirty records that a generation on the resident slot was cancelled
// mid-flight. The native runtime does not always trim the aborted tail out of
// the slot's cache bookkeeping cleanly (observed live: the NEXT reply
// continued the dead reasoning mid-word with its think-tag framing broken),
// so the next generation resynchronizes with one full uncached prefill.
func (h *BuiltinHost) markSlotDirty() {
	h.mu.Lock()
	h.slotDirty = true
	h.mu.Unlock()
}

// consumeSlotDirty reports whether the next generation must skip the prompt
// cache, and re-arms caching for the generations after it.
func (h *BuiltinHost) consumeSlotDirty() bool {
	h.mu.Lock()
	dirty := h.slotDirty
	h.slotDirty = false
	h.mu.Unlock()
	return dirty
}

// tryReserveEngineReservation gives one seed block exclusive ownership of
// all engine operations. A flow already downloading/loading/unloading, a live
// RPC, or another reservation rejects immediately instead of becoming hidden
// benchmark queue time.
func (h *BuiltinHost) tryReserveEngineReservation() (*engineReservation, bool) {
	if !h.exclusiveAdmission.TryLock() {
		return nil, false
	}
	releaseOnFailure := true
	defer func() {
		if releaseOnFailure {
			h.exclusiveAdmission.Unlock()
		}
	}()

	q1 := h.variant("q1").ID
	h.loadMu.Lock()
	ready := h.active == q1 && h.vstate[q1] != nil && h.vstate[q1].State == "loaded" && !h.probeBlocked && len(h.probing) == 0 && len(h.unloading) == 0
	for _, busy := range h.busy {
		if busy {
			ready = false
			break
		}
	}
	h.loadMu.Unlock()
	if !ready {
		return nil, false
	}

	h.mu.Lock()
	epoch := h.engineEpoch.Load()
	if h.exclusiveReserved || h.restarting || !h.connected || h.connectedEpoch != epoch || h.helloEpoch != epoch || len(h.pending) != 0 {
		h.mu.Unlock()
		return nil, false
	}
	h.exclusiveOwnerSeq++
	h.exclusiveOwner = h.exclusiveOwnerSeq
	h.exclusiveReserved = true
	reservation := &engineReservation{
		host: h, owner: h.exclusiveOwner, epoch: epoch, connectionGen: h.sseGen,
	}
	h.mu.Unlock()
	releaseOnFailure = false
	return reservation, true
}

func (h *BuiltinHost) releaseEngineReservation(reservation *engineReservation) {
	if reservation == nil || reservation.host != h {
		return
	}
	h.mu.Lock()
	if h.exclusiveReserved && h.exclusiveOwner == reservation.owner {
		h.exclusiveReserved = false
		h.exclusiveOwner = 0
	}
	h.mu.Unlock()
	h.exclusiveAdmission.Unlock()
}

func (h *BuiltinHost) ownsEngineReservation(reservation *engineReservation) bool {
	if reservation == nil || reservation.host != h {
		return false
	}
	h.mu.Lock()
	owned := h.exclusiveReserved && h.exclusiveOwner == reservation.owner
	h.mu.Unlock()
	return owned
}

func (h *BuiltinHost) engineReservationValid(reservation *engineReservation) bool {
	if !h.ownsEngineReservation(reservation) {
		return false
	}
	h.mu.Lock()
	connected := h.engineEpoch.Load() == reservation.epoch && h.connected &&
		h.connectedEpoch == reservation.epoch && h.helloEpoch == reservation.epoch &&
		h.sseGen == reservation.connectionGen && !h.restarting
	h.mu.Unlock()
	if !connected {
		return false
	}
	q1 := h.variant("q1").ID
	h.loadMu.Lock()
	loaded := h.active == q1 && h.vstate[q1] != nil && h.vstate[q1].State == "loaded"
	h.loadMu.Unlock()
	return loaded
}

func (h *BuiltinHost) admitEngineOperation(reservation *engineReservation) (func(), error) {
	if reservation != nil {
		if !h.ownsEngineReservation(reservation) {
			return nil, ErrEngineReservationUnavailable
		}
		return func() {}, nil
	}
	if !h.exclusiveAdmission.TryRLock() {
		return nil, ErrEngineReservationBusy
	}
	return h.exclusiveAdmission.RUnlock, nil
}

// busyRequestIDRe extracts the request ids an ENGINE_BUSY error names as the
// operations still holding the worker.
var (
	busyRequestIDRe = regexp.MustCompile(`mdx-[0-9]+-[0-9]+`)
)

func boundHostedEngineText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	cut := runeBoundaryBefore(value, limit-3)
	return value[:cut] + "…"
}

func boundHostedFailureRequirement(value string) string {
	value = strings.TrimSpace(value)
	switch value {
	case "shader-f16",
		"maxBindGroups",
		"maxBindingsPerBindGroup",
		"maxBufferSize",
		"maxComputeInvocationsPerWorkgroup",
		"maxComputeWorkgroupSizeX",
		"maxComputeWorkgroupSizeY",
		"maxComputeWorkgroupSizeZ",
		"maxComputeWorkgroupStorageSize",
		"maxComputeWorkgroupsPerDimension",
		"maxDynamicStorageBuffersPerPipelineLayout",
		"maxStorageBufferBindingSize",
		"maxStorageBuffersPerShaderStage":
		return value
	default:
		return ""
	}
}

func hostedGateDetails(err error) (*hostedEngineError, hostedGateDecisionDetails, bool) {
	var engineErr *hostedEngineError
	if !errors.As(err, &engineErr) || engineErr == nil || len(engineErr.Details) == 0 {
		return engineErr, hostedGateDecisionDetails{}, false
	}
	var details hostedGateDecisionDetails
	if json.Unmarshal(engineErr.Details, &details) != nil || len(details.Rejections) == 0 || len(details.Rejections) > 16 {
		return engineErr, hostedGateDecisionDetails{}, false
	}
	return engineErr, details, true
}

func isHostedAdapterUnavailable(err error) bool {
	engineErr, details, ok := hostedGateDetails(err)
	return ok && engineErr.Code == "WEBGPU_ADAPTER_UNAVAILABLE" &&
		len(details.Rejections) == 1 &&
		details.Rejections[0].Code == "WEBGPU_ADAPTER_UNAVAILABLE" &&
		details.Adapter != nil && details.Adapter.Available != nil && !*details.Adapter.Available &&
		details.Adapter.UnavailableReason == "request-adapter-null" &&
		details.Adapter.Attempts == hostedAdapterNullAttempts &&
		details.Adapter.ElapsedMS >= 0 && details.Adapter.ElapsedMS <= 10_000
}

func hostedAdapterAcquisitionEvidence(err error) (attempts, elapsedMS int, ok bool) {
	_, details, ok := hostedGateDetails(err)
	if !ok || details.Adapter == nil {
		return 0, 0, false
	}
	attempts = details.Adapter.Attempts
	elapsedMS = details.Adapter.ElapsedMS
	if !validHostedAdapterAcquisitionEvidence(attempts, elapsedMS) {
		return 0, 0, false
	}
	return attempts, elapsedMS, true
}

func validHostedAdapterAcquisitionEvidence(attempts, elapsedMS int) bool {
	return attempts >= 0 && attempts <= 16 && elapsedMS >= 0 && elapsedMS <= 10_000
}

func allowlistedHostedFailureCode(code string) string {
	switch code {
	case "ENGINE_ERROR",
		"NATIVE_LOAD_TRAP",
		"WEBGPU_ATTENTION_UNSUPPORTED",
		"MODEL_NOT_CACHED",
		"CACHE_ONLY_LOAD_UNSUPPORTED",
		"WEBGPU_FEATURE_MISSING",
		"WEBGPU_DEVICE_LOST",
		"CACHE_UNREADABLE",
		"WEBGPU_ADAPTER_UNAVAILABLE",
		"WEBGPU_RUNTIME_UNAVAILABLE",
		"MODEL_GATE_REJECTED",
		"BACKEND_TRIPWIRE",
		"RUNTIME_POLICY_NOT_APPLIED",
		"WEBGPU_EXECUTION_MODE_UNVERIFIED",
		"WEBGPU_EXECUTION_MODE_MISMATCH",
		"SHARD_DOWNLOAD_FAILED",
		"SHARD_SIZE_MISMATCH",
		"SHARD_HASH_MISMATCH",
		"SHARD_LOAD_INCOMPLETE":
		return code
	default:
		return ""
	}
}

func isHostedPrecisionFallbackEligible(err error) bool {
	var engineErr *hostedEngineError
	if !errors.As(err, &engineErr) || engineErr == nil {
		return false
	}
	switch engineErr.Code {
	case "WEBGPU_FEATURE_MISSING",
		"NATIVE_LOAD_TRAP",
		"WEBGPU_DEVICE_LOST",
		"BACKEND_TRIPWIRE",
		"WEBGPU_EXECUTION_MODE_UNVERIFIED",
		"WEBGPU_EXECUTION_MODE_MISMATCH":
		return true
	default:
		return false
	}
}

// A native abort alone does not identify a hardware capability failure. Only
// the failed FP32 load's bounded, same-epoch report identifies this rejection.
// Preserve FP16 -> FP32 recovery, whose native attention paths can differ.
// Keep this narrow: q4_0 is the compact V-cache type requested by hosted loads.
func hostedAttentionUnsupported(err error, raw json.RawMessage) bool {
	var engineErr *hostedEngineError
	if !errors.As(err, &engineErr) || engineErr == nil || engineErr.Code != "NATIVE_LOAD_TRAP" {
		return false
	}
	details, ok := hostedNativeTrapFailureDetails(engineErr.Details)
	if !ok || *details.ExplicitOOM || details.Precision != "webgpu-f32" ||
		len(raw) == 0 || len(raw) > 1<<20 {
		return false
	}
	var report struct {
		FlashAttention      *bool    `json:"flashAttention"`
		CacheTypeV          string   `json:"cacheTypeV"`
		ExplicitOOM         *bool    `json:"explicitOom"`
		WebGPUExecutionMode string   `json:"webgpuExecutionMode"`
		DebugLines          []string `json:"debugLines"`
	}
	if json.Unmarshal(raw, &report) != nil || report.FlashAttention == nil || *report.FlashAttention ||
		report.CacheTypeV != "q4_0" || report.ExplicitOOM == nil || *report.ExplicitOOM ||
		report.WebGPUExecutionMode != details.Precision || len(report.DebugLines) > 256 {
		return false
	}
	unsupported, requiresFlash := false, false
	for _, line := range report.DebugLines {
		if len(line) > 4096 {
			return false
		}
		switch strings.TrimSpace(line) {
		case "resolve_fused_ops: Flash Attention not supported, set to disabled":
			unsupported = true
		case "llama_init_from_model: failed to initialize the context: quantized V cache was requested, but this requires Flash Attention":
			requiresFlash = true
		}
	}
	return unsupported && requiresFlash
}

func (h *BuiltinHost) refineNativeLoadFailure(ctx context.Context, epoch uint64, cause error) error {
	var engineErr *hostedEngineError
	if !errors.As(cause, &engineErr) || engineErr == nil || engineErr.Code != "NATIVE_LOAD_TRAP" {
		return cause
	}
	details, ok := hostedNativeTrapFailureDetails(engineErr.Details)
	if !ok || *details.ExplicitOOM || details.Precision != "webgpu-f32" {
		return cause
	}
	raw, err := h.requestForEpoch(ctx, epoch, "backendReport", map[string]interface{}{}, nil)
	if err != nil || ctx.Err() != nil || !h.epochCurrent(epoch) {
		return cause
	}
	if call, ok := engineReservationCall(ctx); ok && call.reservation != nil && !h.ownsEngineReservation(call.reservation) {
		return cause
	}
	if !hostedAttentionUnsupported(cause, raw) {
		return cause
	}
	return &hostedEngineError{
		Code:    "WEBGPU_ATTENTION_UNSUPPORTED",
		Message: "This WebGPU device cannot initialize the Flash Attention required by the model's compact Q4 V cache in FP32. Retrying the same compact-cache configuration was stopped.",
	}
}

func allowlistedHostedModelID(modelID string) string {
	switch modelID {
	case "27b", "27b_v2_pq2", "27b_v25_pq2", "27b_v25_ptq1":
		return modelID
	default:
		return ""
	}
}

func allowlistedHostedFailureStage(stage string) string {
	switch stage {
	case "metadata", "tensors", "unknown":
		return stage
	default:
		return ""
	}
}

func allowlistedHostedDeviceStage(stage string) string {
	switch stage {
	case "load", "generate", "score-sequence", "backend-report":
		return stage
	default:
		return ""
	}
}

func isHostedSafeInteger(value int64) bool {
	const maxJavaScriptSafeInteger = int64(1<<53 - 1)
	return value >= -maxJavaScriptSafeInteger && value <= maxJavaScriptSafeInteger
}

func isHostedSafeShardPath(value string) bool {
	if value == "" || len(value) > 160 || strings.HasPrefix(value, "/") ||
		strings.ContainsAny(value, "\\\x00\r\n:?#") || path.Clean(value) != value ||
		!strings.HasSuffix(strings.ToLower(value), ".gguf") {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || strings.ContainsRune("._-/", r) {
			continue
		}
		return false
	}
	return true
}

func hostedNativeTrapFailureDetails(raw json.RawMessage) (*BuiltinFailureDetails, bool) {
	var details hostedNativeLoadTrapDetails
	if len(raw) == 0 || json.Unmarshal(raw, &details) != nil ||
		details.Kind != "native-load-trap" || details.ExplicitOOM == nil {
		return nil, false
	}
	stage := allowlistedHostedFailureStage(details.Stage)
	if stage == "" {
		return nil, false
	}
	switch details.Trap {
	case "memory-out-of-bounds", "unreachable", "runtime-trap":
	default:
		return nil, false
	}
	switch details.Precision {
	case "webgpu-f16", "webgpu-f32", "unknown":
	default:
		return nil, false
	}
	switch details.Cache {
	case "verified", "unknown":
	default:
		return nil, false
	}
	switch details.Evidence {
	case "explicit-oom-marker":
		if !*details.ExplicitOOM {
			return nil, false
		}
	case "native-abort", "wasm-trap":
		if *details.ExplicitOOM {
			return nil, false
		}
	default:
		return nil, false
	}
	if details.AllocatedBufferBytes != nil &&
		(*details.AllocatedBufferBytes < 0 || !isHostedSafeInteger(*details.AllocatedBufferBytes)) {
		return nil, false
	}
	return &BuiltinFailureDetails{
		Kind:                 details.Kind,
		Stage:                stage,
		Trap:                 details.Trap,
		Precision:            details.Precision,
		Cache:                details.Cache,
		AllocatedBufferBytes: details.AllocatedBufferBytes,
		ExplicitOOM:          details.ExplicitOOM,
		Evidence:             details.Evidence,
	}, true
}

func hostedCacheFailureDetails(raw json.RawMessage) (*BuiltinFailureDetails, bool) {
	var details hostedCacheUnreadableDetails
	if len(raw) == 0 || json.Unmarshal(raw, &details) != nil ||
		details.Kind != "cache-unreadable" || details.Truncated == nil ||
		details.ShardCount <= 0 || details.ShardCount > 128 || len(details.Shards) > 16 {
		return nil, false
	}
	modelID := allowlistedHostedModelID(details.ModelID)
	if modelID == "" {
		return nil, false
	}
	seen := make(map[int]struct{}, len(details.Shards))
	shards := make([]BuiltinFailureShard, 0, len(details.Shards))
	for _, shard := range details.Shards {
		if shard.Index < 0 || shard.Index >= details.ShardCount ||
			!isHostedSafeShardPath(shard.Path) {
			return nil, false
		}
		if _, duplicate := seen[shard.Index]; duplicate {
			return nil, false
		}
		seen[shard.Index] = struct{}{}
		shards = append(shards, BuiltinFailureShard{Index: shard.Index, Path: shard.Path})
	}
	shardCount, truncated := details.ShardCount, *details.Truncated
	return &BuiltinFailureDetails{
		Kind:       details.Kind,
		ModelID:    modelID,
		ShardCount: &shardCount,
		Shards:     shards,
		Truncated:  &truncated,
	}, true
}

func hostedDeviceFailureDetails(raw json.RawMessage) (*BuiltinFailureDetails, bool) {
	var details hostedDeviceLostDetails
	if len(raw) == 0 || json.Unmarshal(raw, &details) != nil ||
		details.Recoverable == nil || !*details.Recoverable ||
		details.NextAction != "reload-model" || details.CPUFallbackAvailable == nil {
		return nil, false
	}
	stage := allowlistedHostedDeviceStage(details.Stage)
	modelID := allowlistedHostedModelID(details.ModelID)
	if stage == "" || modelID == "" ||
		(details.Signal.Reason != nil && !isHostedSafeInteger(*details.Signal.Reason)) {
		return nil, false
	}
	recoverable, cpuFallback := *details.Recoverable, *details.CPUFallbackAvailable
	return &BuiltinFailureDetails{
		Kind:                 "webgpu-device-lost",
		Stage:                stage,
		ModelID:              modelID,
		Recoverable:          &recoverable,
		NextAction:           details.NextAction,
		CPUFallbackAvailable: &cpuFallback,
		DeviceReason:         details.Signal.Reason,
	}, true
}

func classifyHostedLoadFailure(err error) hostedLoadFailure {
	failure := hostedLoadFailure{Category: "load_failed"}
	var exited *engineProcessExitError
	if errors.As(err, &exited) {
		failure.Category = "engine_process_exited"
		return failure
	}
	engineErr, details, hasDetails := hostedGateDetails(err)
	if engineErr == nil {
		return failure
	}
	failure.Code = allowlistedHostedFailureCode(engineErr.Code)
	switch engineErr.Code {
	case "WEBGPU_ATTENTION_UNSUPPORTED":
		failure.Category = "webgpu_attention_unsupported"
		return failure
	case "NATIVE_LOAD_TRAP":
		failure.Category = "native_load_trap"
		if safe, ok := hostedNativeTrapFailureDetails(engineErr.Details); ok {
			failure.Details = safe
			if safe.ExplicitOOM != nil && *safe.ExplicitOOM {
				failure.Category = "native_out_of_memory"
			}
		}
		return failure
	case "WEBGPU_DEVICE_LOST":
		failure.Category = "webgpu_device_lost"
		failure.Details, _ = hostedDeviceFailureDetails(engineErr.Details)
		return failure
	case "CACHE_UNREADABLE":
		failure.Category = "cache_unreadable"
		failure.Details, _ = hostedCacheFailureDetails(engineErr.Details)
		return failure
	case "MODEL_NOT_CACHED":
		failure.Category = "model_not_cached"
		return failure
	case "SHARD_DOWNLOAD_FAILED":
		if isHostedStorageExhaustedMessage(engineErr.Message) {
			failure.Category = "storage_insufficient"
			return failure
		}
		if isHostedDownloadNetworkMessage(engineErr.Message) {
			failure.Category = "download_network"
			return failure
		}
		return failure
	}
	if isHostedAdapterUnavailable(err) {
		failure.Category = "webgpu_adapter_unavailable"
		return failure
	}
	if engineErr.Code == "WEBGPU_RUNTIME_UNAVAILABLE" {
		failure.Category = "webgpu_runtime_unsupported"
		return failure
	}
	if engineErr.Code != "MODEL_GATE_REJECTED" || !hasDetails {
		return failure
	}
	for _, rejection := range details.Rejections {
		requirement := boundHostedFailureRequirement(rejection.Requirement)
		switch rejection.Code {
		case "WEBGPU_API_MISSING":
			failure.Category = "webgpu_api_missing"
			return failure
		case "WEBGPU_RUNTIME_UNSUPPORTED":
			failure.Category = "webgpu_runtime_unsupported"
			return failure
		case "WEBGPU_FEATURE_MISSING":
			failure.Category, failure.Requirement = "webgpu_feature_missing", requirement
			return failure
		case "WEBGPU_LIMIT_MISSING", "WEBGPU_LIMIT_INSUFFICIENT":
			failure.Category, failure.Requirement = "webgpu_limit_insufficient", requirement
			return failure
		case "BROWSER_STORAGE_INSUFFICIENT":
			failure.Category = "storage_insufficient"
			return failure
		}
	}
	failure.Category = "model_gate_rejected"
	return failure
}

func hostedLoadFailureInfo(err error) (category, requirement string) {
	failure := classifyHostedLoadFailure(err)
	return failure.Category, failure.Requirement
}

func isHostedStorageExhaustedMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, needle := range []string{
		"no space available",
		"no space left on device",
		"not enough space",
		"quotaexceeded",
		"quota exceeded",
		"enospc",
		"disk full",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHostedDownloadNetworkMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, needle := range []string{
		"failed to fetch",
		"networkerror",
		"network error",
		"err_internet_disconnected",
		"err_network",
		"err_name_not_resolved",
		"err_connection_",
		"err_timed_out",
		"load failed",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// requestRetryBusy is Request for mutable operations: the worker serializes
// them, and short ENGINE_BUSY windows are normal right after a Stop (the
// aborted generation is settling its current native poll) or an unload.
// Instead of surfacing a scary transient error, wait a beat and retry until
// the window passes.
// Self-heal: a busy error naming an operation NOBODY awaits anymore is a
// zombie — its abort got lost or its wllama promise wedged mid-poll — so it
// gets re-aborted directly; otherwise the worker would stay busy forever.
func (h *BuiltinHost) requestRetryBusy(ctx context.Context, patience time.Duration, method string, params map[string]interface{}, onEvent func(map[string]interface{})) (json.RawMessage, error) {
	return h.requestRetryBusyForEpoch(ctx, patience, h.engineEpoch.Load(), method, params, onEvent)
}

func (h *BuiltinHost) clockNow() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *BuiltinHost) requestRetryBusyForEpoch(ctx context.Context, patience time.Duration, epoch uint64, method string, params map[string]interface{}, onEvent func(map[string]interface{})) (json.RawMessage, error) {
	return h.requestRetryBusyGuarded(ctx, patience, epoch, method, params, onEvent, busyRetryGuard{})
}

// busyRetryGuard narrows the busy retry for an operation that must not
// simply try again later: a hosted generate may only ride out a cancelled
// operation that is still settling, never a live one.
type busyRetryGuard struct {
	// failOnLive ends the loop at once, with a liveEngineBusyError, when the
	// ENGINE_BUSY names an operation a live caller still awaits.
	failOnLive bool
	// requalify runs before every retry; a non-nil error ends the loop with it
	// instead of re-dispatching into state the retry no longer matches.
	requalify func() error
}

// liveEngineBusyError is an ENGINE_BUSY bounce off an operation a live caller
// still awaited when it happened. It is classified at that moment: the blocker
// may have finished by the time the caller reports the failure.
type liveEngineBusyError struct{ err error }

func (e *liveEngineBusyError) Error() string { return e.err.Error() }
func (e *liveEngineBusyError) Unwrap() error { return e.err }

func (h *BuiltinHost) requestRetryBusyGuarded(ctx context.Context, patience time.Duration, epoch uint64, method string, params map[string]interface{}, onEvent func(map[string]interface{}), guard busyRetryGuard) (json.RawMessage, error) {
	deadline := h.clockNow().Add(patience)
	healed := map[string]bool{}
	for {
		raw, err := h.requestForEpoch(ctx, epoch, method, params, onEvent)
		if err == nil || isDispatchRecordError(err) || !strings.Contains(err.Error(), "ENGINE_BUSY") {
			return raw, err
		}
		var live *liveEngineBusyError
		if guard.failOnLive && errors.As(err, &live) {
			return raw, err
		}
		if h.clockNow().After(deadline) {
			return raw, err
		}
		for _, id := range busyRequestIDRe.FindAllString(err.Error(), -1) {
			if healed[id] || h.hasPending(id) {
				continue
			}
			healed[id] = true
			h.sendAbortEpoch(id, "-abort-heal", epoch)
			log.Printf("builtin engine: re-aborting zombie operation %s blocking %s", id, method)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		if guard.requalify != nil {
			if err := guard.requalify(); err != nil {
				return nil, err
			}
		}
	}
}

// hasPending reports whether some caller still awaits the given request id.
func (h *BuiltinHost) hasPending(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.pending[id]
	return ok
}

// liveBusyBlockersLocked counts the request ids an ENGINE_BUSY error names that are
// still awaited by a live caller. ENGINE_BUSY has two very different causes on
// a single-slot engine: a cancelled operation that has not settled yet
// (seconds), or a live exclusive operation. Hosted generations never collide
// with each other (they queue in generationGate), so for a generate the live
// case is a model load that took the worker. Only the first is worth "try
// again in a moment"; a generate fails fast on the second (busyRetryGuard).
// The caller holds h.mu at response relay, before either caller can settle.
func (h *BuiltinHost) liveBusyBlockersLocked(errText string, epoch uint64) int {
	ids := busyRequestIDRe.FindAllString(errText, -1)
	if len(ids) == 0 {
		return 0
	}
	live := 0
	for _, id := range ids {
		if pending := h.pending[id]; pending != nil && pending.epoch == epoch {
			live++
		}
	}
	return live
}

// Request sends one engine-protocol request through the page and awaits the
// worker response; events stream through onEvent as they arrive.
func (h *BuiltinHost) Request(ctx context.Context, method string, params interface{}, onEvent func(map[string]interface{})) (json.RawMessage, error) {
	return h.requestForEpoch(ctx, h.engineEpoch.Load(), method, params, onEvent)
}

func (h *BuiltinHost) requestForEpoch(ctx context.Context, epoch uint64, method string, params interface{}, onEvent func(map[string]interface{})) (json.RawMessage, error) {
	var reservation *engineReservation
	if debugCall, ok := engineReservationCall(ctx); ok {
		reservation = debugCall.reservation
	}
	releaseAdmission, admissionErr := h.admitEngineOperation(reservation)
	if admissionErr != nil {
		return nil, admissionErr
	}
	defer releaseAdmission()
	if err := ctx.Err(); err != nil {
		// The caller already left (Stop): never hand the worker an operation
		// nobody will read, which would only have to be aborted again.
		return nil, err
	}

	h.mu.Lock()
	if h.engineEpoch.Load() != epoch || h.restarting || !h.connected || h.connectedEpoch != epoch || h.helloEpoch != epoch {
		h.mu.Unlock()
		return nil, errHostedPageNotConnected
	}
	h.seq++
	requestID := fmt.Sprintf("mdx-%d-%d", time.Now().UnixNano(), h.seq)
	pending := &hostedPending{resolve: make(chan hostedOutcome, 1), onEvent: onEvent, epoch: epoch}
	h.pending[requestID] = pending
	h.mu.Unlock()

	payload, err := json.Marshal(map[string]interface{}{
		"type":      "request",
		"requestId": requestID,
		"method":    method,
		"params":    params,
	})
	if err == nil {
		err = recordNativeDispatch(ctx, payload)
	}
	if err == nil {
		select {
		case h.commands <- hostedCommand{Kind: "engine", Payload: payload, Epoch: epoch}:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		h.mu.Lock()
		delete(h.pending, requestID)
		h.mu.Unlock()
		return nil, err
	}

	select {
	case out := <-pending.resolve:
		return out.result, out.err
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, requestID)
		h.mu.Unlock()
		h.sendAbortEpoch(requestID, "-abort", epoch)
		return nil, ctx.Err()
	}
}

// StartVariant drives one variant toward "loaded": a cache-only download
// first (several variants may download in parallel), then the exclusive
// engine load once no other variant holds it. Duplicate calls are no-ops
// while a flow is active.
func (h *BuiltinHost) StartVariant(variantID string) error {
	release, err := h.admitEngineOperation(nil)
	if err != nil {
		return err
	}
	defer release()
	h.startVariantForEpoch(variantID, h.engineEpoch.Load())
	return nil
}

func (h *BuiltinHost) startVariantForEpoch(variantID string, epoch uint64, reservation ...*engineReservation) {
	h.startVariantForEpochMode(variantID, epoch, false, reservation...)
}

// StartCachedVariant admits an automatic activation only when its exact
// hosted variant can be driven through the worker's cache-only contract.
// Pending means the caller should retry: this method deliberately does not
// queue behind reservations, adapter recovery, probes, or unloads. The one
// exception is a blocked boot probe, where accepting the request owns the
// bounded worker replacement needed to make any later cache read safe.
func (h *BuiltinHost) StartCachedVariant(variantID string) (BuiltinCachedLoadAdmission, error) {
	variantID, ok := h.ResolveExplicitVariantID(variantID)
	if !ok {
		return BuiltinCachedLoadPending, fmt.Errorf("unknown built-in variant %q", variantID)
	}
	if h.PageConnected() && h.VariantLoaded(variantID) {
		return BuiltinCachedLoadLoaded, nil
	}
	if !h.PageConnected() {
		return BuiltinCachedLoadPending, nil
	}
	release, err := h.admitEngineOperation(nil)
	if err != nil {
		return BuiltinCachedLoadPending, err
	}
	defer release()
	return h.startVariantForEpochMode(variantID, h.engineEpoch.Load(), true), nil
}

// MarkCachedVariantPending replaces stale terminal UI state with the owned,
// bounded intent represented by an HTTP pending response. It does not touch a
// real flow already using the variant.
func (h *BuiltinHost) MarkCachedVariantPending(variantID string) {
	variantID, ok := h.ResolveExplicitVariantID(variantID)
	if !ok {
		return
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	vs := h.vstate[variantID]
	if vs == nil || h.busy[variantID] || vs.State == "loaded" || vs.State == "downloading" || h.active == variantID {
		return
	}
	vs.State = "loading"
	vs.Progress = 0
	vs.clearFailure()
	h.setRecoveryLocked(vs, "load", "running", 1, 0)
}

// StartCachedVariantWhenConnected owns one bounded pending admission returned
// by the HTTP endpoint. It waits through engine boot and short probe/unload or
// recovery holds, but it cannot bypass an engine reservation. A timeout only
// marks an otherwise-idle intent as failed; it never overwrites an explicit
// download or another active flow.
func (h *BuiltinHost) StartCachedVariantWhenConnected(variantID string, timeout time.Duration) {
	stopGen := h.stopGen.Load()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.stopGen.Load() != stopGen {
			return
		}
		status, err := h.StartCachedVariant(variantID)
		if err != nil {
			if h.stopGen.Load() != stopGen {
				return
			}
			if errors.Is(err, ErrEngineReservationBusy) || errors.Is(err, ErrEngineReservationUnavailable) {
				time.Sleep(200 * time.Millisecond)
				continue
			}
			h.setVariantError(variantID, err, h.engineEpoch.Load())
			return
		}
		if status == BuiltinCachedLoadAccepted || status == BuiltinCachedLoadLoaded {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	if h.stopGen.Load() != stopGen {
		return
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	variantID = h.variant(variantID).ID
	if vs := h.vstate[variantID]; vs != nil && !h.busy[variantID] && vs.State != "loaded" && vs.State != "downloading" && h.active != variantID {
		vs.State = "error"
		vs.Error = fmt.Sprintf("engine did not admit cached model load within %s", timeout)
		vs.FailureCategory = "load_failed"
		h.setRecoveryLocked(vs, "load", "failed", 1, 0)
	}
}

func (h *BuiltinHost) startVariantForEpochMode(variantID string, epoch uint64, cacheOnly bool, reservation ...*engineReservation) BuiltinCachedLoadAdmission {
	var pinned *engineReservation
	if len(reservation) > 0 {
		pinned = reservation[0]
	}
	v := h.variant(variantID)
	h.loadMu.Lock()
	vs := h.vstate[v.ID]
	if !h.epochCurrent(epoch) || h.probeEpoch != epoch {
		h.loadMu.Unlock()
		if !cacheOnly {
			go h.retryStartVariantWhenFreeEpoch(v.ID, epoch, nil)
		}
		return BuiltinCachedLoadPending
	}
	if h.adapterRecovery != nil {
		h.loadMu.Unlock()
		return BuiltinCachedLoadPending
	}
	if vs.State == "loaded" && h.active == v.ID {
		h.loadMu.Unlock()
		return BuiltinCachedLoadLoaded
	}
	if h.busy[v.ID] || vs.State == "downloading" || (vs.State == "loading" && h.active == v.ID) {
		h.loadMu.Unlock()
		return BuiltinCachedLoadPending
	}
	if h.probeBlocked {
		launch := h.queueBlockedProbeStartLocked(v.ID, epoch, pinned, cacheOnly)
		h.loadMu.Unlock()
		if launch {
			go h.recoverBlockedProbeAndStart(epoch, pinned)
		}
		return BuiltinCachedLoadAccepted
	}
	if len(h.probing) > 0 || len(h.unloading) > 0 {
		// The variant is temporarily held: the boot-time cache probe is
		// still checking it, or an unload RPC is draining in the worker.
		// The worker serializes unload against EVERYTHING (any request gets
		// ENGINE_BUSY meanwhile), so ANY variant's unload holds every
		// download/load — unloading Q1 before starting Bonsai 2 must not bounce
		// Bonsai 2's start into an error. Callers fire exactly once and never
		// retry — silently no-op-ing here would drop the user's click on
		// the floor. Wait the hold out and retry once.
		h.loadMu.Unlock()
		if !cacheOnly {
			go h.retryStartVariantWhenFreeEpoch(v.ID, epoch, nil)
		}
		return BuiltinCachedLoadPending
	}
	h.busy[v.ID] = true
	// Keyed on the sticky Downloaded fact, not on State: retrying after a
	// failed load must go straight to the load step instead of re-running a
	// multi-gigabyte download whose shards are already cached on disk.
	needDownload := !vs.Downloaded && !cacheOnly
	vs.clearFailure()
	h.setRecoveryLocked(vs, "load", "running", 1, 0)
	if needDownload {
		vs.State = "downloading"
		vs.Progress = 0
		vs.LoadedBytes = 0
		vs.TotalBytes = v.Bytes
		vs.Repairing = false
		vs.RepairReason = ""
		vs.RepairShardNumber = 0
		vs.RepairShardCount = 0
		vs.RepairReason = ""
		vs.RepairShardNumber = 0
		vs.RepairShardCount = 0
	} else if cacheOnly {
		// Do not trust the sticky Downloaded bit. The worker will re-open and
		// verify every shard under cacheOnly before native loading begins.
		vs.State = "loading"
		vs.Progress = 0
		vs.LoadedBytes = 0
		vs.TotalBytes = v.Bytes
	}
	h.loadMu.Unlock()
	go h.runVariantFlow(v, needDownload, cacheOnly, epoch, pinned)
	return BuiltinCachedLoadAccepted
}

// retryStartVariantWhenFree waits out whatever temporarily holds the engine —
// the variant's boot cache probe, ANY draining unload RPC, or the page
// teardown a forced unload triggers — then re-issues StartVariant so it sees
// the freshly-settled state: a cache hit goes straight to the load step, a
// genuine miss starts a real download, a finished unload loads again.
func (h *BuiltinHost) retryStartVariantWhenFree(variantID string, reservation ...*engineReservation) {
	var pinned *engineReservation
	if len(reservation) > 0 {
		pinned = reservation[0]
	}
	h.retryStartVariantWhenFreeEpoch(variantID, h.engineEpoch.Load(), pinned)
}

func (h *BuiltinHost) retryStartVariantWhenFreeEpoch(variantID string, epoch uint64, reservation *engineReservation) {
	deadline := time.Now().Add(8 * time.Minute) // beyond both sequential cache probes
	for time.Now().Before(deadline) {
		if !h.epochCurrent(epoch) {
			return
		}
		h.loadMu.Lock()
		if h.probeEpoch == epoch && h.probeBlocked {
			launch := h.queueBlockedProbeStartLocked(variantID, epoch, reservation, false)
			h.loadMu.Unlock()
			if launch {
				go h.recoverBlockedProbeAndStart(epoch, reservation)
			}
			return
		}
		held := len(h.probing) > 0 || len(h.unloading) > 0
		h.loadMu.Unlock()
		if !held && h.PageConnected() {
			release, err := h.admitEngineOperation(reservation)
			if err != nil {
				return
			}
			h.startVariantForEpoch(variantID, epoch, reservation)
			release()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	h.setVariantError(variantID, fmt.Errorf("Timed out waiting for the engine to free up"), epoch)
}

// queueBlockedProbeStartLocked records one user intent against a worker whose
// boot cache probe did not settle.  The caller holds loadMu.  Exactly one
// recovery goroutine owns a blocked epoch; additional clicks are coalesced and
// replayed against the replacement epoch instead of starting another restart.
func (h *BuiltinHost) queueBlockedProbeStartLocked(variantID string, epoch uint64, reservation *engineReservation, cacheOnly bool) bool {
	if h.probeEpoch != epoch || !h.probeBlocked {
		return false
	}
	if h.probeRecoveryEpoch != epoch {
		h.probeRecoveryEpoch = epoch
		h.probeRecoveryStarts = map[string]hostedVariantStart{}
		h.probeRecoveryRunning = false
	}
	if existing, queued := h.probeRecoveryStarts[variantID]; !queued {
		h.probeRecoveryStarts[variantID] = hostedVariantStart{reservation: reservation, cacheOnly: cacheOnly}
	} else if !cacheOnly && existing.cacheOnly {
		// A later explicit /download is independent user authority to fetch the
		// same variant. It may upgrade a coalesced automatic cache-only intent;
		// the reverse ordering never changes an already-authorized download.
		existing.cacheOnly = false
		h.probeRecoveryStarts[variantID] = existing
	}
	if h.probeRecoveryRunning {
		return false
	}
	h.probeRecoveryRunning = true
	// normalizeEngineState consumes this after incrementing the epoch.  The
	// replacement worker must serve the queued real flow directly; otherwise
	// its fresh per-variant boot probes would put the click behind another multi-minute
	// barrier immediately after recovery.
	h.probeSuppressNext = true
	return true
}

func (h *BuiltinHost) recoverBlockedProbeAndStart(epoch uint64, reservation *engineReservation) {
	_, restartErr := h.restartEngineWindowForEpochOwned(epoch, reservation)
	current := h.engineEpoch.Load()
	ready := current != epoch && h.readyForEpoch(current)

	h.loadMu.Lock()
	if h.probeRecoveryEpoch != epoch {
		h.loadMu.Unlock()
		return
	}
	starts := h.probeRecoveryStarts
	h.probeRecoveryStarts = nil
	h.probeRecoveryRunning = false
	h.probeRecoveryEpoch = 0
	if !ready {
		// If normalizeEngineState never consumed the suppression request, do not
		// let it leak into an unrelated future restart.  An old ambiguous worker
		// remains blocked, so the next click can safely retry the clean restart.
		h.probeSuppressNext = false
	}
	if !ready {
		message := "failed to replace the built-in engine after an interrupted cache probe"
		if restartErr != nil {
			message += ": " + restartErr.Error()
		}
		for variantID := range starts {
			if state := h.vstate[variantID]; state != nil {
				state.State = "error"
				state.Error = message
			}
		}
		h.loadMu.Unlock()
		return
	}
	h.loadMu.Unlock()

	for variantID, start := range starts {
		h.startVariantForEpochMode(variantID, current, start.cacheOnly, start.reservation)
	}
}

// applyProgress folds an engine progress event into a variant's state.
func (h *BuiltinHost) applyProgress(variantID string, event map[string]interface{}, epoch uint64) {
	if event["event"] != "progress" {
		return
	}
	if !h.epochCurrent(epoch) {
		return
	}
	phase, _ := event["phase"].(string)
	if phase == "manifest" {
		return
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if h.probeEpoch != epoch {
		return
	}
	vs := h.vstate[variantID]
	if vs == nil {
		return
	}
	wasRepairing := vs.Repairing
	repairing, _ := event["repairing"].(bool)
	vs.Repairing = repairing
	if repairing {
		reason, _ := event["repairReason"].(string)
		index, indexOK := event["repairShardIndex"].(float64)
		count, countOK := event["repairShardCount"].(float64)
		if reason == "hash_mismatch" || reason == "size_mismatch" {
			vs.RepairReason = reason
		}
		if indexOK && countOK && index >= 0 && count > 0 && index < count && count <= 128 {
			vs.RepairShardNumber = int(index) + 1
			vs.RepairShardCount = int(count)
		}
		if !wasRepairing {
			vs.RepairRevision = h.nextRecoveryRevisionLocked()
		}
	} else {
		vs.RepairReason = ""
		vs.RepairShardNumber = 0
		vs.RepairShardCount = 0
	}
	if repairing {
		reason, _ := event["repairReason"].(string)
		index, indexOK := event["repairShardIndex"].(float64)
		count, countOK := event["repairShardCount"].(float64)
		if reason == "hash_mismatch" || reason == "size_mismatch" {
			vs.RepairReason = reason
		}
		if indexOK && countOK && index >= 0 && count > 0 && index < count && count <= 128 {
			vs.RepairShardNumber = int(index) + 1
			vs.RepairShardCount = int(count)
		}
		if !wasRepairing {
			vs.RepairRevision = h.nextRecoveryRevisionLocked()
		}
	} else {
		vs.RepairReason = ""
		vs.RepairShardNumber = 0
		vs.RepairShardCount = 0
	}
	if vs.State == "loading" {
		// Activation is ONE monotonic bar: the engine first re-verifies the
		// cached shards (a bytes ramp), then uploads to the GPU (a stage
		// ramp) — raw, each runs 0→1, which used to render as two separate
		// fills. Fold them: verify climbs to 0.35, the GPU stage covers the
		// rest, and the max() guard keeps the bar from ever stepping back.
		p := vs.Progress
		if phase == "load" {
			if sp, ok := event["stageProgress"].(float64); ok {
				p = 0.35 + 0.65*sp
			}
		} else {
			if b, ok := event["loadedBytes"].(float64); ok {
				vs.LoadedBytes = int64(b)
			}
			if t, ok := event["totalBytes"].(float64); ok && t > 0 {
				vs.TotalBytes = int64(t)
				p = 0.35 * float64(vs.LoadedBytes) / t
			}
			// During re-verification the engine reports a shard's full size in
			// loadedBytes as soon as its hash starts; the verified fraction is
			// stageProgress. A single-file model (Bonsai 2, 7.2 GB) otherwise
			// jumps to 35% and sits there for the whole SHA-256 pass.
			if sp, ok := event["stageProgress"].(float64); ok && phase == "verify" && sp >= 0 && sp <= 1 {
				p = 0.35 * sp
			}
		}
		if p > vs.Progress {
			vs.Progress = p
		}
		return
	}
	if phase == "load" {
		if p, ok := event["stageProgress"].(float64); ok {
			vs.Progress = p
		}
		return
	}
	loadedField, totalField := "loadedBytes", "totalBytes"
	if repairing {
		loadedField, totalField = "repairLoadedBytes", "repairTotalBytes"
	}
	if b, ok := event[loadedField].(float64); ok {
		vs.LoadedBytes = int64(b)
	}
	if t, ok := event[totalField].(float64); ok && t > 0 {
		vs.TotalBytes = int64(t)
		vs.Progress = float64(vs.LoadedBytes) / t
	}
}

// probeVariantCache checks whether a freshly connected engine already has v's
// shards cached from an earlier run, without downloading anything: passing
// cacheOnly means a cache miss returns fromCache:false instead of falling
// through to a real fetch, since this runs automatically for every variant on
// every page connect — a normal download must never start on its own just
// because the user never touched that variant.
func (h *BuiltinHost) startBootProbeBatchWhenReady(epoch uint64) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if !h.epochCurrent(epoch) {
			return
		}
		if h.readyForEpoch(epoch) {
			h.startBootProbeBatch(epoch)
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Readiness never arrived, so no batch will run and nothing would ever
	// consume the probing markers the barrier set. Left in place they render a
	// permanent "Probing" status and hold every user start behind the
	// wait-for-free timeout. Release them: the variants return to their
	// pre-probe state and the next SSE connect re-arms the barrier.
	h.loadMu.Lock()
	if h.epochCurrent(epoch) && h.probeEpoch == epoch && !h.probeRunning && !h.probeBlocked && len(h.probing) > 0 {
		h.probing = map[string]bool{}
		log.Printf("builtin engine boot cache probe: page never became ready within 30s (epoch %d) — releasing probe markers", epoch)
	}
	h.loadMu.Unlock()
}

func (h *BuiltinHost) prepareBootProbeBarrier(epoch uint64) {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if !h.epochCurrent(epoch) {
		return
	}
	if h.probeEpoch != epoch {
		h.probeEpoch = epoch
		h.probeFinished = map[string]bool{}
		h.probeRunning = false
		h.probeBlocked = false
		h.probing = map[string]bool{}
	}
	if h.probeBlocked {
		// A reconnect can reuse the same worker/epoch after an SSE drop.  Do not
		// turn unfinished variants back into probing markers: only a clean epoch
		// transition makes an ambiguous cache read safe to retry or bypass.
		h.probing = map[string]bool{}
		return
	}
	for _, variant := range h.variants {
		if !h.probeFinished[variant.ID] {
			h.probing[variant.ID] = true
		}
	}
}

func (h *BuiltinHost) startBootProbeBatch(epoch uint64) {
	h.loadMu.Lock()
	if !h.epochCurrent(epoch) {
		h.loadMu.Unlock()
		return
	}
	if h.probeEpoch != epoch {
		h.probeEpoch = epoch
		h.probeFinished = map[string]bool{}
		h.probeRunning = false
		h.probeBlocked = false
		h.probing = map[string]bool{}
	}
	if h.probeBlocked {
		h.probing = map[string]bool{}
		h.loadMu.Unlock()
		return
	}
	if h.probeRunning {
		h.loadMu.Unlock()
		return
	}
	pending := make([]hostedVariant, 0, len(h.variants))
	for _, variant := range h.variants {
		if !h.probeFinished[variant.ID] {
			pending = append(pending, variant)
			h.probing[variant.ID] = true
		}
	}
	if len(pending) == 0 {
		h.loadMu.Unlock()
		return
	}
	h.probeRunning = true
	h.loadMu.Unlock()

	go func() {
		defer func() {
			h.loadMu.Lock()
			if h.probeEpoch == epoch {
				h.probeRunning = false
			}
			h.loadMu.Unlock()
		}()
		for _, variant := range pending {
			if !h.epochCurrent(epoch) {
				return
			}
			settled := h.probeVariantCache(variant, epoch)
			h.loadMu.Lock()
			if h.probeEpoch == epoch {
				if !settled {
					h.probeBlocked = true
					// The per-variant markers describe awaited probes, not worker
					// quiescence.  Once an RPC becomes ambiguous, drain them so UI
					// and retry code cannot wedge on stale bookkeeping; the explicit
					// epoch block above remains the safety barrier.
					h.probing = map[string]bool{}
					h.loadMu.Unlock()
					return
				}
				h.probeFinished[variant.ID] = true
				delete(h.probing, variant.ID)
			}
			h.loadMu.Unlock()
		}
		go h.reclaimUnofferedWeights(epoch)
	}()
}

func (h *BuiltinHost) probeVariantCache(v hostedVariant, epoch uint64) (settled bool) {
	h.loadMu.Lock()
	vs := h.vstate[v.ID]
	// A real flow (h.busy) always wins outright — never compete with it. Its
	// own guard lives in h.probing, separate from h.busy, so a StartVariant
	// call that arrives while this runs can tell the difference: it must wait
	// out a probe and retry (see retryStartVariantAfterProbe), never silently
	// no-op the way it correctly does against another real flow.
	if h.probeEpoch != epoch || vs == nil || h.busy[v.ID] || vs.State != "idle" {
		h.loadMu.Unlock()
		return true
	}
	h.probing[v.ID] = true
	h.loadMu.Unlock()

	// Generous timeout: a cache hit still SHA256-verifies every cached shard
	// (several GB for either build) before answering, same cost the download
	// flow already pays on a cache-hit click; this just runs in the background.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	raw, err := h.requestForEpoch(ctx, epoch, "downloadModel", map[string]interface{}{
		"manifestUrl": h.BaseURL() + "/manifest/models.json",
		"modelId":     v.ModelID,
		"cacheOnly":   true,
	}, nil)
	if err != nil {
		// ANY probe failure — transport ambiguity or a worker-reported read
		// error — leaves the OPFS cache state unknown, so the epoch stays
		// blocked until a user start coalesces a full worker restart (the
		// unsettled-boot-probe contract). The variant itself remains "idle";
		// nothing is marked downloaded from an unproven cache.
		log.Printf("builtin engine boot cache probe (%s): %v — leaving it idle and blocking the epoch", v.ID, err)
		return
	}
	settled = true
	var result struct {
		FromCache bool `json:"fromCache"`
	}
	if json.Unmarshal(raw, &result) != nil {
		log.Printf("builtin engine boot cache probe (%s): malformed response %s", v.ID, raw)
		return
	}
	if !result.FromCache {
		log.Printf("builtin engine boot cache probe (%s): not cached", v.ID)
		return
	}
	if !h.epochCurrent(epoch) {
		return
	}
	h.loadMu.Lock()
	if h.probeEpoch == epoch {
		if vs := h.vstate[v.ID]; vs != nil && vs.State == "idle" {
			vs.markDownloaded()
		}
	}
	h.loadMu.Unlock()
	log.Printf("builtin engine boot cache probe (%s): already downloaded, marking ready", v.ID)
	return
}

// hostedFatalErrorInfo turns engine errors into a deliberately small and
// safe vocabulary for session traces. Worker errors can contain native
// diagnostics; never copy those strings (or a backend report) into a trace.
// Plain user aborts and ENGINE_BUSY are not fatal.
func hostedFatalErrorInfo(err error) (category, reason string, fatal bool) {
	if err == nil || isDispatchRecordError(err) {
		return "", "", false
	}
	msg := strings.ToUpper(err.Error())
	switch {
	case strings.Contains(msg, "PREFIX_CACHE_UNCACHED_FAILED"):
		return "", "", false // the one cache-bypassing retry already failed
	case strings.Contains(msg, "PREFIX_CACHE_RESTART_REQUIRED"):
		return "prefix_state_invalid", "derived prefix recovery requires a fresh worker", true
	case strings.Contains(msg, "CACHE_UNREADABLE"), strings.Contains(msg, "NOTREADABLEERROR"):
		return "cache_unreadable", "cached model data could not be read", true
	case strings.Contains(msg, "DEVICE_LOST"), strings.Contains(msg, "DEVICE LOST"):
		return "device_lost", "GPU device was lost", true
	case strings.Contains(msg, "MODEL_NOT_LOADED"):
		return "model_not_loaded", "the resident model disappeared", true
	case strings.Contains(msg, "BACKEND_TRIPWIRE"):
		return "backend_tripwire", "the inference backend stopped responding safely", true
	case strings.Contains(msg, "INVALIDSTATEERROR"):
		return "invalid_runtime_state", "the inference runtime entered an invalid state", true
	case strings.Contains(msg, "BUILT-IN ENGINE PROCESS EXITED"):
		return "engine_process_exited", "the inference engine process stopped", true
	case strings.Contains(msg, "(ABORT)"):
		return "native_crash", "the native inference runtime crashed", true
	}
	return "", "", false
}

// isFatalHostedError reports engine failures that leave the wllama runtime
// without a usable model: the native (ABORT) crash on large prefills, GPU
// device loss, or a model that silently vanished.
func isFatalHostedError(err error) bool {
	_, _, fatal := hostedFatalErrorInfo(err)
	return fatal
}

func hostedRestartFailureInfo(err error) (category, reason string) {
	msg := strings.ToUpper(err.Error())
	switch {
	case strings.Contains(msg, "TIMED OUT"):
		return "restart_timeout", "engine restart timed out"
	case strings.Contains(msg, "SUPERSEDED"), strings.Contains(msg, "EPOCH CHANGED"), strings.Contains(msg, "STALE EPOCH"):
		return "restart_superseded", "engine restart was superseded"
	case strings.Contains(msg, "TERMINATE"), strings.Contains(msg, "REAP"):
		return "restart_termination_failed", "the old engine process could not be stopped cleanly"
	case strings.Contains(msg, "SPAWN"), strings.Contains(msg, "START"), strings.Contains(msg, "GUARD"):
		return "restart_start_failed", "the replacement engine process could not be started"
	default:
		return "restart_failed", "engine restart failed"
	}
}

// recoverAfterCrash drops the crashed variant back to "downloaded" (its
// weights stay cached on disk) and replaces the engine process so the next
// activation starts from a fresh WebView, worker, and wasm runtime.
func (h *BuiltinHost) recoverAfterCrash(variantID string, cause error, epoch uint64, emit flowTraceEmitter, reservation *engineReservation) <-chan error {
	done := make(chan error, 1)
	emitFlowTrace(emit, "engine", "engine restart started", map[string]interface{}{
		"variant": variantID, "old_epoch": epoch,
	})
	h.loadMu.Lock()
	if h.probeEpoch != epoch {
		h.loadMu.Unlock()
		err := errors.New("built-in engine crash belongs to a stale epoch")
		category, reason := hostedRestartFailureInfo(err)
		emitFlowTrace(emit, "engine", "engine restart failed", map[string]interface{}{
			"variant": variantID, "old_epoch": epoch, "new_epoch": h.engineEpoch.Load(),
			"failure_category": category, "reason": reason,
		})
		done <- err
		close(done)
		return done
	}
	if vs := h.vstate[variantID]; vs != nil {
		vs.markDownloaded()
		vs.Error = cause.Error()
	}
	if h.active == variantID {
		h.active = ""
	}
	h.loadMu.Unlock()
	go func() {
		defer close(done)
		// Pull the evidence from the dying worker first, then replace the whole
		// engine process before a recovery flow can start against the poisoned
		// epoch. Both operations are bounded.
		h.logBackendReport(cause, epoch, reservation)
		restarted, err := h.restartEngineWindowForEpochOwned(epoch, reservation)
		if err != nil && h.epochCurrent(epoch) {
			log.Printf("builtin engine process restart after crash: %v", err)
		}
		newEpoch := h.engineEpoch.Load()
		if err != nil {
			category, reason := hostedRestartFailureInfo(err)
			emitFlowTrace(emit, "engine", "engine restart failed", map[string]interface{}{
				"variant": variantID, "old_epoch": epoch, "new_epoch": newEpoch,
				"failure_category": category, "reason": reason,
			})
		} else {
			emitFlowTrace(emit, "engine", "engine restart completed", map[string]interface{}{
				"variant": variantID, "old_epoch": epoch, "new_epoch": newEpoch,
				"restarted": restarted,
			})
		}
		done <- err
	}()
	return done
}

// UnloadActive evicts the resident model from the GPU while keeping its
// weights cached on disk. The worker's native "unload" RPC frees the buffers
// in place; if that fails (a wedged worker), the page-reload path — the same
// mechanism crash recovery uses — still guarantees a clean slate. Fired from
// the panel's loaded-button confirm; switching to another internal build
// needs no unload, because the next build's load evicts the resident one.
func (h *BuiltinHost) UnloadActive() error {
	return h.unloadVariant("")
}

func (h *BuiltinHost) unloadVariant(expected string) error {
	release, err := h.admitEngineOperation(nil)
	if err != nil {
		return err
	}
	defer release()
	epoch := h.engineEpoch.Load()
	h.loadMu.Lock()
	variantID := h.active
	if expected != "" && variantID != expected {
		h.loadMu.Unlock()
		return nil
	}
	vs := h.vstate[variantID]
	if h.probeEpoch != epoch || h.probeBlocked || variantID == "" || vs == nil || vs.State != "loaded" {
		h.loadMu.Unlock()
		return nil
	}
	vs.markDownloaded()
	vs.clearFailure()
	vs.Recovery = nil
	h.active = ""
	// Hold the variant while the RPC drains: draining takes tens of seconds
	// when an aborted generation is still finishing its GPU dispatch, and a
	// "Load model" click landing in that window would bounce off ENGINE_BUSY
	// and park the variant at "error". StartVariant sees this flag and
	// politely waits instead (retryStartVariantWhenFree); the panel renders
	// it as a locked "Unloading…" button.
	h.unloading[variantID] = true
	h.loadMu.Unlock()
	// A running generation stops FIRST — in the chat and on the GPU: its
	// pending request resolves with a clear error right now, and the worker
	// receives an abort so it quits between chunks instead of finishing the
	// reply it was asked to forget.
	h.abortPending("Generation stopped: the model is being unloaded")
	go func() {
		defer func() {
			h.loadMu.Lock()
			if h.probeEpoch == epoch {
				delete(h.unloading, variantID)
			}
			h.loadMu.Unlock()
		}()
		// Unload must feel instant. An idle worker answers the graceful RPC
		// well inside the grace window; a busy one (an aborted generation is
		// still finishing its GPU dispatch — uninterruptible by design)
		// cannot quiesce for tens of seconds, so don't wait for it: a page
		// reload tears the worker and its WebGPU device down, which is the
		// fastest possible way to drop compute and free the memory. Weights
		// stay cached on disk either way.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := h.requestForEpoch(ctx, epoch, "unload", map[string]interface{}{}, nil); err != nil {
			if !h.epochCurrent(epoch) {
				return
			}
			log.Printf("builtin engine unload: worker busy (%v); replacing the engine process", err)
			if _, restartErr := h.restartEngineWindowForEpoch(epoch); restartErr != nil && h.epochCurrent(epoch) {
				log.Printf("builtin engine unload restart: %v", restartErr)
			}
			return
		}
		log.Printf("builtin engine unloaded: weights stay cached on disk")
	}()
	return nil
}

// cacheVariant resolves the build a cache eviction targets: an offered
// variant (empty means the first), a known retired build, or any other
// unoffered model still present in manifest/models.json.
func (h *BuiltinHost) cacheVariant(variantID string) (variant hostedVariant, retired, found bool) {
	for _, candidate := range h.variants {
		if candidate.ID == variantID || (variantID == "" && candidate.ID == h.variants[0].ID) {
			return candidate, false, true
		}
	}
	for _, candidate := range h.retired {
		if candidate.ID == variantID {
			return candidate, true, true
		}
	}
	for _, candidate := range h.unoffered {
		if candidate.ID == variantID {
			return candidate, true, true
		}
	}
	return hostedVariant{}, false, false
}

// reclaimRetryInterval spaces the retries while the engine is busy, for up to reclaimRetryWindow.
var (
	reclaimRetryInterval = time.Minute
	reclaimRetryWindow   = 30 * time.Minute
)

func (h *BuiltinHost) anyVariantBusy() bool {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	for _, busy := range h.busy {
		if busy {
			return true
		}
	}
	return false
}

func (h *BuiltinHost) sleepReclaimRetry(epoch uint64, d time.Duration) bool {
	if !h.epochCurrent(epoch) {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-h.lifecycleSignal():
		return false
	case <-timer.C:
		return h.epochCurrent(epoch)
	}
}

// pruneOrphanOPFSCache removes any wllama GGUF shard (and its __metadata__
// companion) in OPFS cache/ whose filename does not match any offered variant.
// It is a no-op when offeredCacheKeys is empty (incomplete manifest).
func (h *BuiltinHost) pruneOrphanOPFSCache(ctx context.Context, epoch uint64) (int, int64, error) {
	if len(h.offeredCacheKeys) == 0 {
		return 0, 0, nil
	}
	release, admissionErr := h.admitEngineOperation(nil)
	if admissionErr != nil {
		return 0, 0, admissionErr
	}
	defer release()
	if !h.epochCurrent(epoch) {
		return 0, 0, errors.New("built-in engine restarted before orphan cache cleanup")
	}
	const pruneHoldKey = "__opfs_prune__"
	h.loadMu.Lock()
	engineHeld := h.probeEpoch != epoch || h.probeBlocked || h.adapterRecovery != nil || len(h.probing) > 0 || len(h.unloading) > 0
	for _, busy := range h.busy {
		if busy {
			engineHeld = true
			break
		}
	}
	if engineHeld {
		h.loadMu.Unlock()
		return 0, 0, errors.New("built-in engine is busy")
	}
	h.unloading[pruneHoldKey] = true
	h.loadMu.Unlock()
	defer func() {
		h.loadMu.Lock()
		if h.epochCurrent(epoch) {
			delete(h.unloading, pruneHoldKey)
		}
		h.loadMu.Unlock()
	}()

	raw, err := h.requestForEpoch(ctx, epoch, "pruneOpfsCache", map[string]interface{}{
		"keepKeys": h.offeredCacheKeys,
	}, nil)
	if err != nil {
		return 0, 0, err
	}
	var result struct {
		Deleted      int   `json:"deleted"`
		DeletedBytes int64 `json:"deletedBytes"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Deleted < 0 || result.DeletedBytes < 0 {
		return 0, 0, fmt.Errorf("invalid pruneOpfsCache result: %s", raw)
	}
	return result.Deleted, result.DeletedBytes, nil
}

// reclaimUnofferedWeights automatically deletes cached weights of models that
// are no longer in the picker list at engine startup: first evicting every
// non-offered manifest entry via the engine worker, then pruning any remaining
// orphan GGUF files from OPFS cache/.
func (h *BuiltinHost) reclaimUnofferedWeights(epoch uint64) {
	if !h.reclaiming.CompareAndSwap(false, true) {
		return
	}
	defer h.reclaiming.Store(false)
	for _, obsolete := range h.unoffered {
		deadline := time.Now().Add(reclaimRetryWindow)
		for {
			if !h.epochCurrent(epoch) {
				return
			}
			if h.anyVariantBusy() {
				if time.Now().After(deadline) {
					log.Printf("builtin engine: obsolete model %s weights stay until the next engine start: engine busy", obsolete.ID)
					break
				}
				if !h.sleepReclaimRetry(epoch, reclaimRetryInterval) {
					return
				}
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			deleted, err := h.EvictVariantCache(ctx, obsolete.ID)
			cancel()
			if err == nil {
				if deleted > 0 {
					log.Printf("builtin engine: removed %d cached files of obsolete model %s (%s)", deleted, obsolete.ID, obsolete.ModelID)
				}
				break
			}
			if time.Now().After(deadline) {
				log.Printf("builtin engine: obsolete model %s weights stay until the next engine start: %v", obsolete.ID, err)
				break
			}
			log.Printf("builtin engine: obsolete model %s weights are kept for now: %v", obsolete.ID, err)
			if !h.sleepReclaimRetry(epoch, reclaimRetryInterval) {
				return
			}
		}
	}
	if len(h.offeredCacheKeys) == 0 {
		return
	}
	deadline := time.Now().Add(reclaimRetryWindow)
	for {
		if !h.epochCurrent(epoch) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		deleted, deletedBytes, err := h.pruneOrphanOPFSCache(ctx, epoch)
		cancel()
		if err == nil {
			if deleted > 0 {
				log.Printf("builtin engine: pruned %d orphan cached files (%.1f MB) of unlisted models", deleted, float64(deletedBytes)/(1024*1024))
			}
			return
		}
		if time.Now().After(deadline) {
			log.Printf("builtin engine: orphan OPFS model cleanup deferred until next engine start: %v", err)
			return
		}
		log.Printf("builtin engine: orphan OPFS model cleanup deferred for now: %v", err)
		if !h.sleepReclaimRetry(epoch, reclaimRetryInterval) {
			return
		}
	}
}

// ResolveCacheVariantID reports the build id EvictVariantCache acts on, so a
// retired build's eviction is never reported under another model's id.
func (h *BuiltinHost) ResolveCacheVariantID(variantID string) string {
	if variant, _, found := h.cacheVariant(variantID); found {
		return variant.ID
	}
	return variantID
}

// EvictVariantCache is the explicit diagnostic recovery for a corrupted OPFS
// shard set and only changes Go's sticky cache state after the engine
// confirms deletion. It also reclaims the weights of a retired build (see
// retiredHostedVariants), which has no panel state, also automatically.
func (h *BuiltinHost) EvictVariantCache(ctx context.Context, variantID string) (int, error) {
	release, admissionErr := h.admitEngineOperation(nil)
	if admissionErr != nil {
		return 0, admissionErr
	}
	defer release()
	variant, retired, found := h.cacheVariant(variantID)
	if !found {
		return 0, fmt.Errorf("unknown built-in variant %q", variantID)
	}
	epoch := h.engineEpoch.Load()
	h.loadMu.Lock()
	state := h.vstate[variant.ID]
	engineHeld := h.probeEpoch != epoch || h.probeBlocked || h.adapterRecovery != nil || len(h.probing) > 0 || len(h.unloading) > 0
	// The worker runs evictModelCache in its destructive exclusive lane, which
	// aborts any in-flight loadModel/generate ("ABORTED: signal is aborted without
	// reason"). Never evict while any variant has an active download or load.
	for _, busy := range h.busy {
		if busy {
			engineHeld = true
			break
		}
	}
	if engineHeld || (!retired && (state == nil || h.active == variant.ID)) {
		h.loadMu.Unlock()
		return 0, fmt.Errorf("built-in variant %s is busy", variant.ID)
	}
	h.unloading[variant.ID] = true
	h.loadMu.Unlock()
	defer func() {
		h.loadMu.Lock()
		if h.epochCurrent(epoch) {
			delete(h.unloading, variant.ID)
		}
		h.loadMu.Unlock()
	}()

	raw, err := h.requestRetryBusyForEpoch(ctx, 30*time.Second, epoch, "evictModelCache", map[string]interface{}{
		"manifestUrl": h.BaseURL() + "/manifest/models.json",
		"modelId":     variant.ModelID,
	}, nil)
	if err != nil {
		return 0, err
	}
	var result struct {
		Deleted int `json:"deleted"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Deleted < 0 {
		return 0, fmt.Errorf("invalid evictModelCache result: %s", raw)
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if !h.epochCurrent(epoch) {
		return 0, errors.New("built-in engine restarted during cache eviction")
	}
	if retired {
		return result.Deleted, nil
	}
	state = h.vstate[variant.ID]
	state.State = "idle"
	state.Progress = 0
	state.LoadedBytes = 0
	state.TotalBytes = 0
	state.Repairing = false
	state.RepairReason = ""
	state.RepairShardNumber = 0
	state.RepairShardCount = 0
	state.RepairReason = ""
	state.RepairShardNumber = 0
	state.RepairShardCount = 0
	state.clearFailure()
	state.Recovery = nil
	state.Downloaded = false
	h.probeFinished[variant.ID] = true
	return result.Deleted, nil
}

func (h *BuiltinHost) setVariantError(variantID string, err error, epoch uint64) {
	h.setVariantFlowError(variantID, err, epoch, "load", 1, 0)
}

func (h *BuiltinHost) nextRecoveryRevisionLocked() string {
	if h.recoveryRevision == 0 {
		h.recoveryRevision = uint64(time.Now().UnixNano())
	}
	h.recoveryRevision++
	return strconv.FormatUint(h.recoveryRevision, 10)
}

const (
	maxRecoveryStatusCount = uint64(1<<31 - 1)
	// A cold WebGPU process gets three adapter probes, followed by one soft
	// retry in the same process and this many genuinely fresh process groups.
	// If all of them return a null adapter, more restarts cannot make forward
	// progress and only leave the GUI permanently stuck on "Initializing".
	adapterRecoveryRestartLimit   = uint64(2)
	adapterRecoveryBackoffBase    = 250 * time.Millisecond
	adapterRecoveryBackoffCeiling = 5 * time.Second
)

func saturatingRecoveryCount(value uint64) int {
	if value > maxRecoveryStatusCount {
		return int(maxRecoveryStatusCount)
	}
	return int(value)
}

func incrementRecoveryCounter(value uint64) uint64 {
	if value == ^uint64(0) {
		return value
	}
	return value + 1
}

func adapterRecoveryBackoff(restartCount uint64) time.Duration {
	if restartCount == 0 {
		return 0
	}
	shift := restartCount - 1
	if shift > 5 {
		return adapterRecoveryBackoffCeiling
	}
	delay := adapterRecoveryBackoffBase << shift
	if delay > adapterRecoveryBackoffCeiling {
		return adapterRecoveryBackoffCeiling
	}
	return delay
}

func waitAdapterRecovery(flow *hostedAdapterRecoveryFlow, restartCount uint64) bool {
	if flow == nil || lifecycleCancelled(flow.stop) {
		return false
	}
	timer := time.NewTimer(adapterRecoveryBackoff(restartCount))
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-flow.stop:
		return false
	}
}

func contextWithLifecycleTimeout(stop <-chan struct{}, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if stop != nil {
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

func (h *BuiltinHost) setRecoveryLocked(
	vs *hostedVariantState,
	phase, outcome string,
	loadAttempt, restartCount uint64,
) {
	vs.Recovery = &BuiltinRecoveryStatus{
		Revision:     h.nextRecoveryRevisionLocked(),
		Phase:        phase,
		Outcome:      outcome,
		LoadAttempt:  saturatingRecoveryCount(loadAttempt),
		RestartCount: saturatingRecoveryCount(restartCount),
	}
}

func (h *BuiltinHost) setVariantFlowError(
	variantID string,
	err error,
	epoch uint64,
	phase string,
	loadAttempt, restartCount uint64,
) {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	h.setVariantFlowErrorLocked(variantID, err, epoch, phase, loadAttempt, restartCount)
}

func (h *BuiltinHost) setVariantFlowErrorLocked(variantID string, err error, epoch uint64, phase string, loadAttempt, restartCount uint64) {
	if !h.epochCurrent(epoch) || h.probeEpoch != epoch {
		return
	}
	if vs := h.vstate[variantID]; vs != nil {
		vs.State = "error"
		vs.Error = boundHostedEngineText(err.Error(), hostedEngineErrorMessageCap)
		failure := classifyHostedLoadFailure(err)
		vs.FailureCategory = failure.Category
		vs.FailureRequirement = failure.Requirement
		vs.FailureCode = failure.Code
		vs.FailureDetails = failure.Details
		h.setRecoveryLocked(vs, phase, "failed", loadAttempt, restartCount)
	}
	if h.active == variantID {
		h.active = ""
	}
	// State=error is a terminal hand-off to the UI. Clear the matching flow
	// atomically with that state so an immediate Retry Load cannot observe the
	// old busy bit and silently lose the user's click before runVariantFlow's
	// deferred cleanup executes.
	delete(h.busy, variantID)
}

func traceAdapterRecovery(
	variantID, phase, outcome string,
	loadAttempt, restartCount uint64,
	oldEpoch, newEpoch uint64,
	failureCategory string,
) {
	statusAttempt := saturatingRecoveryCount(loadAttempt)
	statusRestarts := saturatingRecoveryCount(restartCount)
	data := map[string]interface{}{
		"variant": variantID, "phase": phase, "outcome": outcome,
		"load_attempt": statusAttempt, "restart_count": statusRestarts,
		"old_epoch": oldEpoch,
	}
	if newEpoch != 0 {
		data["new_epoch"] = newEpoch
	}
	if failureCategory != "" {
		data["failure_category"] = failureCategory
	}
	trace("", "engine", "adapter_unavailable recovery "+outcome, data)
	log.Printf(
		"builtin engine adapter recovery: variant=%s phase=%s outcome=%s load_attempt=%d restart_count=%d old_epoch=%d new_epoch=%d category=%s",
		variantID, phase, outcome, statusAttempt, statusRestarts, oldEpoch, newEpoch, failureCategory,
	)
}

func (h *BuiltinHost) beginAdapterRecovery(variantID string, epoch uint64, stop <-chan struct{}) *hostedAdapterRecoveryFlow {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if lifecycleCancelled(stop) || !h.epochCurrent(epoch) || h.probeEpoch != epoch || h.adapterRecovery != nil {
		return nil
	}
	vs := h.vstate[variantID]
	if vs == nil || h.active != variantID || vs.State != "loading" {
		return nil
	}
	flow := &hostedAdapterRecoveryFlow{variantID: variantID, oldEpoch: epoch, stop: stop}
	h.adapterRecovery = flow
	vs.clearFailure()
	h.setRecoveryLocked(vs, "soft_reload", "running", 2, 0)
	return flow
}

func (h *BuiltinHost) prepareAdapterRecoveryRestart(
	flow *hostedAdapterRecoveryFlow,
	epoch, nextLoadAttempt, restartCount uint64,
) bool {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if flow == nil || lifecycleCancelled(flow.stop) || h.adapterRecovery != flow || !h.epochCurrent(epoch) || h.probeEpoch != epoch {
		return false
	}
	vs := h.vstate[flow.variantID]
	if vs == nil {
		return false
	}
	vs.markDownloaded()
	vs.clearFailure()
	if h.active == flow.variantID {
		h.active = ""
	}
	// normalizeEngineState consumes this after it creates the replacement
	// epoch. The real retry must not collide with automatic cache probes.
	h.probeSuppressNext = true
	h.setRecoveryLocked(vs, "restart_reinit", "running", nextLoadAttempt, restartCount)
	return true
}

func (h *BuiltinHost) resumeAdapterRecoveryAfterRestart(
	flow *hostedAdapterRecoveryFlow,
	oldEpoch, newEpoch, nextLoadAttempt, restartCount uint64,
) bool {
	if flow == nil || lifecycleCancelled(flow.stop) || newEpoch != oldEpoch+1 || !h.readyForEpoch(newEpoch) {
		return false
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if h.adapterRecovery != flow || h.probeEpoch != newEpoch || !h.epochCurrent(newEpoch) {
		return false
	}
	vs := h.vstate[flow.variantID]
	if vs == nil || len(h.probing) > 0 || h.probeRunning || h.probeBlocked {
		return false
	}
	h.busy[flow.variantID] = true
	h.active = flow.variantID
	vs.State = "loading"
	vs.Progress = 0
	vs.LoadedContext = 0
	vs.LoadedContextAtMS = 0
	vs.LoadedContextEpoch = 0
	vs.clearFailure()
	h.setRecoveryLocked(vs, "restart_reinit", "running", nextLoadAttempt, restartCount)
	return true
}

func (h *BuiltinHost) completeAdapterRecovery(
	flow *hostedAdapterRecoveryFlow,
	epoch uint64,
	phase string,
	loadAttempt, restartCount uint64,
) bool {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if flow == nil || h.adapterRecovery != flow || h.probeEpoch != epoch || !h.epochCurrent(epoch) {
		return false
	}
	vs := h.vstate[flow.variantID]
	if vs == nil {
		return false
	}
	if err := h.engineLoadCommitError(epoch); err != nil {
		h.setVariantFlowErrorLocked(flow.variantID, err, epoch, phase, loadAttempt, restartCount)
		h.adapterRecovery = nil
		return false
	}
	vs.State = "loaded"
	vs.Progress = 1
	vs.clearFailure()
	h.setRecoveryLocked(vs, phase, "recovered", loadAttempt, restartCount)
	h.adapterRecovery = nil
	return true
}

func (h *BuiltinHost) failAdapterRecovery(
	flow *hostedAdapterRecoveryFlow,
	err error,
	epoch uint64,
	phase string,
	loadAttempt, restartCount uint64,
) bool {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if flow == nil || h.adapterRecovery != flow || !h.epochCurrent(epoch) || h.probeEpoch != epoch {
		return false
	}
	vs := h.vstate[flow.variantID]
	if vs == nil {
		return false
	}
	vs.State = "error"
	vs.Error = boundHostedEngineText(err.Error(), hostedEngineErrorMessageCap)
	failure := classifyHostedLoadFailure(err)
	vs.FailureCategory = failure.Category
	vs.FailureRequirement = failure.Requirement
	vs.FailureCode = failure.Code
	vs.FailureDetails = failure.Details
	h.setRecoveryLocked(vs, phase, "failed", loadAttempt, restartCount)
	if h.active == flow.variantID {
		h.active = ""
	}
	delete(h.busy, flow.variantID)
	h.adapterRecovery = nil
	// A restart that failed before normalizeEngineState must not leak probe
	// suppression into a later, unrelated manual restart.
	h.probeSuppressNext = false
	return true
}

// abandonAdapterRecovery drops only this flow's ownership. In particular it
// never writes State/Error on a replacement epoch that another lifecycle
// operation created; the next explicit load intent owns that newer state.
func (h *BuiltinHost) abandonAdapterRecovery(flow *hostedAdapterRecoveryFlow, ownedEpoch uint64) {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if flow == nil || h.adapterRecovery != flow {
		return
	}
	h.adapterRecovery = nil
	if h.epochCurrent(ownedEpoch) && h.probeEpoch == ownedEpoch {
		delete(h.busy, flow.variantID)
		h.probeSuppressNext = false
	}
}

// advancePrecisionFallback advances exactly one rung and starts a fresh engine
// process. Forced debug modes are terminal so each rung can be tested alone.
func (h *BuiltinHost) advancePrecisionFallback(
	variantID string,
	epoch uint64,
	reservation *engineReservation,
) (uint64, bool, error) {
	mode := h.engineFallbackMode.Load()
	nextMode := int32(-1)
	switch mode {
	case engineFallbackAuto, engineFallbackAutoNoF16:
		nextMode = engineFallbackAutoFP32GPU
	case engineFallbackAutoFP32GPU:
		nextMode = engineFallbackAutoFP32Hybrid
	default:
		return epoch, false, nil
	}
	h.loadMu.Lock()
	if !h.epochCurrent(epoch) || h.probeEpoch != epoch || h.adapterRecovery != nil {
		h.loadMu.Unlock()
		return epoch, false, nil
	}
	vs := h.vstate[variantID]
	if vs == nil {
		h.loadMu.Unlock()
		return epoch, false, nil
	}
	vs.markDownloaded()
	vs.State = "loading"
	vs.Progress = 0
	vs.clearFailure()
	h.probeSuppressNext = true
	// This flow resumes the same load on the fresh process; its running
	// recovery must survive the restart's state normalization.
	h.restartResumeVariant = variantID
	h.loadMu.Unlock()

	h.engineFallbackMode.Store(nextMode)
	h.debugForceF32.Store(true)
	_, err := h.restartEngineWindowForEpochOwned(epoch, reservation)
	h.loadMu.Lock()
	if h.restartResumeVariant == variantID {
		// The restart failed before normalizing; do not leak the claim into
		// an unrelated later restart.
		h.restartResumeVariant = ""
	}
	h.loadMu.Unlock()
	newEpoch := h.engineEpoch.Load()
	if err != nil {
		return newEpoch, true, err
	}
	if newEpoch != epoch+1 || !h.readyForEpoch(newEpoch) {
		return newEpoch, true, errors.New("precision fallback engine did not settle on the expected fresh epoch")
	}
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if h.probeEpoch != newEpoch || !h.epochCurrent(newEpoch) {
		return newEpoch, true, errors.New("precision fallback engine epoch was superseded")
	}
	vs = h.vstate[variantID]
	if vs == nil {
		return newEpoch, true, errors.New("precision fallback lost its model variant")
	}
	h.busy[variantID] = true
	h.active = variantID
	vs.State = "loading"
	vs.Progress = 0
	vs.clearFailure()
	return newEpoch, true, nil
}

// applyEngineFallbackLoadMode puts the selected rung in the loadModel request
// itself. The engine page URL is only a diagnostic hint and is not relied on
// for correctness by the hosted bridge.
func (h *BuiltinHost) applyEngineFallbackLoadMode(params map[string]interface{}) {
	delete(params, "debugSimulateMissingShaderF16")
	switch h.engineFallbackMode.Load() {
	case engineFallbackFP32GPU, engineFallbackAutoFP32GPU:
		params["executionModeOverride"] = "webgpu-f32"
		params["webgpuPlacement"] = "gpu-only"
	case engineFallbackFP32Hybrid, engineFallbackAutoFP32Hybrid:
		params["executionModeOverride"] = "webgpu-f32"
		params["webgpuPlacement"] = "hybrid"
	case engineFallbackAutoNoF16:
		params["executionModeOverride"] = "webgpu-f16"
		params["webgpuPlacement"] = "gpu-only"
		params["debugSimulateMissingShaderF16"] = true
	default:
		params["executionModeOverride"] = "webgpu-f16"
		params["webgpuPlacement"] = "gpu-only"
	}
}

func (h *BuiltinHost) validateEngineFallbackLoad(raw json.RawMessage) error {
	var result struct {
		Gate struct {
			SelectedExecutionMode string `json:"selectedExecutionMode"`
		} `json:"gate"`
		BackendReport struct {
			OpsOnCPU  int `json:"opsOnCpu"`
			LayersGPU *struct {
				Offloaded int `json:"offloaded"`
				Total     int `json:"total"`
			} `json:"layersGpu"`
		} `json:"backendReport"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return &hostedEngineError{Code: "BACKEND_TRIPWIRE", Message: "WaveCut returned an unreadable backend placement report"}
	}
	mode := h.engineFallbackMode.Load()
	// FP16 already has the long-standing WaveCut single-graph tripwire, and the
	// final hybrid rung intentionally permits partial offload. This independent
	// host-side check exists specifically to keep the new middle rung honest.
	if mode != engineFallbackFP32GPU && mode != engineFallbackAutoFP32GPU {
		return nil
	}
	if result.Gate.SelectedExecutionMode != "webgpu-f32" {
		return &hostedEngineError{Code: "WEBGPU_EXECUTION_MODE_MISMATCH", Message: fmt.Sprintf("WaveCut loaded %s while fallback rung %s requires webgpu-f32", result.Gate.SelectedExecutionMode, engineFallbackModeName(mode))}
	}
	if result.BackendReport.LayersGPU == nil || result.BackendReport.LayersGPU.Offloaded != result.BackendReport.LayersGPU.Total || result.BackendReport.OpsOnCPU != 0 {
		layers := "unknown"
		if result.BackendReport.LayersGPU != nil {
			layers = fmt.Sprintf("%d/%d", result.BackendReport.LayersGPU.Offloaded, result.BackendReport.LayersGPU.Total)
		}
		return &hostedEngineError{Code: "BACKEND_TRIPWIRE", Message: fmt.Sprintf("WaveCut rung %s requires a complete GPU graph; observed gpu_layers=%s cpu_ops=%d", engineFallbackModeName(mode), layers, result.BackendReport.OpsOnCPU), Details: append(json.RawMessage(nil), raw...)}
	}
	return nil
}

func (h *BuiltinHost) runVariantFlow(v hostedVariant, needDownload, cacheOnly bool, epoch uint64, reservation *engineReservation) {
	stop := h.lifecycleSignal()
	defer func() {
		h.loadMu.Lock()
		if h.probeEpoch == epoch {
			delete(h.busy, v.ID)
		}
		h.loadMu.Unlock()
	}()
	manifestURL := h.BaseURL() + "/manifest/models.json"
	if cacheOnly {
		ctx, cancel := contextWithLifecycleTimeout(stop, 3*time.Minute)
		if reservation != nil {
			ctx = withEngineReservation(ctx, reservation)
		}
		raw, err := h.requestRetryBusyForEpoch(ctx, 45*time.Second, epoch, "downloadModel", map[string]interface{}{
			"manifestUrl": manifestURL,
			"modelId":     v.ModelID,
			"cacheOnly":   true,
		}, func(event map[string]interface{}) { h.applyProgress(v.ID, event, epoch) })
		cancel()
		if err != nil {
			if lifecycleCancelled(stop) {
				return
			}
			h.setVariantError(v.ID, err, epoch)
			return
		}
		var probe struct {
			FromCache bool `json:"fromCache"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			h.setVariantError(v.ID, &hostedEngineError{Code: "ENGINE_ERROR", Message: "WaveCut returned an unreadable cache-only result"}, epoch)
			return
		}
		if !probe.FromCache {
			h.loadMu.Lock()
			if h.epochCurrent(epoch) && h.probeEpoch == epoch {
				if vs := h.vstate[v.ID]; vs != nil {
					vs.Downloaded = false
				}
			}
			h.loadMu.Unlock()
			h.setVariantError(v.ID, &hostedEngineError{Code: "MODEL_NOT_CACHED", Message: "The requested built-in model is not fully cached"}, epoch)
			return
		}
		h.loadMu.Lock()
		if h.probeEpoch != epoch {
			h.loadMu.Unlock()
			return
		}
		h.vstate[v.ID].Downloaded = true
		h.loadMu.Unlock()

		// An older worker accepts unknown request properties, so merely adding
		// cacheOnly to loadModel would silently permit its ordinary repair and
		// download path. Require a capability emitted by the runtime that owns
		// that path before handing it the model URLs.
		ctx, cancel = contextWithLifecycleTimeout(stop, 30*time.Second)
		if reservation != nil {
			ctx = withEngineReservation(ctx, reservation)
		}
		raw, err = h.requestRetryBusyForEpoch(ctx, 15*time.Second, epoch, "capabilities", map[string]interface{}{}, nil)
		cancel()
		if err != nil {
			if lifecycleCancelled(stop) {
				return
			}
			h.setVariantError(v.ID, err, epoch)
			return
		}
		var capabilities struct {
			Features struct {
				CacheOnlyLoad bool `json:"cacheOnlyLoad"`
			} `json:"features"`
		}
		if json.Unmarshal(raw, &capabilities) != nil || !capabilities.Features.CacheOnlyLoad {
			h.setVariantError(v.ID, &hostedEngineError{
				Code:    "CACHE_ONLY_LOAD_UNSUPPORTED",
				Message: "This built-in engine does not support cache-only model loading",
			}, epoch)
			return
		}
	} else if needDownload {
		ctx, cancel := contextWithLifecycleTimeout(stop, 6*time.Hour)
		if reservation != nil {
			ctx = withEngineReservation(ctx, reservation)
		}
		_, err := h.requestRetryBusyForEpoch(ctx, 45*time.Second, epoch, "downloadModel", map[string]interface{}{
			"manifestUrl": manifestURL,
			"modelId":     v.ModelID,
		}, func(event map[string]interface{}) { h.applyProgress(v.ID, event, epoch) })
		cancel()
		if err != nil {
			if lifecycleCancelled(stop) {
				return
			}
			h.setVariantError(v.ID, err, epoch)
			return
		}
		h.loadMu.Lock()
		if h.probeEpoch != epoch {
			h.loadMu.Unlock()
			return
		}
		h.vstate[v.ID].markDownloaded()
		h.loadMu.Unlock()
	}

	// Load step: exactly one variant owns the engine. A competing load keeps
	// this one at "downloaded"; the user activates it once the engine frees.
	h.loadMu.Lock()
	if h.probeEpoch != epoch {
		h.loadMu.Unlock()
		return
	}
	if h.adapterRecovery != nil && h.adapterRecovery.variantID != v.ID {
		h.loadMu.Unlock()
		if cacheOnly {
			h.setVariantError(v.ID, &hostedEngineError{
				Code:    "ENGINE_ERROR",
				Message: "Another built-in model recovery became active before cached model activation",
			}, epoch)
		}
		return
	}
	if h.active != "" && h.active != v.ID && h.vstate[h.active] != nil && h.vstate[h.active].State == "loading" {
		h.loadMu.Unlock()
		if cacheOnly {
			h.setVariantError(v.ID, &hostedEngineError{
				Code:    "ENGINE_ERROR",
				Message: "Another built-in model load became active before cached model activation",
			}, epoch)
		}
		return
	}
	if prev := h.active; prev != "" && prev != v.ID {
		if pvs := h.vstate[prev]; pvs != nil && pvs.State == "loaded" {
			pvs.markDownloaded() // the engine load below evicts it
		}
	}
	h.active = v.ID
	vs := h.vstate[v.ID]
	vs.State = "loading"
	vs.Progress = 0
	vs.LoadedContext = 0
	vs.LoadedContextAtMS = 0
	vs.LoadedContextEpoch = 0
	h.loadMu.Unlock()

	loadParams := v.loadParameters(manifestURL, h.contextSize)
	if cacheOnly {
		// The worker must enforce this again while opening shards for the native
		// load. The preceding probe is useful status evidence, but cannot close
		// the cache-eviction/corruption TOCTOU window by itself.
		loadParams["cacheOnly"] = true
	}
	loadAttempt := uint64(1)
	restartCount := uint64(0)
	phase := "load"
	var recovery *hostedAdapterRecoveryFlow
	for {
		if lifecycleCancelled(stop) {
			h.abandonAdapterRecovery(recovery, epoch)
			return
		}
		requestEpoch := epoch
		h.applyEngineFallbackLoadMode(loadParams)
		ctx, cancel := contextWithLifecycleTimeout(stop, 45*time.Minute)
		if reservation != nil {
			ctx = withEngineReservation(ctx, reservation)
		}
		var raw json.RawMessage
		var err error
		if h.engineFallbackMode.Load() == engineFallbackAutoNoF16 {
			// Diagnostic-only deterministic entry into the real automatic chain.
			// Do not spend a minute loading FP16 merely to fake its rejection in
			// the worker; the following FP32 rungs are still real fresh processes.
			err = &hostedEngineError{Code: "WEBGPU_FEATURE_MISSING", Message: "Diagnostic simulation: shader-f16 is unavailable"}
		} else {
			raw, err = h.requestRetryBusyForEpoch(
				ctx,
				45*time.Second,
				requestEpoch,
				"loadModel",
				loadParams,
				func(event map[string]interface{}) { h.applyProgress(v.ID, event, requestEpoch) },
			)
		}
		cancel()
		if lifecycleCancelled(stop) {
			h.abandonAdapterRecovery(recovery, requestEpoch)
			return
		}
		if err != nil {
			if cacheOnly {
				var engineErr *hostedEngineError
				if errors.As(err, &engineErr) && engineErr.Code == "MODEL_NOT_CACHED" {
					h.loadMu.Lock()
					if h.epochCurrent(requestEpoch) && h.probeEpoch == requestEpoch {
						if state := h.vstate[v.ID]; state != nil {
							state.Downloaded = false
						}
					}
					h.loadMu.Unlock()
				}
			}
			if attempts, elapsedMS, ok := hostedAdapterAcquisitionEvidence(err); ok {
				log.Printf(
					"builtin engine adapter acquisition: variant=%s epoch=%d load_attempt=%d outcome=failed attempts=%d elapsed_ms=%d",
					v.ID, requestEpoch, loadAttempt, attempts, elapsedMS,
				)
			}
		}
		if err == nil {
			err = h.validateEngineFallbackLoad(raw)
		}
		if err == nil {
			loadedContext := hostedLoadedContext(raw)
			loadedContextAtMS := int64(0)
			if loadedContext > 0 {
				loadedContextAtMS = time.Now().UnixMilli()
			}
			if recovery == nil {
				h.loadMu.Lock()
				if !h.epochCurrent(requestEpoch) || h.probeEpoch != requestEpoch {
					h.loadMu.Unlock()
					return
				}
				if err := h.engineLoadCommitError(requestEpoch); err != nil {
					h.setVariantFlowErrorLocked(v.ID, err, requestEpoch, phase, loadAttempt, restartCount)
					h.loadMu.Unlock()
					return
				}
				vs.State = "loaded"
				vs.Progress = 1
				vs.Recovery = nil
				h.loadMu.Unlock()
			} else {
				if !h.completeAdapterRecovery(recovery, requestEpoch, phase, loadAttempt, restartCount) {
					return
				}
				traceAdapterRecovery(v.ID, phase, "completed", loadAttempt, restartCount, recovery.oldEpoch, requestEpoch, "")
			}
			h.loadMu.Lock()
			if state := h.vstate[v.ID]; state != nil && state.State == "loaded" && h.epochCurrent(requestEpoch) {
				state.LoadedContext = loadedContext
				state.LoadedContextAtMS = loadedContextAtMS
				state.LoadedContextEpoch = requestEpoch
				state.RequestedContext = v.runtimeContextSize(h.contextSize)
				state.LoadedExecutionMode = hostedLoadedExecutionMode(raw)
				state.LoadedPlacement = engineFallbackModeName(h.engineFallbackMode.Load())
			}
			h.loadMu.Unlock()
			h.logLoaded(v, raw)
			return
		}

		if !isHostedAdapterUnavailable(err) {
			// Resolve deterministic attention rejection before discarding this
			// worker's evidence or reloading all model weights on another rung.
			ctx, cancel := contextWithLifecycleTimeout(stop, 2*time.Second)
			if reservation != nil {
				ctx = withEngineReservation(ctx, reservation)
			}
			err = h.refineNativeLoadFailure(ctx, requestEpoch, err)
			cancel()
			if lifecycleCancelled(stop) || !h.epochCurrent(requestEpoch) ||
				(reservation != nil && !h.ownsEngineReservation(reservation)) {
				h.abandonAdapterRecovery(recovery, requestEpoch)
				return
			}
			fallbackEpoch, advanced, fallbackErr := requestEpoch, false, error(nil)
			if isHostedPrecisionFallbackEligible(err) {
				fallbackEpoch, advanced, fallbackErr = h.advancePrecisionFallback(v.ID, requestEpoch, reservation)
			}
			if advanced && fallbackErr == nil {
				log.Printf("builtin engine precision fallback: variant=%s next=%s old_epoch=%d new_epoch=%d cause=%v", v.ID, engineFallbackModeName(h.engineFallbackMode.Load()), requestEpoch, fallbackEpoch, err)
				epoch = fallbackEpoch
				loadAttempt = incrementRecoveryCounter(loadAttempt)
				phase = "precision_fallback"
				continue
			}
			if fallbackErr != nil {
				err = fmt.Errorf("WaveCut FP32 fallback reinitialization failed: %w", fallbackErr)
			}
			category, _ := hostedLoadFailureInfo(err)
			if recovery != nil {
				if h.failAdapterRecovery(recovery, err, requestEpoch, phase, loadAttempt, restartCount) {
					traceAdapterRecovery(v.ID, phase, "failed", loadAttempt, restartCount, recovery.oldEpoch, requestEpoch, category)
				}
				log.Printf("builtin engine load failed: variant=%s epoch=%d attempt=%d category=%s: %v", v.ID, requestEpoch, loadAttempt, category, err)
				go h.logBackendReport(fmt.Errorf("load %s: %w", v.ModelID, err), requestEpoch, reservation)
				return
			}
			h.setVariantFlowError(v.ID, err, requestEpoch, phase, loadAttempt, restartCount)
			log.Printf("builtin engine load failed: variant=%s epoch=%d attempt=%d category=%s: %v", v.ID, requestEpoch, loadAttempt, category, err)
			go h.logBackendReport(fmt.Errorf("load %s: %w", v.ModelID, err), requestEpoch, reservation)
			return
		}

		if recovery == nil {
			recovery = h.beginAdapterRecovery(v.ID, requestEpoch, stop)
			if recovery == nil {
				return
			}
			traceAdapterRecovery(v.ID, "soft_reload", "started", 2, 0, requestEpoch, requestEpoch, "webgpu_adapter_unavailable")
			loadAttempt = 2
			phase = "soft_reload"
			continue
		}

		if loadAttempt == 2 && restartCount == 0 {
			traceAdapterRecovery(v.ID, "soft_reload", "failed", 2, 0, recovery.oldEpoch, requestEpoch, "webgpu_adapter_unavailable")
		}

		// Every adapter-null after the one soft same-epoch retry owns one
		// serial managed WaveCut restart. A persistent null adapter is a real
		// terminal capability failure: bound the fresh-process attempts so the
		// host cannot spin forever creating a new WebView2 process group.
		if restartCount >= adapterRecoveryRestartLimit {
			terminalErr := fmt.Errorf(
				"WebGPU adapter remained unavailable after %d managed WaveCut restarts: %w",
				adapterRecoveryRestartLimit,
				err,
			)
			if h.failAdapterRecovery(recovery, terminalErr, requestEpoch, phase, loadAttempt, restartCount) {
				traceAdapterRecovery(
					v.ID, phase, "failed", loadAttempt, restartCount,
					recovery.oldEpoch, requestEpoch, "webgpu_adapter_unavailable",
				)
			}
			log.Printf(
				"builtin engine adapter recovery exhausted: variant=%s epoch=%d attempt=%d restarts=%d: %v",
				v.ID, requestEpoch, loadAttempt, restartCount, terminalErr,
			)
			go h.logBackendReport(fmt.Errorf("load %s: %w", v.ModelID, terminalErr), requestEpoch, reservation)
			return
		}
		for {
			restartCount = incrementRecoveryCounter(restartCount)
			nextLoadAttempt := incrementRecoveryCounter(loadAttempt)
			if !h.prepareAdapterRecoveryRestart(recovery, requestEpoch, nextLoadAttempt, restartCount) {
				h.abandonAdapterRecovery(recovery, requestEpoch)
				return
			}
			traceAdapterRecovery(v.ID, "restart_reinit", "started", nextLoadAttempt, restartCount, requestEpoch, 0, "webgpu_adapter_unavailable")
			if !waitAdapterRecovery(recovery, restartCount) {
				h.abandonAdapterRecovery(recovery, requestEpoch)
				return
			}

			_, restartErr := h.restartEngineWindowForAdapterRecovery(requestEpoch, reservation, recovery)
			newEpoch := h.engineEpoch.Load()
			if lifecycleCancelled(stop) {
				h.abandonAdapterRecovery(recovery, requestEpoch)
				return
			}

			// A recovery owns either the still-current epoch (restart failed
			// before increment) or exactly E+1. It must never adopt E+N from an
			// unrelated restart or write state into that superseding lifecycle.
			if newEpoch != requestEpoch && newEpoch != requestEpoch+1 {
				traceAdapterRecovery(v.ID, "restart_reinit", "failed", nextLoadAttempt, restartCount, requestEpoch, newEpoch, "restart_superseded")
				h.abandonAdapterRecovery(recovery, requestEpoch)
				return
			}
			ownedEpoch := requestEpoch
			if newEpoch == requestEpoch+1 {
				ownedEpoch = newEpoch
			}
			if restartErr != nil {
				failureCategory, _ := hostedRestartFailureInfo(restartErr)
				wrapped := fmt.Errorf("WaveCut engine reinitialization failed during WebGPU adapter recovery: %w", restartErr)
				if h.failAdapterRecovery(recovery, wrapped, ownedEpoch, "restart_reinit", nextLoadAttempt, restartCount) {
					traceAdapterRecovery(v.ID, "restart_reinit", "failed", nextLoadAttempt, restartCount, requestEpoch, newEpoch, failureCategory)
				}
				return
			}
			if newEpoch == requestEpoch+1 && h.resumeAdapterRecoveryAfterRestart(recovery, requestEpoch, newEpoch, nextLoadAttempt, restartCount) {
				traceAdapterRecovery(v.ID, "restart_reinit", "reinitialized", nextLoadAttempt, restartCount, requestEpoch, newEpoch, "webgpu_adapter_unavailable")
				epoch = newEpoch
				loadAttempt = nextLoadAttempt
				phase = "restart_reinit"
				break
			}

			settleErr := errors.New("WaveCut engine replacement did not settle on the expected fresh probe-free epoch")
			if h.failAdapterRecovery(recovery, settleErr, ownedEpoch, "restart_reinit", nextLoadAttempt, restartCount) {
				traceAdapterRecovery(v.ID, "restart_reinit", "failed", nextLoadAttempt, restartCount, requestEpoch, newEpoch, "restart_not_ready")
			}
			return
		}
	}
}

func hostedLoadedContext(raw json.RawMessage) int {
	var result struct {
		Context struct {
			Size int `json:"size"`
		} `json:"context"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Context.Size <= 0 {
		return 0
	}
	return result.Context.Size
}

// logLoaded records the observed engine parameters — the first thing to read
// when diagnosing a foreign machine (backend, wasm flavor, real KV size).
func (h *BuiltinHost) logLoaded(v hostedVariant, raw json.RawMessage) {
	var res struct {
		Backend string `json:"backend"`
		Gate    struct {
			SelectedExecutionMode string `json:"selectedExecutionMode"`
			Adapter               struct {
				Attempts  int `json:"attempts"`
				ElapsedMS int `json:"elapsedMs"`
			} `json:"adapter"`
		} `json:"gate"`
		Context struct {
			Size int `json:"size"`
		} `json:"context"`
		Tuning struct {
			Observed struct {
				NBatch        int    `json:"nBatch"`
				NUbatch       int    `json:"nUbatch"`
				KvBufferBytes *int64 `json:"kvBufferBytes"`
				WasmFlavor    string `json:"wasmFlavor"`
			} `json:"observed"`
		} `json:"tuning"`
		BackendReport struct {
			OpsOnCPU     int `json:"opsOnCpu"`
			NGraphSplits int `json:"nGraphSplits"`
			LayersGPU    *struct {
				Offloaded int `json:"offloaded"`
				Total     int `json:"total"`
			} `json:"layersGpu"`
		} `json:"backendReport"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return
	}
	kv := int64(0)
	if res.Tuning.Observed.KvBufferBytes != nil {
		kv = *res.Tuning.Observed.KvBufferBytes
	}
	adapterAttempts, adapterElapsedMS := res.Gate.Adapter.Attempts, res.Gate.Adapter.ElapsedMS
	if !validHostedAdapterAcquisitionEvidence(adapterAttempts, adapterElapsedMS) {
		adapterAttempts, adapterElapsedMS = 0, 0
	}
	layers := "unknown"
	if res.BackendReport.LayersGPU != nil {
		layers = fmt.Sprintf("%d/%d", res.BackendReport.LayersGPU.Offloaded, res.BackendReport.LayersGPU.Total)
	}
	log.Printf("builtin engine loaded: %s backend=%s precision=%s placement=%s gpu_layers=%s cpu_ops=%d graph_splits=%d wasm=%s ctx=%d batches=%d/%d kv=%.2fGB adapter_attempts=%d adapter_elapsed_ms=%d",
		v.ModelID, res.Backend, res.Gate.SelectedExecutionMode, engineFallbackModeName(h.engineFallbackMode.Load()),
		layers, res.BackendReport.OpsOnCPU, res.BackendReport.NGraphSplits, res.Tuning.Observed.WasmFlavor, res.Context.Size,
		res.Tuning.Observed.NBatch, res.Tuning.Observed.NUbatch, float64(kv)/(1<<30),
		adapterAttempts, adapterElapsedMS)
}

// logBackendReport pulls the crashed worker's native log digest so foreign
// machines leave actionable evidence in multistor/runtime/logs/multidex-app.log.
func (h *BuiltinHost) logBackendReport(cause error, epoch uint64, reservation *engineReservation) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if reservation != nil {
		ctx = withEngineReservation(ctx, reservation)
	}
	raw, err := h.requestForEpoch(ctx, epoch, "backendReport", map[string]interface{}{}, nil)
	if err != nil {
		log.Printf("builtin engine failure (%v); backend report unavailable: %v", cause, err)
		return
	}
	log.Printf("builtin engine failure (%v); backend report: %s", cause, raw)
}

// engineWindowSpawner marks processes able to host the engine window: the
// desktop app and the diagnostic harness opt in; the headless server must
// never respawn itself with --builtin-engine-host (it would just start
// another server).
var (
	engineWindowSpawner           atomic.Bool
	engineWindowUnavailableReason atomic.Value // stores string
)

// EnableEngineWindowSpawner opts this process into spawning the engine
// window subprocess. Call it from binaries that handle the
// --builtin-engine-host flag.
func EnableEngineWindowSpawner() {
	engineWindowUnavailableReason.Store("")
	engineWindowSpawner.Store(true)
}

// DisableEngineWindowSpawner prevents spawning the engine window subprocess
// (for example, when the desktop host fell back to the system browser because
// no native WebView runtime is available) and records the reason reported to
// callers.
func DisableEngineWindowSpawner(reason string) {
	engineWindowUnavailableReason.Store(strings.TrimSpace(reason))
	engineWindowSpawner.Store(false)
}

// StartEngineWindow spawns the dedicated engine window subprocess (own
// process: webview event loops want their own main thread).
func (h *BuiltinHost) StartEngineWindow() error {
	return h.startEngineWindowOwned(nil)
}

func (h *BuiltinHost) startEngineWindowOwned(reservation *engineReservation) error {
	if err := h.passEngineStartGate(); err != nil {
		return err
	}
	release, admissionErr := h.admitEngineOperation(reservation)
	if admissionErr != nil {
		return admissionErr
	}
	defer release()
	if !engineWindowSpawner.Load() {
		if reason, _ := engineWindowUnavailableReason.Load().(string); reason != "" {
			return errors.New(reason)
		}
		return errors.New("the built-in engine window requires the desktop app (multidex-app)")
	}
	expected := h.engineEpoch.Load()
	stopGen := h.stopGen.Load()
	h.engineLifecycleMu.Lock()
	defer h.engineLifecycleMu.Unlock()
	if h.stopGen.Load() != stopGen {
		return context.Canceled
	}
	h.mu.Lock()
	if h.engineProc != nil || h.connected {
		h.mu.Unlock()
		return nil
	}
	if h.engineEpoch.Load() != expected {
		h.mu.Unlock()
		return errors.New("built-in engine start was superseded")
	}
	h.mu.Unlock()
	url, err := h.Start()
	if err != nil {
		return err
	}
	h.mu.Lock()
	epoch := h.engineEpoch.Add(1)
	h.connected = false
	h.connectedEpoch = 0
	h.helloEpoch = 0
	h.sseGen++
	h.mu.Unlock()
	h.failPending(errors.New("Built-in engine process is starting"))
	h.drainCommands()
	h.normalizeEngineState(epoch)
	h.mu.Lock()
	h.startError = ""
	h.mu.Unlock()
	return h.spawnEngineWindowLocked(url, epoch)
}

func (h *BuiltinHost) spawnEngineWindowLocked(url string, epoch uint64) (spawnErr error) {
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.engineEpoch.Load() != epoch {
			return
		}
		if spawnErr != nil {
			if !errors.Is(spawnErr, context.Canceled) {
				h.startError = boundHostedEngineText(spawnErr.Error(), hostedEngineErrorMessageCap)
			}
			return
		}
	}()
	windowURL := fmt.Sprintf("%s/?boot=%s&epoch=%d", url, h.bootID, epoch)
	mode := h.engineFallbackMode.Load()
	pageMode := engineFallbackModeName(mode)
	if mode == engineFallbackAuto {
		pageMode = "fp16-gpu"
	}
	windowURL += "&engine_mode=" + pageMode
	forceF32 := mode == engineFallbackFP32GPU || mode == engineFallbackFP32Hybrid || mode == engineFallbackAutoFP32GPU || mode == engineFallbackAutoFP32Hybrid
	h.debugForceF32.Store(forceF32)
	if forceF32 {
		windowURL += "&debug_f32=1"
	}
	var cmd *exec.Cmd
	requireIsolatedProfile := false
	if h.engineCommand != nil {
		cmd = h.engineCommand(windowURL)
	} else {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd = exec.Command(exe, engineprofile.HostFlag, windowURL)
		cmd.Env = append(os.Environ(), engineprofile.LifetimePipeEnv+"=1")
		requireIsolatedProfile = true
	}
	if err := configureEngineWindowProc(cmd, requireIsolatedProfile); err != nil {
		if requireIsolatedProfile {
			// The isolated WebView2 profile the engine child needs is prepared
			// by the desktop window only; --server and --console never set one
			// up, so every spawn attempted from them lands here. Name the mode
			// limitation: the bare environment-variable complaint travels to a
			// panel toast and to the TUI, where it reads as a misconfiguration
			// the user could fix, and it cannot be.
			return fmt.Errorf(
				"the built-in engine window requires the desktop app window, which owns its isolated WebView2 profile (not multidex-app --server/--console): %w",
				err,
			)
		}
		return err
	}
	if requireIsolatedProfile {
		finalizedArgs, err := engineprofile.FinalizeHostArgs(cmd.Args, configuredEngineWindowProfile(cmd))
		if err != nil {
			return fmt.Errorf("bind built-in engine WebView2 profile to child command: %w", err)
		}
		cmd.Args = finalizedArgs
		if err := waitEngineProfileRelease(
			configuredEngineWindowProfile(cmd),
			h.lifecycleSignal(),
			hostedEngineProfileHandoffTimeout,
		); err != nil {
			return err
		}
	}
	var shutdownPipe io.WriteCloser
	for _, entry := range cmd.Env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, engineprofile.LifetimePipeEnv) && value == "1" {
			var err error
			shutdownPipe, err = cmd.StdinPipe()
			if err != nil {
				return fmt.Errorf("create built-in engine lifetime pipe: %w", err)
			}
			break
		}
	}
	defer func() {
		if spawnErr != nil && shutdownPipe != nil {
			_ = shutdownPipe.Close()
		}
	}()
	stderr := &engineDiagnosticTail{}
	if cmd.Stderr == nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = io.MultiWriter(cmd.Stderr, stderr)
	}
	// A browser descendant may inherit stderr. Its open pipe must not prevent
	// observing the owned host's exit and completing the process handoff.
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	guard, err := attachAgentCommandProcess(cmd.Process)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("guard built-in engine process: %w", err)
	}
	if err := resumeEngineWindowProcess(cmd); err != nil {
		_ = guard.terminateAndWait(5 * time.Second)
		_ = cmd.Wait()
		_ = guard.close()
		return fmt.Errorf("resume guarded built-in engine process: %w", err)
	}
	proc := &engineWindowProcess{cmd: cmd, guard: guard, done: make(chan struct{}), epoch: epoch, shutdownPipe: shutdownPipe, stderr: stderr}
	h.mu.Lock()
	if h.engineEpoch.Load() != epoch || h.engineProc != nil {
		h.mu.Unlock()
		_ = guard.terminateAndWait(5 * time.Second)
		_ = cmd.Wait()
		_ = guard.close()
		return errors.New("built-in engine spawn was superseded")
	}
	h.engineProc = proc
	// Clear the preceding startup failure before Wait can publish an early
	// child exit. A deferred success cleanup would erase that newer failure.
	h.startError = ""
	h.mu.Unlock()
	go h.waitEngineWindow(proc)
	return nil
}

// DebugSetForceF32 controls an in-memory diagnostic launch mode. It is never
// persisted and is reachable only through the opt-in debug listener.
func (h *BuiltinHost) DebugSetForceF32(enabled bool) {
	if enabled {
		h.DebugSetEngineFallbackMode("fp32-hybrid")
		return
	}
	h.DebugSetEngineFallbackMode("auto")
}

func (h *BuiltinHost) DebugForceF32() bool { return h.debugForceF32.Load() }

func (h *BuiltinHost) DebugSetEngineFallbackMode(mode string) bool {
	var value int32
	switch mode {
	case "auto":
		value = engineFallbackAuto
	case "fp16-gpu":
		value = engineFallbackFP16GPU
	case "fp32-gpu":
		value = engineFallbackFP32GPU
	case "fp32-hybrid":
		value = engineFallbackFP32Hybrid
	case "auto-no-f16":
		value = engineFallbackAutoNoF16
	default:
		return false
	}
	h.engineFallbackMode.Store(value)
	h.debugForceF32.Store(value == engineFallbackFP32GPU || value == engineFallbackFP32Hybrid)
	return true
}

func (h *BuiltinHost) DebugEngineFallbackMode() string {
	return engineFallbackModeName(h.engineFallbackMode.Load())
}

func (h *BuiltinHost) waitEngineWindow(proc *engineWindowProcess) {
	proc.waitErr = proc.cmd.Wait()
	if proc.shutdownPipe != nil {
		_ = proc.shutdownPipe.Close()
		// Controller.Close starts asynchronous browser/profile teardown. Do
		// not immediately kill the browser by closing its KILL_ON_JOB_CLOSE
		// Job when the native UI host has just exited normally.
		if drain, ok := proc.guard.(interface{ waitForExit(time.Duration) error }); ok {
			if err := drain.waitForExit(3 * time.Second); err != nil {
				log.Printf("builtin engine browser cleanup: %v; forcing owned cohort cleanup", err)
				_ = proc.guard.terminateAndWait(2 * time.Second)
			}
		}
	}
	_ = proc.guard.close()
	h.recordEngineWindowExit(proc)
	close(proc.done)
}

func (h *BuiltinHost) recordEngineWindowExit(proc *engineWindowProcess) {
	exited := &engineProcessExitError{cause: proc.waitErr}
	h.mu.Lock()
	same := h.engineProc == proc
	current := h.engineEpoch.Load() == proc.epoch
	if same {
		h.engineProc = nil
	}
	if same && current {
		h.connected = false
		h.connectedEpoch = 0
		h.helloEpoch = 0
		h.sseGen++
		h.startError = exited.Error()
	}
	h.mu.Unlock()
	if same && current {
		// Wait may invalidate the SSE connection before its deferred cleanup.
		// In that ordering the stream is stale and cannot demote a resident
		// model. Do it here too, before resolving any outstanding calls.
		h.loadMu.Lock()
		if h.epochCurrent(proc.epoch) && h.probeEpoch == proc.epoch {
			if vs := h.vstate[h.active]; vs != nil && (vs.State == "loaded" || vs.State == "loading") {
				variantID := h.active
				attempt, restarts := uint64(1), uint64(0)
				if vs.Recovery != nil {
					attempt, restarts = uint64(vs.Recovery.LoadAttempt), uint64(vs.Recovery.RestartCount)
				}
				vs.LoadedContext, vs.LoadedContextAtMS, vs.LoadedContextEpoch = 0, 0, 0
				h.setVariantFlowErrorLocked(variantID, exited, proc.epoch, "load", attempt, restarts)
				// Terminal status exposes Retry immediately. Release the old
				// recovery owner before a retry can create a replacement epoch;
				// otherwise its late callback cannot clear the stale owner.
				if h.adapterRecovery != nil && h.adapterRecovery.variantID == variantID {
					h.adapterRecovery = nil
				}
			}
		}
		h.loadMu.Unlock()
		h.failPendingEpoch(proc.epoch, exited)
		log.Printf("builtin engine process stopped: epoch=%d error=%q stderr_tail=%q", proc.epoch, exited.Error(), proc.stderr.text())
	}
}

func (h *BuiltinHost) stopEngineWindowProcess(proc *engineWindowProcess, timeout time.Duration) error {
	if proc == nil {
		return nil
	}
	if proc.shutdownPipe != nil {
		_ = proc.shutdownPipe.Close()
		grace := time.NewTimer(timeout)
		select {
		case <-proc.done:
			grace.Stop()
			return nil
		case <-grace.C:
			log.Printf("builtin engine graceful close exceeded %s; forcing owned cohort cleanup", timeout)
		}
	}
	stopErr := proc.guard.terminateAndWait(timeout)
	if stopErr != nil {
		// Closing the per-process Windows Job is the hard kill-on-close
		// backstop; Process.Kill covers a direct child if group termination
		// failed on another platform. cmd.Wait remains owned by exactly one
		// waitEngineWindow goroutine.
		_ = proc.guard.close()
		_ = proc.cmd.Process.Kill()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-proc.done:
		return nil
	case <-timer.C:
		_ = proc.guard.close()
		_ = proc.cmd.Process.Kill()
	}
	final := time.NewTimer(2 * time.Second)
	defer final.Stop()
	select {
	case <-proc.done:
		return nil
	case <-final.C:
		if stopErr != nil {
			return fmt.Errorf("terminate engine process: %w (process was not reaped)", stopErr)
		}
		return errors.New("engine process was not reaped after forced termination")
	}
}

func (h *BuiltinHost) normalizeEngineState(epoch uint64) {
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	resumed := h.restartResumeVariant
	h.restartResumeVariant = ""
	for _, variant := range h.variants {
		state := h.vstate[variant.ID]
		if state == nil {
			state = &hostedVariantState{}
			h.vstate[variant.ID] = state
		}
		if state.Recovery == nil || state.Recovery.Outcome != "failed" {
			state.clearFailure()
			// The category/requirement pair belongs to the error message it
			// explains; keeping it after the error is wiped left the panel
			// showing a failure explanation for a variant back at idle.
		}
		// A running recovery is owned by a flow. Only the adapter recovery and
		// the precision fallback continue on the replacement epoch; any other
		// flow died with the old epoch and can no longer finish or fail its
		// recovery, which would leave the panel on fake progress forever.
		owned := variant.ID == resumed || (h.adapterRecovery != nil && h.adapterRecovery.variantID == variant.ID)
		if state.Recovery != nil && state.Recovery.Outcome == "running" && !owned {
			state.Recovery = nil
		}
		if state.Downloaded {
			state.markDownloaded()
			state.LoadedBytes = variant.Bytes
			state.TotalBytes = variant.Bytes
		} else {
			state.State = "idle"
			state.Progress = 0
			state.LoadedBytes = 0
			state.TotalBytes = 0
		}
	}
	h.active = ""
	h.busy = map[string]bool{}
	h.probing = map[string]bool{}
	h.unloading = map[string]bool{}
	h.probeEpoch = epoch
	h.probeFinished = map[string]bool{}
	if h.probeSuppressNext {
		for _, variant := range h.variants {
			h.probeFinished[variant.ID] = true
		}
		h.probeSuppressNext = false
	}
	h.probeRunning = false
	h.probeBlocked = false
}

func (h *BuiltinHost) RestartEngineWindow() (bool, error) {
	h.loadMu.Lock()
	recovering := h.adapterRecovery != nil
	h.loadMu.Unlock()
	if recovering {
		return false, errors.New("built-in engine adapter recovery is already restarting the worker")
	}
	return h.restartEngineWindowForEpochOwned(h.engineEpoch.Load(), nil)
}

func (h *BuiltinHost) restartEngineWindowForEpoch(expected uint64) (bool, error) {
	return h.restartEngineWindowForEpochOwned(expected, nil)
}

func (h *BuiltinHost) restartEngineWindowForEpochOwned(expected uint64, reservation *engineReservation) (bool, error) {
	return h.restartEngineWindowForEpochOwner(expected, reservation, nil)
}

func (h *BuiltinHost) restartEngineWindowForAdapterRecovery(
	expected uint64,
	reservation *engineReservation,
	owner *hostedAdapterRecoveryFlow,
) (bool, error) {
	return h.restartEngineWindowForEpochOwner(expected, reservation, owner)
}

func (h *BuiltinHost) restartEngineWindowForEpochOwner(
	expected uint64,
	reservation *engineReservation,
	owner *hostedAdapterRecoveryFlow,
) (bool, error) {
	// Every production restart path (manual, recovery and debug A/B) can become
	// a fresh process spawn when no page is alive. Keep the same fail-closed
	// boundary as StartEngineWindow before starting the relay server or touching
	// the engine process/profile.
	if err := h.passEngineStartGate(); err != nil {
		return false, err
	}
	if owner != nil && lifecycleCancelled(owner.stop) {
		return false, context.Canceled
	}
	h.loadMu.Lock()
	activeRecovery := h.adapterRecovery
	h.loadMu.Unlock()
	if activeRecovery != nil && activeRecovery != owner {
		return false, errors.New("built-in engine restart is blocked by adapter recovery")
	}
	if owner != nil && activeRecovery != owner {
		return false, errors.New("built-in engine adapter recovery was superseded")
	}

	release, admissionErr := h.admitEngineOperation(reservation)
	if admissionErr != nil {
		return false, admissionErr
	}
	defer release()
	// Deterministic in-process tests do not own an engine subprocess. Keep the
	// old relay reload only for that harness; desktop/debug always take the
	// managed full-process path below.
	if !engineWindowSpawner.Load() {
		return h.restartEngineWindowLegacyOwned(reservation)
	}

	h.mu.Lock()
	if call := h.restartCall; call != nil {
		if owner != nil && call.owner != owner {
			h.mu.Unlock()
			return false, errors.New("built-in engine restart is owned by another lifecycle flow")
		}
		h.mu.Unlock()
		<-call.done
		return call.restarted, call.err
	}
	if h.engineEpoch.Load() != expected {
		h.mu.Unlock()
		return false, errors.New("built-in engine epoch changed before restart")
	}
	call := &engineRestartCall{done: make(chan struct{}), owner: owner}
	h.restartCall = call
	h.mu.Unlock()

	var ownerStop <-chan struct{}
	if owner != nil {
		ownerStop = owner.stop
	}
	call.restarted, call.err = h.restartEngineWindowManaged(expected, ownerStop)
	h.mu.Lock()
	if h.restartCall == call {
		h.restartCall = nil
	}
	close(call.done)
	h.mu.Unlock()
	return call.restarted, call.err
}

func (h *BuiltinHost) restartEngineWindowManaged(expected uint64, ownerStop <-chan struct{}) (bool, error) {
	h.engineLifecycleMu.Lock()
	defer h.engineLifecycleMu.Unlock()
	if lifecycleCancelled(ownerStop) {
		return false, context.Canceled
	}
	if !h.epochCurrent(expected) {
		return false, errors.New("built-in engine restart was superseded")
	}
	if _, err := h.Start(); err != nil {
		return false, err
	}
	stop := ownerStop
	if stop == nil {
		stop = h.lifecycleSignal()
	}
	if lifecycleCancelled(stop) {
		return false, context.Canceled
	}

	h.mu.Lock()
	proc := h.engineProc
	restarted := proc != nil || h.connected
	epoch := h.engineEpoch.Add(1)
	h.restarting = true
	h.connected = false
	h.connectedEpoch = 0
	h.helloEpoch = 0
	h.sseGen++
	h.mu.Unlock()
	h.failPending(errors.New("Generation stopped: the built-in engine is restarting"))
	h.drainCommands()
	h.normalizeEngineState(epoch)

	if proc != nil {
		if err := h.stopEngineWindowProcess(proc, 5*time.Second); err != nil {
			h.finishEngineRestart(epoch)
			return restarted, fmt.Errorf("terminate old built-in engine process: %w", err)
		}
	}
	if lifecycleCancelled(stop) {
		h.finishEngineRestart(epoch)
		return restarted, context.Canceled
	}

	if err := h.spawnEngineWindowLocked(h.BaseURL(), epoch); err != nil {
		h.finishEngineRestart(epoch)
		return restarted, err
	}
	deadline := time.NewTimer(30 * time.Second)
	poll := time.NewTicker(25 * time.Millisecond)
	defer deadline.Stop()
	defer poll.Stop()
	for {
		h.mu.Lock()
		epochNow := h.engineEpoch.Load()
		ready := epochNow == epoch && h.connected && h.connectedEpoch == epoch && h.helloEpoch == epoch
		h.mu.Unlock()
		if ready {
			h.finishEngineRestart(epoch)
			return restarted, nil
		}
		if epochNow != epoch {
			h.finishEngineRestart(epoch)
			return restarted, context.Canceled
		}
		select {
		case <-stop:
			h.finishEngineRestart(epoch)
			return restarted, context.Canceled
		case <-deadline.C:
			h.finishEngineRestart(epoch)
			return restarted, errors.New("timed out waiting for the restarted built-in engine process")
		case <-poll.C:
		}
	}
}

func (h *BuiltinHost) finishEngineRestart(epoch uint64) {
	h.mu.Lock()
	if h.engineEpoch.Load() == epoch {
		h.restarting = false
	}
	h.mu.Unlock()
}

// restartEngineWindowLegacyOwned resets the hosted worker through the same
// page-reload path used by crash recovery. The cached weights remain in OPFS,
// any active request is failed immediately, and a resident variant returns to
// the downloaded state. If no page is alive, restart has ordinary start
// semantics and launches the hidden engine window instead. The bool reports
// whether an already-connected page was reloaded (true) or started (false).
func (h *BuiltinHost) restartEngineWindowLegacyOwned(reservation *engineReservation) (bool, error) {
	if !h.PageConnected() {
		return false, h.startEngineWindowOwned(reservation)
	}

	command := hostedCommand{Kind: "reload", Epoch: h.engineEpoch.Load()}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case h.commands <- command:
	case <-timer.C:
		return true, errors.New("the built-in engine command queue is busy")
	}

	// Only a successfully queued reload owns the right to invalidate the
	// resident state. If the command queue is wedged, callers receive an error
	// while the active model and pending generation remain truthful and usable.
	h.abortPending("Generation stopped: the built-in engine is restarting")
	h.loadMu.Lock()
	if h.active != "" {
		if vs := h.vstate[h.active]; vs != nil {
			if vs.Downloaded || vs.State == "loaded" || vs.State == "loading" {
				vs.markDownloaded()
			} else {
				vs.State = "idle"
				vs.Progress = 0
				vs.clearFailure()
			}
		}
		h.active = ""
	}
	h.loadMu.Unlock()
	return true, nil
}

// StopEngineWindow stops the running built-in engine subprocess and cancels
// any active download, load, probe, recovery or queued start without recording
// a crash error. The loopback relay server stays ready for a later start.
func (h *BuiltinHost) StopEngineWindow() error {
	h.stopGen.Add(1)
	h.mu.Lock()
	h.engineEpoch.Add(1)
	h.mu.Unlock()

	h.engineLifecycleMu.Lock()
	defer h.engineLifecycleMu.Unlock()

	h.mu.Lock()
	epoch := h.engineEpoch.Add(1)
	proc := h.engineProc
	h.engineProc = nil
	h.restarting = true
	h.connected = false
	h.connectedEpoch = 0
	h.helloEpoch = 0
	h.sseGen++
	h.startError = ""
	h.mu.Unlock()

	h.loadMu.Lock()
	h.adapterRecovery = nil
	h.restartResumeVariant = ""
	h.probeRecoveryStarts = nil
	h.probeRecoveryRunning = false
	h.probeRecoveryEpoch = 0
	h.probeBlocked = false
	h.probeSuppressNext = false
	h.loadMu.Unlock()

	h.failPending(errors.New("Built-in engine stopped by user"))
	h.drainCommands()
	h.normalizeEngineState(epoch)
	h.loadMu.Lock()
	for _, variant := range h.variants {
		if vs := h.vstate[variant.ID]; vs != nil {
			vs.clearFailure()
			vs.Recovery = nil
		}
	}
	h.loadMu.Unlock()

	var stopErr error
	if proc != nil {
		stopErr = h.stopEngineWindowProcess(proc, 5*time.Second)
	}
	h.mu.Lock()
	if h.engineEpoch.Load() == epoch {
		h.restarting = false
		if stopErr == nil {
			h.startError = ""
		}
	}
	h.mu.Unlock()
	if stopErr != nil {
		log.Printf("builtin engine stop: %v", stopErr)
	} else {
		log.Printf("builtin engine stopped by user")
	}
	return stopErr
}

// StartVariantWhenConnected waits for the engine page to boot (the window
// spawn takes seconds) and then starts the variant flow. On timeout the
// variant is marked errored so the panel surfaces the failure instead of
// silently falling back to idle.
func (h *BuiltinHost) StartVariantWhenConnected(variantID string, timeout time.Duration) {
	stopGen := h.stopGen.Load()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.stopGen.Load() != stopGen {
			return
		}
		if h.PageConnected() {
			if h.stopGen.Load() != stopGen {
				return
			}
			if err := h.StartVariant(variantID); err != nil {
				log.Printf("builtin engine variant start rejected: %v", err)
			}
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	if h.stopGen.Load() != stopGen {
		return
	}
	log.Printf("builtin engine window did not connect within %s", timeout)
	h.loadMu.Lock()
	defer h.loadMu.Unlock()
	if vs := h.vstate[h.variant(variantID).ID]; vs != nil && vs.State == "idle" {
		vs.State = "error"
		vs.Error = fmt.Sprintf("engine window did not connect within %s", timeout)
	}
}

// ── Host page ────────────────────────────────────────────────────────────────

func (h *BuiltinHost) handleHostPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprint(w, hostedEnginePage)
}

// hostedEnginePage is a deliberately dumb relay: worker ⇄ HTTP. All protocol
// intelligence lives on the Go side.
const hostedEnginePage = `<!doctype html>
<meta charset="utf-8">
<title>Multidex — Built-in AI engine</title>
<style>body{background:#060a12;color:#9fb6d9;font:13px/1.5 system-ui;margin:24px}</style>
<div id="s">starting…</div>
<script type="module">
const say = (m) => { document.getElementById('s').textContent = m; };
// boot identifies the Multidex process that spawned this window; every
// engine endpoint requires it, so a window orphaned by a dead parent gets
// 410 from the next instance on the same fixed port instead of hijacking
// its stream.
const boot = new URLSearchParams(location.search).get('boot') || '';
const epoch = new URLSearchParams(location.search).get('epoch') || '';
const query = new URLSearchParams();
if (boot) query.set('boot', boot);
if (epoch) query.set('epoch', epoch);
const q = query.size ? ('?' + query.toString()) : '';
const post = (body) => fetch('/engine/result' + q, {
  method: 'POST',
  headers: { 'content-type': 'application/json' },
  body: JSON.stringify(body),
}).catch(() => {});

// The hello unlocks readiness on the Go side (helloEpoch). A swallowed
// failure would wedge this epoch forever: SSE would connect fine, yet every
// request would answer "page is not connected" with no repair path. Retry
// until one POST provably lands; a 4xx means a successor instance owns the
// port and this page is already condemned, so stop. reassert marks a repeat
// from the SAME live worker (an SSE reopen): it refreshes the epoch mark but
// must not demote the resident model the way a fresh worker's hello does.
const hello = async (reassert) => {
  for (;;) {
    try {
      const res = await fetch('/engine/result' + q, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ kind: 'hello', webgpu: Boolean(navigator.gpu), reassert: Boolean(reassert) }),
      });
      if (res.ok) return true;
      if (res.status >= 400 && res.status < 500) { say('hello rejected (' + res.status + ') — stale page'); return false; }
    } catch (_) {}
    await new Promise((r) => setTimeout(r, 250));
  }
};

const info = await (await fetch('/engine/info' + q)).json();
const worker = new Worker(info.worker, { type: 'module', name: 'bonsai-browser-engine' });
worker.onmessage = (e) => { post({ message: e.data }); };
worker.onerror = (e) => { say('worker error: ' + (e.message || 'unknown')); };

if (await hello()) {
  say(navigator.gpu ? 'engine relay online (WebGPU available)' : 'engine relay online — WebGPU is NOT available in this WebView');
}

const pruneOpfsCache = async (payload) => {
  const requestId = payload?.requestId;
  const respond = (ok, result, error) => post({
    message: { type: 'response', requestId, method: 'pruneOpfsCache', ok, ...(ok ? { result } : { error }) },
  });
  try {
    const keepKeys = payload?.params?.keepKeys;
    if (!Array.isArray(keepKeys) || keepKeys.length === 0 || !navigator.storage?.getDirectory) {
      respond(true, { deleted: 0, deletedBytes: 0 });
      return;
    }
    const keep = new Set(keepKeys);
    const root = await navigator.storage.getDirectory();
    let dir;
    try { dir = await root.getDirectoryHandle('cache'); } catch (e) {
      if (e?.name === 'NotFoundError') { respond(true, { deleted: 0, deletedBytes: 0 }); return; }
      throw e;
    }
    const ggufEntry = /^(?:__metadata__)?([0-9a-f]{40}_.+\.gguf)$/i;
    const doomed = [];
    for await (const [name, handle] of dir.entries()) {
      if (handle.kind !== 'file') continue;
      const match = ggufEntry.exec(name);
      if (!match || keep.has(match[1])) continue;
      doomed.push({ name, handle });
    }
    let deleted = 0, deletedBytes = 0;
    for (const item of doomed) {
      try {
        const file = await item.handle.getFile();
        deletedBytes += Number(file?.size) || 0;
      } catch (_) {}
      try {
        await dir.removeEntry(item.name);
        deleted++;
      } catch (e) {
        if (e?.name !== 'NotFoundError') throw e;
      }
    }
    respond(true, { deleted, deletedBytes });
  } catch (err) {
    respond(false, null, { code: 'OPFS_PRUNE_FAILED', message: String(err?.message || err) });
  }
};

const events = new EventSource('/engine/events' + q);
// Re-assert the hello on every stream (re)open: it heals any ordering where
// the stream connected but the hello's epoch mark was lost, without touching
// the resident model (same live worker).
events.onopen = () => { void hello(true); };
events.onmessage = (e) => {
  try {
    const cmd = JSON.parse(e.data);
    if (cmd.kind === 'engine' && cmd.payload) {
      if (cmd.payload.method === 'pruneOpfsCache') void pruneOpfsCache(cmd.payload);
      else worker.postMessage(cmd.payload);
    }
    // Crash recovery: a fresh page brings a fresh worker + wasm runtime.
    else if (cmd.kind === 'reload') location.reload();
  } catch (_) { /* ignore malformed */ }
};
events.onerror = () => say('link to Multidex lost — retrying…');
</script>`

// ── ChatProvider over the hosted engine ──────────────────────────────────────

type hostedChatProvider struct {
	dispatchRecorder
	host    *BuiltinHost
	variant hostedVariant

	progressMu sync.Mutex
	progress   func(GenerationProgress)
	reasoning  func(string)
}

// waitLoaded polls until this provider's variant is resident again (used by
// the transparent post-wedge retry) or the deadline/ctx expires.
func (p *hostedChatProvider) waitLoaded(ctx context.Context, patience time.Duration) bool {
	deadline := time.Now().Add(patience)
	for time.Now().Before(deadline) {
		if p.host.VariantLoaded(p.variant.ID) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
	return false
}

// setProgressSink implements progressReporter: the engine's per-token
// timings pipeline (usePerTokenTimings, always on for the JSPI flavor the
// desktop host embeds) reports real prefill progress and phase rates.
func (p *hostedChatProvider) setProgressSink(sink func(GenerationProgress)) {
	p.progressMu.Lock()
	p.progress = sink
	p.progressMu.Unlock()
}

// setReasoningSink implements reasoningReporter: the engine streams the
// hidden thinking text in reasoningDelta fields, and the panel renders it in
// the collapsed "Thinking…" spoiler.
func (p *hostedChatProvider) setReasoningSink(sink func(string)) {
	p.progressMu.Lock()
	p.reasoning = sink
	p.progressMu.Unlock()
}

// reportReasoning forwards one hidden-thinking chunk to the installed sink.
func (p *hostedChatProvider) reportReasoning(text string) {
	p.progressMu.Lock()
	sink := p.reasoning
	p.progressMu.Unlock()
	if sink != nil {
		sink(text)
	}
}

// reportProgress folds one engine "generation" event into the sink.
func (p *hostedChatProvider) reportProgress(event map[string]interface{}, separateCachedTokens bool) {
	phase, _ := event["phase"].(string)
	p.progressMu.Lock()
	sink := p.progress
	p.progressMu.Unlock()
	if sink == nil {
		return
	}
	if phase != "prefill" && phase != "decode" {
		return
	}
	gp := GenerationProgress{Phase: phase}
	if v, ok := event["promptProcessed"].(float64); ok {
		gp.PromptProcessed = int(v)
	}
	if v, ok := event["promptTotal"].(float64); ok {
		gp.PromptTotal = int(v)
	}
	if v, ok := event["promptCached"].(float64); ok {
		gp.PromptCached = int(v)
	}
	if v, ok := event["promptPrepared"].(float64); ok && phase == "prefill" {
		gp.PromptPrepared = min(max(0, int(v)), max(0, gp.PromptCached))
	}
	// Qualified JSPI decode events use native prompt_n (evaluated tokens),
	// whereas prefill progress already includes cached tokens. Keep full
	// prompt occupancy stable across the phase transition; never add twice.
	if separateCachedTokens && phase == "decode" {
		gp.PromptProcessed += gp.PromptCached
		gp.PromptTotal += gp.PromptCached
	}
	if v, ok := event["completionTokens"].(float64); ok {
		gp.CompletionTokens = int(v)
	}
	if v, ok := event["final"].(bool); ok {
		gp.Final = v
	}
	rateKey := "promptTokensPerSecond"
	if phase == "decode" {
		rateKey = "decodeTokensPerSecond"
	}
	if v, ok := event[rateKey].(float64); ok && v >= 0 {
		gp.TokensPerSecond = v
	}
	sink(gp)
}

// reportHostPhase publishes a host-side phase with no engine counters.
func (p *hostedChatProvider) reportHostPhase(phase string) {
	p.progressMu.Lock()
	sink := p.progress
	p.progressMu.Unlock()
	if sink != nil {
		sink(GenerationProgress{Phase: phase})
	}
}

// residentError is the guidance for a call whose variant is not the resident
// one: a dead engine makes the model unavailable until it is started again, a
// booting/idle one just needs patience (the panel shows the same split before
// a message ever reaches this fallback).
func (p *hostedChatProvider) residentError() error {
	if p.host.VariantLoaded(p.variant.ID) {
		return nil
	}
	if !p.host.PageConnected() {
		return p.unavailable(BuiltinUnavailableNotConnected, errHostedPageNotConnected)
	}
	return fmt.Errorf("%s is not loaded yet — wait for the engine to finish initializing, then load the model into the GPU", p.variant.Label)
}

func (p *hostedChatProvider) unavailable(reason string, cause error) *BuiltinUnavailableError {
	return &BuiltinUnavailableError{Provider: p.samplingProviderID(), Model: p.variant.Label, Reason: reason, Cause: cause}
}

// unavailableIfPageLost types a call that lost its engine page, before or
// during generation. The page is this call's only transport, so the call
// ends here: it is never handed to another endpoint. A Stop stays a Stop.
func (p *hostedChatProvider) unavailableIfPageLost(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || BuiltinUnavailableFromError(err) != nil {
		return err
	}
	switch {
	case errors.Is(err, errHostedPageDisconnected):
		return p.unavailable(BuiltinUnavailableDisconnected, err)
	case errors.Is(err, errHostedPageNotConnected):
		return p.unavailable(BuiltinUnavailableNotConnected, err)
	}
	return err
}

// acquireGenerationSlot waits, without a wall-clock bound, for this call's
// turn on the engine's single native slot. While it waits behind another
// conversation (or a memory/worker job) the call reports ProgressPhaseQueued,
// and clears it once dispatch begins. Stop (ctx cancellation) leaves the line
// without sending anything to the engine.
func (p *hostedChatProvider) acquireGenerationSlot(ctx context.Context) (func(), error) {
	var queuedAt time.Time
	release, queued, err := p.host.generationGate.acquire(ctx, func(position int) {
		queuedAt = time.Now()
		log.Printf("builtin generate: waiting for the native slot (%s, position %d)", p.variant.ID, position)
		p.reportHostPhase(ProgressPhaseQueued)
	})
	if err != nil {
		if queued {
			log.Printf("builtin generate: left the native slot queue after %s: %v", time.Since(queuedAt).Round(time.Millisecond), err)
		}
		return nil, err
	}
	if queued {
		log.Printf("builtin generate: native slot granted after %s (%s)", time.Since(queuedAt).Round(time.Millisecond), p.variant.ID)
		// The caller's deferred release is not registered yet: a panicking
		// progress sink here must still give the slot back.
		func() {
			defer func() {
				if r := recover(); r != nil {
					release()
					panic(r)
				}
			}()
			p.reportHostPhase("")
		}()
	}
	return release, nil
}

// newHostedVariantChatProvider binds chat to one weight build; generation is
// refused until that exact variant is the resident one.
func newHostedVariantChatProvider(host *BuiltinHost, variantID string) ChatProvider {
	return &hostedChatProvider{host: host, variant: host.variant(variantID)}
}

func (p *hostedChatProvider) Label() string { return p.variant.Label }

func (p *hostedChatProvider) samplingProviderID() string { return "builtin:" + p.variant.ID }

func (p *hostedChatProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletion(ctx, system, msgs, onDelta)
	return result.Text, err
}

func (p *hostedChatProvider) StreamProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletionProfile(ctx, system, msgs, profile, onDelta)
	return result.Text, err
}

func (p *hostedChatProvider) StreamCompletion(ctx context.Context, system string, msgs []Message, onDelta func(string)) (CompletionResult, error) {
	return p.StreamCompletionProfile(ctx, system, msgs, ProfileChat, onDelta)
}

func (p *hostedChatProvider) capacityForProfile(profile GenerationProfile) *CallCapacity {
	capacity := &CallCapacity{OutputCap: &TokenFact{Tokens: int64(p.variant.runtimeMaxTokens(profile)), Precision: "configured", Relation: "exact", Source: "bonsai.generate.maxTokens"}}
	epoch := p.host.engineEpoch.Load()
	p.host.mu.Lock()
	ready := p.host.connected && p.host.connectedEpoch == epoch && p.host.helloEpoch == epoch
	p.host.mu.Unlock()
	p.host.loadMu.Lock()
	state := p.host.vstate[p.variant.ID]
	if ready && p.host.active == p.variant.ID && state != nil && state.State == "loaded" && state.LoadedContext > 0 && state.LoadedContextAtMS > 0 && state.LoadedContextEpoch == epoch {
		observedAtMS := state.LoadedContextAtMS
		capacity.ContextWindow = &TokenFact{Tokens: int64(state.LoadedContext), Precision: "reported", Relation: "exact", Source: "bonsai.load.context.size", ObservedAtUnixMS: &observedAtMS}
	}
	p.host.loadMu.Unlock()
	return capacity
}

func (p *hostedChatProvider) StreamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error) {
	return p.streamCompletionProfile(ctx, system, msgs, profile, nil, onDelta)
}

func (p *hostedChatProvider) streamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, structured *StructuredOutput, onDelta func(string)) (CompletionResult, error) {
	result, err := p.generateOnPage(ctx, system, msgs, profile, structured, onDelta)
	return result, p.unavailableIfPageLost(ctx, err)
}

func (p *hostedChatProvider) generateOnPage(ctx context.Context, system string, msgs []Message, profile GenerationProfile, structured *StructuredOutput, onDelta func(string)) (CompletionResult, error) {
	if err := p.ValidateAttachments(ctx, messageAttachments(msgs)); err != nil {
		return CompletionResult{}, err
	}
	if err := p.residentError(); err != nil {
		return CompletionResult{}, err
	}
	prefixPolicy, prefixRequested := prefixCacheFromContext(ctx)
	if prefixRequested {
		if err := validatePrefixCache(prefixPolicy, system); err != nil {
			return CompletionResult{}, err
		}
	}
	// The worker has ONE native generation slot. Another conversation (or a
	// memory/worker job) that holds it is never cut short, so this call waits
	// its turn instead of bouncing ENGINE_BUSY into an error. The slot is held
	// for the whole call, including a transparent post-crash retry, and is
	// released on every return path — a panicking or early-returning holder
	// can never wedge the line.
	releaseSlot, err := p.acquireGenerationSlot(ctx)
	if err != nil {
		return CompletionResult{}, err
	}
	defer releaseSlot()
	// Everything below is (re)qualified only now that the slot is ours: a wait
	// may have outlived the resident model or its engine epoch, and the slot
	// bookkeeping (the post-Stop clean prefill, the prefix-cache bypass) must
	// reflect whatever the previous holder left behind.
	if err := p.residentError(); err != nil {
		return CompletionResult{}, err
	}
	requestEpoch := p.host.engineEpoch.Load()
	prefixSupported, qualificationErr := p.qualifyGenerationEpoch(ctx, requestEpoch, structured != nil, prefixRequested)
	if qualificationErr != nil {
		return CompletionResult{}, qualificationErr
	}
	engineMsgs := make([]map[string]string, 0, len(msgs)+1)
	if system != "" {
		engineMsgs = append(engineMsgs, map[string]string{"role": "system", "content": system})
	}
	for _, m := range msgs {
		role := m.Role
		if role != "user" && role != "assistant" && role != "system" {
			role = "user"
		}
		engineMsgs = append(engineMsgs, map[string]string{"role": role, "content": m.Content})
	}
	// Prompt caching is on for the normal flow (the transcript resends the
	// same system+history prefix, so each turn only prefills the NEW
	// message) — EXCEPT the first generation after a cancelled one. A cancel
	// leaves the slot's cache bookkeeping out of sync with the aborted tail
	// (observed live: the next reply continued the dead reasoning MID-WORD,
	// never opened its own think block, and streamed everything — plus a
	// literal </think> — as visible text). One full uncached prefill wipes
	// that poison; every following turn is cached again.
	debugCall, cleanDebugArm := engineReservationCall(ctx)
	if cleanDebugArm && debugCall.reservation != nil &&
		(debugCall.reservation.host != p.host || !p.host.engineReservationValid(debugCall.reservation)) {
		return CompletionResult{}, ErrEngineReservationUnavailable
	}
	cachePrompt := false
	slotDirtyConsumed := false
	if !cleanDebugArm {
		slotDirtyConsumed = p.host.consumeSlotDirty()
		cachePrompt = !slotDirtyConsumed
	}
	if !cachePrompt {
		reason := "previous generation was cancelled mid-flight"
		if cleanDebugArm {
			reason = "isolated debug temperature arm"
		}
		log.Printf("builtin generate: clean prefill (%s)", reason)
	}
	temperature, topP, topK, seed := samplingForProviderContext(ctx, p.samplingProviderID(), profile)
	baseProfile, _ := splitGenerationProfile(profile)
	if seed == 0 {
		seed = time.Now().UnixNano() % 2_147_483_647
	}
	params := map[string]interface{}{
		"messages":    engineMsgs,
		"maxTokens":   p.variant.runtimeMaxTokens(profile),
		"temperature": temperature,
		"topP":        topP,
		"topK":        topK,
		"cachePrompt": cachePrompt,
		"seed":        seed,
	}
	if minP, ok := builtinMinP(p.samplingProviderID()); ok {
		params["minP"] = minP
	}
	if prefixRequested {
		// Only the qualified static-prefix runtime may enable native reuse. The
		// fallback for old engines is a complete clean prefill, never implicit
		// sharing of their last session's mutable prompt state. The qualified
		// runtime may continue the dialog it left in the slot, but only for
		// this same owner/kind/configuration/epoch/model and an extended
		// message list; anything else (including bypass after a Stop or crash)
		// clears the slot first. Nothing here assumes the slot is empty.
		params["cachePrompt"] = false
		if prefixSupported && !cleanDebugArm {
			params["prefixCache"] = map[string]interface{}{
				"version": prefixPolicy.Version, "kind": prefixPolicy.Kind,
				"system": prefixPolicy.System, "configuration": prefixPolicy.Configuration,
				"owner": prefixPolicy.Owner, "profile": string(profile),
				"variant": p.variant.ID, "modelId": p.variant.ModelID,
				"epoch": requestEpoch, "bypass": slotDirtyConsumed,
			}
		}
	}
	if structured != nil {
		// Memory workers are fresh native calls without native tools. Reasoning
		// keeps the model's policy; no draft escapes before schema validation.
		nativeSchema, err := hostedNativeStructuredSchema(*structured)
		if err != nil {
			if slotDirtyConsumed {
				p.host.markSlotDirty()
			}
			return CompletionResult{}, err
		}
		params["responseFormat"] = map[string]interface{}{
			"type":        "json_schema",
			"json_schema": map[string]interface{}{"name": structured.Name, "strict": true, "schema": nativeSchema},
		}
		params["toolChoice"] = "none"
		params["cachePrompt"] = false
	}
	dispatchContext := func() context.Context {
		return p.nativeDispatchContextWithCapacity(ctx, p.capacityForProfile(profile))
	}
	var text strings.Builder
	cacheLogged := false
	var generationWorked atomic.Bool
	replayBlocked := false
	handler := func(event map[string]interface{}) {
		switch event["event"] {
		case "generation":
			phase, _ := event["phase"].(string)
			processed, _ := event["promptProcessed"].(float64)
			cached, _ := event["promptCached"].(float64)
			if phase == "decode" || (phase == "prefill" && processed > cached) {
				generationWorked.Store(true)
			}
			p.reportProgress(event, prefixSupported)
			// One line per generation at the prefill→decode flip. JSPI's native
			// prompt_n excludes cache_n; these are separate counts, not a ratio.
			// After Stop, reused tokens can belong to this call's clean
			// replacement prefill, identified in final prefix telemetry.
			if ph, _ := event["phase"].(string); ph == "decode" && !cacheLogged {
				cacheLogged = true
				cached, _ := event["promptCached"].(float64)
				prompt, _ := event["promptProcessed"].(float64)
				log.Printf("builtin generate: native prompt cached=%.0f processed=%.0f tokens (separate=%t)", cached, prompt, prefixSupported)
			}
		case "token":
			generationWorked.Store(true)
			// Hidden reasoning/thinking token: the model streams it in a
			// separate reasoningDelta field. Its TEXT
			// goes to the reasoning sink (the panel's collapsed "Thinking…"
			// spoiler); toward the reply it is forwarded as an EMPTY delta so
			// the orchestrator counts it for throughput and flips the status
			// off "prefill" — without leaking the thinking text into the
			// reply. Skipping it entirely (the old behavior) left the UI
			// stuck at "prefill 0%" for the whole silent reasoning stretch.
			if reasoning, _ := event["reasoningDelta"].(string); reasoning != "" && structured == nil {
				p.reportReasoning(reasoning)
				if onDelta != nil {
					onDelta("")
				}
			}
			// The native parser may put the last reasoning fragment and first
			// visible fragment in the same boundary event. Do not make these
			// fields mutually exclusive: publish reasoning first, then content.
			delta, _ := event["text"].(string)
			if delta != "" && structured == nil {
				text.WriteString(delta)
				if onDelta != nil {
					onDelta(delta)
				}
			}
		}
	}
	// Stop aborts the JS consumer after its current bounded native poll. The
	// replacement generation is then admitted directly (without draining the
	// abandoned result queue), and native reader replacement cancels the old
	// task while preserving the reusable KV prefix. The busy retry only
	// bridges the small window before the aborted promise has settled (and
	// re-aborts a zombie nobody awaits); a LIVE generation never reaches it,
	// because this call owns the generation slot. The one live operation that
	// can still hold the worker is a model load, and a generate never retries
	// behind it: the plain generate RPC names no model, so a retry the worker
	// accepts once the load finishes would produce this reply from the NEW
	// weights while the turn records this variant. Every retry behind a
	// settling zombie likewise re-qualifies the resident model and the epoch
	// first.
	generateGuard := busyRetryGuard{failOnLive: true, requalify: func() error {
		if err := p.residentError(); err != nil {
			return err
		}
		if p.host.engineEpoch.Load() != requestEpoch {
			return errHostedPageNotConnected
		}
		return nil
	}}
	raw, err := p.host.requestRetryBusyGuarded(dispatchContext(), 120*time.Second, requestEpoch, "generate", params, handler, generateGuard)

	// Reset is reserved for the ONE case a wait cannot fix: the native
	// runtime actually crashed ((ABORT)/device loss) — the engine is dead,
	// so overlaying is impossible and the worker must reload. Production
	// (autoRecoverGenerate) then brings the model back and re-runs this
	// generation transparently only before any evaluation/output is reported.
	// Replaying completed work can hide hours of lost prefill. A plain
	// ENGINE_BUSY is NEVER reset: the engine is alive, finishing a prior reply.
	if err != nil && ctx.Err() == nil && isFatalHostedError(err) {
		failedEpoch := requestEpoch
		failureCategory, safeReason, _ := hostedFatalErrorInfo(err)
		emit := flowTraceEmitterFromContext(ctx)
		replayBlocked = generationWorked.Load()
		emitFlowTrace(emit, "engine", "fatal runtime failure", map[string]interface{}{
			"variant": p.variant.ID, "engine_epoch": failedEpoch, "attempt": 1,
			"failure_category": failureCategory, "reason": safeReason,
		})
		log.Printf("builtin engine: native crash (%v); resetting the worker", err)
		if replayBlocked {
			log.Printf("builtin engine: automatic replay suppressed after generation work")
			emitFlowTrace(emit, "engine", "automatic provider retry suppressed", map[string]interface{}{
				"variant": p.variant.ID, "engine_epoch": failedEpoch, "attempt": 1,
				"reason": "generation_work_started", "failure_category": failureCategory,
			})
		}
		recovery := p.host.recoverAfterCrash(p.variant.ID, err, failedEpoch, emit, debugCall.reservation)
		if p.host.autoRecoverGenerate && <-recovery == nil {
			go p.host.retryStartVariantWhenFree(p.variant.ID, debugCall.reservation)
			// The final metadata-only transaction promises exactly one model
			// generation. Recover the crashed worker and reload the model for a
			// future turn, but never hide a second generate behind this call.
			// Prefix-state recovery fails before any output generation begins;
			// even a metadata-only call still owes its one clean generation.
			if !replayBlocked && (baseProfile != ProfileMetaRepair || failureCategory == "prefix_state_invalid") && p.waitLoaded(ctx, 8*time.Minute) {
				// The retry re-streams the reply from scratch; drop whatever
				// partial text the crashed attempt accumulated, or the stored
				// reply would contain it twice. (The chat bubble self-heals:
				// the final message event re-renders with the returned text.)
				text.Reset()
				requestEpoch = p.host.engineEpoch.Load()
				prefixSupported, qualificationErr = p.qualifyGenerationEpoch(ctx, requestEpoch, structured != nil, prefixRequested)
				if qualificationErr != nil {
					return CompletionResult{}, qualificationErr
				}
				if prefix, ok := params["prefixCache"].(map[string]interface{}); ok {
					if prefixSupported {
						prefix["epoch"], prefix["bypass"] = requestEpoch, true
						prefix["uncachedRetry"] = failureCategory == "prefix_state_invalid"
					} else {
						delete(params, "prefixCache")
					}
				}
				emitFlowTrace(emit, "engine", "transparent provider retry", map[string]interface{}{
					"variant": p.variant.ID, "old_epoch": failedEpoch,
					"engine_epoch": requestEpoch, "attempt": 2,
					"failure_category": failureCategory, "reason": safeReason,
				})
				raw, err = p.host.requestRetryBusyGuarded(dispatchContext(), 120*time.Second, requestEpoch, "generate", params, handler, generateGuard)
			}
		}
	}
	if err != nil {
		if structured != nil {
			text.Reset()
		}
		// The clean prefill this call owed did not provably happen: put the
		// consumed poison flag back, or an ENGINE_BUSY / crash / relay error
		// here would silently re-enable the cached prefix on a dirty slot and
		// the next reply would continue the dead tail mid-word.
		if slotDirtyConsumed {
			p.host.markSlotDirty()
		}
		if ctx.Err() != nil {
			// The user stopped this generation mid-flight: the native slot
			// keeps a half-written tail, so the next one must resync with a
			// clean prefill.
			p.host.markSlotDirty()
			return CompletionResult{Text: text.String()}, err
		}
		if isFatalHostedError(err) {
			if replayBlocked && p.host.autoRecoverGenerate {
				return CompletionResult{Text: text.String()}, fmt.Errorf("%v — the model is reloading; this request was not repeated automatically because prompt evaluation or generation had already started; retry when the model is ready", err)
			}
			if p.host.autoRecoverGenerate {
				return CompletionResult{Text: text.String()}, fmt.Errorf("%v — the engine was reset and the model is reloading; resend your message in a moment", err)
			}
			return CompletionResult{Text: text.String()}, fmt.Errorf("%v — the engine was reset; press \"Load model\" to reload it", err)
		}
		if isDispatchRecordError(err) {
			return CompletionResult{Text: text.String()}, err
		}
		if strings.Contains(err.Error(), "ENGINE_BUSY") {
			var live *liveEngineBusyError
			if errors.As(err, &live) {
				// This call owns the generation slot, so the live blocker is not
				// another reply (those queue behind the slot): it is a model load
				// that took the worker. That load replaces the resident model, so
				// the generate was refused at its first bounce rather than retried
				// into a reply from the wrong weights.
				return CompletionResult{Text: text.String()}, fmt.Errorf(
					"the built-in engine is busy loading a model — wait for the load to finish, then resend")
			}
			return CompletionResult{Text: text.String()}, fmt.Errorf("the engine did not settle after cancellation — send your message again in a moment")
		}
		return CompletionResult{Text: text.String()}, err
	}
	var result struct {
		Text         *string               `json:"text"`
		FinishReason string                `json:"finishReason"`
		Usage        json.RawMessage       `json:"usage"`
		ToolCalls    json.RawMessage       `json:"toolCalls"`
		PrefixCache  *PrefixCacheTelemetry `json:"prefixCache"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Text == nil {
		if structured != nil {
			return CompletionResult{}, fmt.Errorf("Bonsai structured response: %w", ErrIncompleteResponse)
		}
		return CompletionResult{Text: text.String()}, fmt.Errorf("Bonsai final response: %w", ErrIncompleteResponse)
	}
	// The runtime's reuse telemetry travels with the result into the call
	// archive; only a well-formed record for this call's own task kind counts.
	var prefixTelemetry *PrefixCacheTelemetry
	if prefixRequested && result.PrefixCache != nil && result.PrefixCache.valid() && result.PrefixCache.Kind == prefixPolicy.Kind {
		prefixTelemetry = result.PrefixCache
		emitFlowTrace(flowTraceEmitterFromContext(ctx), "engine", "static prefix cache", map[string]interface{}{
			"variant": p.variant.ID, "kind": prefixPolicy.Kind, "status": prefixTelemetry.Status,
			"prefix_tokens": prefixTelemetry.PrefixTokens, "prompt_tokens": prefixTelemetry.PromptTokens,
			"restored_tokens": prefixTelemetry.RestoredTokens, "reused_tokens": prefixTelemetry.ReusedTokens,
			"evaluated_prefix_tokens": prefixTelemetry.EvaluatedPrefixTokens, "evaluated_prompt_tokens": prefixTelemetry.EvaluatedPromptTokens,
			"snapshot_bytes": prefixTelemetry.SnapshotBytes, "restore_ms": prefixTelemetry.RestoreMS,
			"build_ms": prefixTelemetry.BuildMS, "total_ms": prefixTelemetry.TotalMS, "fallback": prefixTelemetry.Fallback,
			"fallback_reason": prefixTelemetry.FallbackReason, "bypass": prefixTelemetry.Bypass, "live_reset": prefixTelemetry.LiveReset,
			"persistence_unavailable": prefixTelemetry.PersistenceUnavailable,
			"replacement_prefill":     prefixTelemetry.ReplacementPrefill, "replacement_prefill_ms": prefixTelemetry.ReplacementPrefillMS,
		})
	}
	if structured != nil {
		var toolCalls []json.RawMessage
		if len(result.ToolCalls) > 0 && (json.Unmarshal(result.ToolCalls, &toolCalls) != nil || len(toolCalls) != 0) {
			return CompletionResult{}, fmt.Errorf("Bonsai structured response contained native tool activity")
		}
		if err := validateStructuredResult(*structured, *result.Text); err != nil {
			return CompletionResult{}, err
		}
		// The native reader terminates on has_more=false, which need not carry
		// choices[].finish_reason for grammar-constrained generation. A successful
		// generate RPC follows that terminal boundary, drains its late parser
		// tail, and checks cancellation. Accept an absent/null/empty reason only
		// with the complete, independently validated schema above. Preserve it as
		// unknown rather than inventing a native stop or final telemetry event.
		if result.FinishReason != "" && result.FinishReason != "stop" {
			return CompletionResult{}, fmt.Errorf("Bonsai structured response did not finish normally")
		}
		if err := ctx.Err(); err != nil {
			return CompletionResult{}, err
		}
		if onDelta != nil {
			onDelta(*result.Text)
		}
		return CompletionResult{Text: *result.Text, FinishReason: result.FinishReason, Usage: hostedCompletionUsage(result.Usage, prefixTelemetry), PrefixCache: prefixTelemetry}, nil
	}
	// A successful RPC supplies the authoritative final answer. Only append a
	// genuine streamed-prefix tail; a revised/shorter final replaces the draft
	// in the caller's snapshot instead of manufacturing a mixed answer.
	if strings.HasPrefix(*result.Text, text.String()) {
		if tail := (*result.Text)[text.Len():]; tail != "" && onDelta != nil {
			onDelta(tail)
		}
	}
	return CompletionResult{Text: *result.Text, FinishReason: result.FinishReason, Usage: hostedCompletionUsage(result.Usage, prefixTelemetry), PrefixCache: prefixTelemetry}, nil
}

func (p *hostedChatProvider) progressMode() string { return "exact" }
