// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

// A native binding records which native CLI session (Claude Code, Codex CLI,
// Cursor CLI or Antigravity CLI) continues one public conversation for one CLI kind, so
// a call appends only its new input. It lives beside the turns in
// <chat>/native/<kind>.json, which store.load never reads, and is written only
// through commit. A binding that cannot be read or validated counts as absent:
// the next call bootstraps a new session instead of failing the conversation.
// Multidex never deletes a native session; a retired id stays in the user's
// CLI store and is only listed here.

const nativeBindingSchema = "mdx-agent-native/1"

// nativeProtocol names the framing of what Multidex appends to a native
// session. Bump it whenever that framing changes, so old sessions rotate.
const nativeProtocol = "mdx-native/1"

const nativeRetiredLimit = 20

const (
	// pending: a turn dispatched to the session and has not finished.
	nativeStatePending = "pending"
	// clean: the session holds exactly the delivered turn as its final answer.
	nativeStateClean = "clean"
	// interrupted: an explicitly stopped turn can continue with host reconciliation.
	nativeStateInterrupted = "interrupted"
	// suspect: the session may hold a turn Multidex dropped; never resumed.
	nativeStateSuspect = "suspect"
	// unsubmitted: the adapter proved that a failed call never sent input.
	// Its local boundary is retained separately from accepted native history.
	nativeStateUnsubmitted = "unsubmitted"
)

var nativeUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var acpNativeKindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
var acpNativeSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// nativeArchiveSupportedProvider names the four native CLIs that ship local
// session archives and exact session import.
func nativeArchiveSupportedProvider(provider string) bool {
	switch provider {
	case "cli:claude", "cli:codex", "cli:agy", "cli:cursor":
		return true
	default:
		return false
	}
}

// nativeKindFor maps a turn's provider to the CLI kind that keeps a native
// session. Managed GUI sessions have a separate non-UUID lifecycle; ACP v1
// registry/config agents keep opaque ACP session IDs through the same binding
// mechanism.
func nativeKindFor(provider string) string {
	switch provider {
	case "cli:claude":
		return "claude"
	case "cli:codex":
		return "codex"
	case "cli:agy":
		return "agy"
	case "cli:cursor":
		return "cursor"
	}
	if id, ok := strings.CutPrefix(provider, "cli:"); ok && acpNativeKindPattern.MatchString(id) && inference.IsKnownACPAgent(id) {
		return id
	}
	return ""
}

// nativeFingerprint is the immutable identity of a native context besides its
// history. A different model/basis rotates the session. Host suffix revisions
// and a newer Multidex root retain a proven original system and travel as
// explicit delta input (native_host_policy.go).
type nativeFingerprint struct {
	Policy           string `json:"policy"`
	Model            string `json:"model"`
	SystemSHA256     string `json:"system_sha256"`
	EditTargetSHA256 string `json:"edit_target_sha256,omitempty"`
	Basis            string `json:"basis"`
	Protocol         string `json:"protocol"`
}

type nativeDelivered struct {
	TurnNumber      uint64 `json:"turn_number"`
	TurnID          string `json:"turn_id"`
	Final           bool   `json:"final"`
	LastCallID      string `json:"last_call_id,omitempty"`
	HostStateSHA256 string `json:"host_state_sha256,omitempty"`
}

type nativeRetired struct {
	NativeID   string    `json:"native_id"`
	Generation uint64    `json:"generation"`
	Reason     string    `json:"reason"`
	At         time.Time `json:"at"`
}

type nativeBinding struct {
	TaskInstructionsSHA256  string            `json:"task_instructions_sha256,omitempty"`
	TaskInstructionsRefresh bool              `json:"task_instructions_refresh,omitempty"`
	Schema                  string            `json:"schema"`
	Kind                    string            `json:"kind"`
	NativeID                string            `json:"native_id,omitempty"`
	Generation              uint64            `json:"generation"`
	State                   string            `json:"state"`
	CWD                     string            `json:"cwd"`
	CLIPath                 string            `json:"cli_path,omitempty"`
	CLIVersion              string            `json:"cli_version,omitempty"`
	Fingerprint             nativeFingerprint `json:"fingerprint"`
	HostRoot                *nativeHostRoot   `json:"host_root,omitempty"`
	Delivered               *nativeDelivered  `json:"delivered,omitempty"`
	PendingTurnID           string            `json:"pending_turn_id,omitempty"`
	// ReanchorRoot asks the next delta to restate the root: Antigravity
	// compacted its own context and may have dropped the bootstrap's root.
	ReanchorRoot bool `json:"reanchor_root,omitempty"`
	// MemoryActive tracks native contexts that may still carry enabled memory
	// rules. Clear it only after delivering the disable note successfully.
	MemoryActive bool `json:"memory_active,omitempty"`
	// MemoryFactsSHA256 names the Smart Memory facts the session last received;
	// unchanged facts are not sent again.
	MemoryFactsSHA256 string `json:"memory_facts_sha256,omitempty"`
	// ReconcileAfter retains a verified legacy recovery boundary until the
	// original thread confirms a successful call. Stop must not lose these
	// historical records if the first recovery input never reached the CLI.
	// An interrupted boundary itself also needs reconciliation (a local question).
	ReconcileAfter uint64 `json:"reconcile_after,omitempty"`
	// Recovery remembers what a pending recovery call carried until its
	// outcome is known, so that a restart can still tell where it came from.
	Recovery *nativeRecovery `json:"recovery,omitempty"`
	// Carried names earlier turns whose notes a stopped recovery call carried
	// when it may have reached the CLI. Nothing proves that they arrived, so
	// the next resume from this boundary sends them again before its own.
	Carried   []nativeTurnRef `json:"carried,omitempty"`
	Retired   []nativeRetired `json:"retired,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// nativeTurnRef pins one durable turn by number, id and digest.
type nativeTurnRef struct {
	TurnNumber      uint64 `json:"turn_number"`
	TurnID          string `json:"turn_id"`
	HostStateSHA256 string `json:"host_state_sha256"`
}

// nativeRecovery is the recovery input of a pending call: the turns whose
// notes it carried and the state of the boundary they were recovered from. A
// call proven not to have reached its CLI keeps that boundary, even across a
// restart; any other stopped call leaves the turns to be sent again (Carried).
type nativeRecovery struct {
	From  string          `json:"from"`
	Turns []nativeTurnRef `json:"turns"`
}

func nativeTurnRefs(turns []Turn) []nativeTurnRef {
	refs := make([]nativeTurnRef, 0, len(turns))
	for _, turn := range turns {
		refs = append(refs, nativeTurnRef{TurnNumber: turn.Number, TurnID: turn.ID, HostStateSHA256: nativeTurnDigest(turn)})
	}
	return refs
}

func validNativeTurnRefs(refs []nativeTurnRef) bool {
	var last uint64
	for _, ref := range refs {
		if ref.TurnNumber <= last || ref.TurnID == "" || ref.HostStateSHA256 == "" {
			return false
		}
		last = ref.TurnNumber
	}
	return true
}

// nativeSlot serializes one conversation's native calls of one CLI kind and
// caches its saved binding. The binding is read and changed only with mu held.
type nativeSlot struct {
	mu      sync.Mutex
	loaded  bool
	binding *nativeBinding
	unsaved *nativeBinding // left by a finished call when the disk refused it
}

// latest is what the last call left, saved or not.
func (slot *nativeSlot) latest() *nativeBinding {
	if slot.unsaved != nil {
		return slot.unsaved
	}
	return slot.binding
}

func newNativeBinding(kind string) *nativeBinding {
	return &nativeBinding{Schema: nativeBindingSchema, Kind: kind}
}

// retire moves the current id to the retired list. The session itself stays
// in the user's CLI store; Multidex only stops addressing it.
func (b *nativeBinding) retire(reason string, at time.Time) {
	if b.NativeID == "" {
		return
	}
	b.Retired = append(b.Retired, nativeRetired{NativeID: b.NativeID, Generation: b.Generation, Reason: reason, At: at})
	if extra := len(b.Retired) - nativeRetiredLimit; extra > 0 {
		b.Retired = append([]nativeRetired(nil), b.Retired[extra:]...)
	}
	b.NativeID = ""
}

// rotate starts the next generation: a new session, bootstrapped from the
// visible history, under the current fingerprint and workspace.
func (b *nativeBinding) rotate(reason string, fingerprint nativeFingerprint, cwd string, at time.Time) {
	b.retire(reason, at)
	b.Generation++
	b.Fingerprint, b.CWD = fingerprint, cwd
	b.Delivered, b.ReanchorRoot = nil, false
	b.MemoryActive, b.MemoryFactsSHA256 = false, ""
	b.TaskInstructionsSHA256, b.TaskInstructionsRefresh = "", false
	b.HostRoot = nil
	b.ReconcileAfter = 0
	b.Recovery, b.Carried = nil, nil
}

func cloneNativeBinding(b nativeBinding) nativeBinding {
	if b.HostRoot != nil {
		root := *b.HostRoot
		b.HostRoot = &root
	}
	if b.Delivered != nil {
		delivered := *b.Delivered
		b.Delivered = &delivered
	}
	if b.Recovery != nil {
		recovery := *b.Recovery
		recovery.Turns = append([]nativeTurnRef(nil), recovery.Turns...)
		b.Recovery = &recovery
	}
	b.Carried = append([]nativeTurnRef(nil), b.Carried...)
	b.Retired = append([]nativeRetired(nil), b.Retired...)
	return b
}

func validNativeBinding(b nativeBinding, kind string) bool {
	if b.Schema != nativeBindingSchema || b.Kind != kind || b.Generation == 0 || !absoluteAnywhere(b.CWD) ||
		b.NativeID != "" && !validNativeBindingSessionID(kind, b.NativeID) || b.Fingerprint.Protocol == "" || len(b.Retired) > nativeRetiredLimit {
		return false
	}
	switch b.State {
	case nativeStatePending, nativeStateClean, nativeStateInterrupted, nativeStateSuspect, nativeStateUnsubmitted:
	default:
		return false
	}
	if b.Delivered != nil && (b.Delivered.TurnNumber == 0 || b.Delivered.TurnID == "") {
		return false
	}
	if b.ReconcileAfter != 0 && (b.Kind != "codex" || b.Delivered == nil || b.ReconcileAfter > b.Delivered.TurnNumber) {
		return false
	}
	if b.Recovery != nil {
		switch b.Recovery.From {
		case nativeStateClean, nativeStateInterrupted, nativeStateUnsubmitted:
		default:
			return false
		}
		if !validNativeTurnRefs(b.Recovery.Turns) {
			return false
		}
	}
	if !validNativeTurnRefs(b.Carried) {
		return false
	}
	for _, retired := range b.Retired {
		if !validNativeBindingSessionID(kind, retired.NativeID) || retired.Generation == 0 || retired.Reason == "" {
			return false
		}
	}
	return true
}

// absoluteAnywhere accepts paths of other systems too: a data folder can be moved
// from one to another. A chat from there starts a new session in its new place.
func absoluteAnywhere(path string) bool {
	return filepath.IsAbs(path) || strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\\`) ||
		len(path) > 2 && path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

func validNativeBindingSessionID(kind, id string) bool {
	if nativeArchiveSupportedProvider("cli:"+kind) || nativeImportedProvider("cli:"+kind) {
		return canonicalNativeID(id)
	}
	if acpNativeKindPattern.MatchString(kind) && inference.IsKnownACPAgent(kind) {
		return acpNativeSessionIDPattern.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
	}
	return false
}

func canonicalNativeID(id string) bool {
	return nativeUUID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

func (s *diskStore) nativeBindingPath(sessionID, kind string) (string, error) {
	allowed := nativeImportedProvider("cli:"+kind) || (acpNativeKindPattern.MatchString(kind) && inference.IsKnownACPAgent(kind))
	if !sessionName.MatchString(sessionID) || !allowed {
		return "", fmt.Errorf("invalid native binding identity")
	}
	return filepath.Join(s.root, sessionID, "native", kind+".json"), nil
}

// loadNativeBinding returns nil for an absent binding and for one it cannot
// trust. Ordinary conversations can bootstrap a new native session; imported
// conversations reject the missing binding and never replace their source.
func (s *diskStore) loadNativeBinding(sessionID, kind string) *nativeBinding {
	path, err := s.nativeBindingPath(sessionID, kind)
	if err != nil {
		return nil
	}
	var binding nativeBinding
	if readJSON(path, &binding) != nil || !validNativeBinding(binding, kind) {
		return nil
	}
	return &binding
}

func (s *diskStore) saveNativeBinding(sessionID string, binding nativeBinding) error {
	path, err := s.nativeBindingPath(sessionID, binding.Kind)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return s.commit(path, binding)
}

func (s *Service) nativeEnabled() bool { return s.nativeRoot != "" }

func (s *Service) nativeSlot(conv *conversation, kind string) *nativeSlot {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.native == nil {
		conv.native = map[string]*nativeSlot{}
	}
	slot := conv.native[kind]
	if slot == nil {
		slot = &nativeSlot{}
		conv.native[kind] = slot
	}
	return slot
}

// loadNativeSlot is called with slot.mu held, the first time this process
// addresses the binding. A pending binding is reconciled with the exact durable
// previous turn and message queue before it may resume; loading alone never runs
// inference or assumes that a pending request reached the native process.
func (s *Service) loadNativeSlot(sessionID, kind string, slot *nativeSlot) {
	if slot.loaded {
		return
	}
	slot.loaded = true
	slot.binding = s.store.loadNativeBinding(sessionID, kind)
}

// saveNativeSlot persists a binding, then makes it the slot's state. It is called
// with the slot held and no lifetime gate, and never writes after Close.
func (s *Service) saveNativeSlot(sessionID string, slot *nativeSlot, binding *nativeBinding) error {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	return s.saveNativeSlotAdmitted(sessionID, slot, binding)
}

func (s *Service) saveNativeSlotAdmitted(sessionID string, slot *nativeSlot, binding *nativeBinding) error {
	if err := s.commitNativeBindingAdmitted(sessionID, binding); err != nil {
		return err
	}
	saved := cloneNativeBinding(*binding)
	slot.binding, slot.unsaved = &saved, nil
	return nil
}

// keepUnsavedNative lets a finished call stand: its saved pending state is safe after a restart.
func (s *Service) keepUnsavedNative(sessionID string, slot *nativeSlot, binding *nativeBinding, err error) {
	unsaved := cloneNativeBinding(*binding)
	slot.unsaved = &unsaved
	if !s.isClosed() {
		log.Printf("Native session state of %s was not saved; it is retried before the next call: %v", sessionID, err)
	}
}

// commitNativeBindingAdmitted requires the lifetime gate to be held by the
// caller. Finalization already owns it; a second RLock could deadlock behind
// a waiting Close writer while retaining the first read lock.
func (s *Service) commitNativeBindingAdmitted(sessionID string, binding *nativeBinding) error {
	if s.isClosed() {
		return context.Canceled
	}
	binding.UpdatedAt = time.Now().UTC()
	return s.store.saveNativeBinding(sessionID, cloneNativeBinding(*binding))
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func editTargetSHA256(target *EditTarget) string {
	if target == nil {
		return ""
	}
	raw, _ := json.Marshal(target)
	return sha256Hex(raw)
}
