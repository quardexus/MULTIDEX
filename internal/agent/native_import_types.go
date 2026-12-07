// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/agentkit"
)

// NativeArchiveResolver uses trusted host configuration. Public callers select
// a provider or an owner-bound source_ref, never a local path or profile root.
type NativeArchiveResolver func(context.Context, string) (agentkit.NativeArchive, error)

type NativeImportRequest struct {
	RequestID string `json:"request_id"`
	SourceRef string `json:"source_ref"`
	Key       string `json:"key,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

type NativeSourceView struct {
	NeedsCwd     bool                               `json:"needs_cwd,omitempty"`
	SourceRef    string                             `json:"source_ref"`
	Provider     string                             `json:"provider"`
	Title        string                             `json:"title"`
	Model        string                             `json:"model,omitempty"`
	UpdatedAt    time.Time                          `json:"updated_at,omitempty"`
	SessionID    string                             `json:"session_id,omitempty"`
	Capabilities agentkit.NativeSessionCapabilities `json:"capabilities"`
}

type NativeSourcesPage struct {
	Version    string             `json:"version"`
	Sources    []NativeSourceView `json:"sources"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

type NativeImportStatus struct {
	ID            string    `json:"id"`
	State         string    `json:"state"`
	Provider      string    `json:"provider"`
	SnapshotID    string    `json:"snapshot_id,omitempty"`
	ImportedItems int64     `json:"imported_items,omitempty"`
	Error         *Error    `json:"error,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type NativeImportView struct {
	Origin      string             `json:"origin"`
	SourceLabel string             `json:"source_label"`
	Import      NativeImportStatus `json:"import"`
}

type NativeHistoryPage struct {
	Version    string                         `json:"version"`
	SessionID  string                         `json:"session_id"`
	Snapshot   agentkit.NativeHistorySnapshot `json:"snapshot"`
	Items      []agentkit.NativeHistoryItem   `json:"items"`
	NextCursor string                         `json:"next_cursor,omitempty"`
}

// The origin is immutable session metadata. Its presence prohibits replacing
// a missing/corrupt binding with a fresh native conversation.
type nativeImportOrigin struct {
	ID          string                           `json:"id"`
	RequestID   string                           `json:"request_id"`
	RequestHash string                           `json:"request_hash"`
	SourceRef   string                           `json:"source_ref"`
	Provider    string                           `json:"provider"`
	Descriptor  agentkit.NativeSessionDescriptor `json:"descriptor"`
}

type nativeSourceRecord struct {
	Version    string                           `json:"version"`
	ID         string                           `json:"id"`
	Owner      AgentOwner                       `json:"owner"`
	Provider   string                           `json:"provider"`
	Descriptor agentkit.NativeSessionDescriptor `json:"descriptor"`
}

// A claim remains after local history deletion. A native store's retained copy
// must not silently become another application's unowned conversation.
type nativeSourceClaim struct {
	Version     string                    `json:"version"`
	Ref         agentkit.NativeSessionRef `json:"ref"`
	Owner       AgentOwner                `json:"owner"`
	SessionID   string                    `json:"session_id,omitempty"`
	RequestID   string                    `json:"request_id,omitempty"`
	RequestHash string                    `json:"request_hash,omitempty"`
}

type nativeImportRecord struct {
	Version   string                         `json:"version"`
	SessionID string                         `json:"session_id"`
	Status    NativeImportStatus             `json:"status"`
	Snapshot  agentkit.NativeHistorySnapshot `json:"snapshot"`
	Pages     int                            `json:"pages"`
	Next      string                         `json:"next,omitempty"`
}

type nativeImportRuntime struct {
	mu      sync.Mutex
	loaded  bool
	err     error
	sources map[string]nativeSourceRecord
	claims  map[string]nativeSourceClaim
}

func newNativeImportRuntime() *nativeImportRuntime {
	return &nativeImportRuntime{sources: map[string]nativeSourceRecord{}, claims: map[string]nativeSourceClaim{}}
}

// Includes retired provider IDs only so their durable origins, archives and
// ownership claims remain readable. New work must additionally require a
// supported nativeKindFor; legacy storage validity is not execution permission.
func nativeImportedProvider(provider string) bool {
	switch provider {
	case "cli:claude", "cli:codex", "cli:agy", "cli:cursor", "cli:codex-gui", "cli:antigravity", "cli:cursor-gui":
		return true
	}
	return false
}

func nativeRefKey(ref agentkit.NativeSessionRef) string {
	return sha256Hex([]byte(string(agentkit.CanonicalNativeKind(ref.Kind)) + "\n" + ref.ProfileID + "\n" + ref.ID))
}

func validNativeSourceRef(ref agentkit.NativeSessionRef) bool {
	return ref.SubagentID == "" && canonicalNativeID(ref.ID) && ref.Kind == agentkit.CanonicalNativeKind(ref.Kind) &&
		nativeImportedProvider("cli:"+string(ref.Kind)) && validWorkerText(ref.ProfileID, 512, true) && strings.TrimSpace(ref.ProfileID) == ref.ProfileID
}

func validNativeOrigin(origin *nativeImportOrigin) bool {
	if origin == nil {
		return true
	}
	return strings.HasPrefix(origin.ID, "import-") && legacyIDPattern.MatchString(origin.ID) &&
		legacyIDPattern.MatchString(origin.RequestID) && editTargetDigest.MatchString(origin.RequestHash) &&
		strings.HasPrefix(origin.SourceRef, "source-") && legacyIDPattern.MatchString(origin.SourceRef) &&
		nativeImportedProvider(origin.Provider) && validNativeSourceRef(origin.Descriptor.Ref) &&
		agentkit.CanonicalNativeKind(agentkit.Kind(strings.TrimPrefix(origin.Provider, "cli:"))) == origin.Descriptor.Ref.Kind &&
		filepath.IsAbs(origin.Descriptor.Cwd) && utf8.ValidString(origin.Descriptor.Cwd) && !strings.ContainsAny(origin.Descriptor.Cwd, "\x00\r\n") &&
		origin.Descriptor.Capabilities.ResumeExact
}

func cloneNativeImportView(origin *nativeImportOrigin, record *nativeImportRecord) *NativeImportView {
	if origin == nil {
		return nil
	}
	view := &NativeImportView{Origin: "imported", SourceLabel: origin.Descriptor.Title,
		Import: NativeImportStatus{ID: origin.ID, Provider: origin.Provider, State: "ready", UpdatedAt: time.Time{}}}
	if record != nil && record.Status.State == "ready" {
		view.Import = record.Status
		if record.Status.Error != nil {
			copy := *record.Status.Error
			view.Import.Error = &copy
		}
	}
	return view
}

func nativeImportHash(input NativeImportRequest) string {
	raw, _ := json.Marshal(input)
	return sha256Hex(raw)
}
