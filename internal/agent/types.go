// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Package agent owns durable conversations over the shared inference boundary.
package agent

import (
	"context"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

type Completer interface {
	Complete(context.Context, inference.Request) (inference.Result, error)
}

type Deps struct {
	// ToolMode opts new conversations into a supported tool surface. Empty keeps tools/2.
	ToolMode               string
	Tools                  ToolHost
	Directory              string
	LegacyDirectories      []string
	System                 string
	Completer              Completer
	Publish                func(Event)
	MemoryPreference       MemoryPreference
	ResultReviewPreference ResultReviewPreference
	MemoryDirectory        string
	// Optional host first-paint gate. Nil retains immediate background maintenance.
	ArchiveMaintenanceReady <-chan struct{}
	EnableFlowConfig        bool
	LegacyFlowDraftPath     string
	// NativeWorkspaceRoot holds the stable, private working directories of
	// the CLI agents' native sessions, one per CLI kind. Empty keeps every
	// CLI call one-shot.
	NativeWorkspaceRoot string
	NativeArchives      NativeArchiveResolver
	// PersistServiceSessions reports whether internal service sessions created
	// now are written to disk: those of Smart Memory and context-optimization
	// workers and memory submission controllers. The host returns true only
	// while its diagnostic debug port is open; a change applies to sessions
	// created afterwards. Nil writes them by default for backwards compatibility.
	PersistServiceSessions func() bool
	// WorkspaceSummary optionally provides a compact, read-only snapshot of
	// currently installed stacks, usage statistics, host target and installed
	// app aliases so the agent can rank stack recommendations in one turn
	// without preliminary apps.list or stacks.list calls.
	WorkspaceSummary func() string
}

type Event struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id,omitempty"`
	Revision  uint64 `json:"revision"`
}

// EditTarget is the immutable, host-verified origin selected when a
// conversation is created from an archived application version. SourceRef is
// owned by the containing session; it is not a transferable capability.
type EditTarget struct {
	App            string `json:"app"`
	DisplayName    string `json:"display_name"`
	SourceRef      string `json:"source_ref"`
	BaseVersion    string `json:"base_version"`
	ArchiveSHA256  string `json:"archive_sha256"`
	ActiveRevision string `json:"active_revision,omitempty"`
	ArchiveOnly    bool   `json:"archive_only,omitempty"`
}

// SessionPreparation is produced before new-session metadata is published.
// Rollback removes host state if metadata publication subsequently fails.
type SessionPreparation struct {
	EditTarget *EditTarget
	Rollback   func() error
}

type SendRequest struct {
	Instructions  *string         `json:"instructions,omitempty"`
	questionReply *QuestionRecord // host-owned continuation; never accepted from JSON
	Fallback      *FallbackRoute  `json:"fallback,omitempty"`
	Attachments   []string        `json:"attachments,omitempty"`
	AgentMode     string          `json:"agent_mode,omitempty"`
	Effort        string          `json:"effort,omitempty"`
	RequestID     string          `json:"request_id"`
	Text          string          `json:"text"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model,omitempty"`
}

type Turn struct {
	Instructions   *string         `json:"instructions,omitempty"`
	Fallback       *FallbackRoute  `json:"fallback,omitempty"`
	FallbackSwitch *FallbackSwitch `json:"fallback_switch,omitempty"`
	QuotaWait      *QuotaWait      `json:"quota_wait,omitempty"`
	quotaPending   *quotaCheckpoint
	asSaved        *Turn            // the turn on disk, while the model sees an edited answer
	LoopRecoveries []LoopRecovery   `json:"loop_recoveries,omitempty"`
	Questions      []QuestionRecord `json:"questions,omitempty"`
	QuestionReply  *QuestionRecord  `json:"question_reply,omitempty"`
	Steering       []SteeringInput  `json:"steering,omitempty"`
	Attachments    []Attachment     `json:"attachments,omitempty"`
	Activity       *Activity        `json:"activity,omitempty"`
	AgentMode      string           `json:"agent_mode,omitempty"`
	Effort         string           `json:"effort,omitempty"`
	// ExecutionEffort is an accepted follow-up's setting for subsequent calls.
	// The original Effort remains the initial request's idempotency identity.
	// A non-nil empty value explicitly restores the provider default.
	ExecutionEffort *string `json:"execution_effort,omitempty"`
	// CompletionID links the last provider call; full call data stays outside the turn.
	CompletionID string           `json:"completion_id,omitempty"`
	Context      *ContextAssembly `json:"context,omitempty"`
	Flow         *FlowPin         `json:"flow,omitempty"`

	// RequestedProfile is stable for this turn; it is not provider acknowledgement.
	RequestedProfile      inference.GenerationProfile `json:"requested_profile,omitempty"`
	Mode                  string                      `json:"mode,omitempty"`
	Steps                 []ToolStep                  `json:"steps,omitempty"`
	PendingReply          string                      `json:"pending_reply,omitempty"`
	PendingReplyTruncated bool                        `json:"pending_reply_truncated,omitempty"`
	ReportedModel         string                      `json:"reported_model,omitempty"`
	ID                    string                      `json:"id"`
	Number                uint64                      `json:"number"`
	RequestID             string                      `json:"request_id"`
	Text                  string                      `json:"text"`
	Provider              string                      `json:"provider"`
	Model                 string                      `json:"model,omitempty"`
	State                 string                      `json:"state"`
	Cause                 string                      `json:"cause,omitempty"`
	Error                 string                      `json:"error,omitempty"`
	Draft                 string                      `json:"draft,omitempty"`
	Output                string                      `json:"output,omitempty"`
	FinishReason          string                      `json:"finish_reason,omitempty"`
	Usage                 *inference.CompletionUsage  `json:"usage,omitempty"`
	Capacity              *inference.CallCapacity     `json:"capacity,omitempty"`
	DurationMS            int64                       `json:"duration_ms,omitempty"`
	ElapsedMS             *int64                      `json:"elapsed_ms,omitempty"`
	AcceptedAt            time.Time                   `json:"accepted_at"`
	FinishedAt            *time.Time                  `json:"finished_at,omitempty"`
	Revision              uint64                      `json:"revision"`
	TextTruncated         bool                        `json:"text_truncated,omitempty"`
	DraftTruncated        bool                        `json:"draft_truncated,omitempty"`
	OutputTruncated       bool                        `json:"output_truncated,omitempty"`
}

type LiveState struct {
	ProviderRetry *inference.ProviderRetryNotice `json:"provider_retry,omitempty"`

	Stopping         bool    `json:"stopping,omitempty"`
	Reasoning        string  `json:"reasoning,omitempty"`
	Phase            string  `json:"phase,omitempty"`
	ProgressMode     string  `json:"progress_mode,omitempty"`
	PromptProcessed  int     `json:"prompt_processed,omitempty"`
	PromptTotal      int     `json:"prompt_total,omitempty"`
	PromptCached     int     `json:"prompt_cached,omitempty"`
	PromptPrepared   int     `json:"prompt_prepared,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	TokensPerSecond  float64 `json:"tokens_per_second,omitempty"`
}

type SessionSummary struct {
	Owner    AgentOwner    `json:"owner"`
	Instance *InstanceSpec `json:"instance,omitempty"`
	// MessageCount is derived from all visible transcript text, never a page size.
	// Missing means unavailable, including legacy data whose adapter is still archival.
	MessageCount   *int             `json:"message_count,omitempty"`
	Mode           string           `json:"mode,omitempty"`
	ID             string           `json:"id"`
	Origin         string           `json:"origin"`
	LegacyID       string           `json:"legacy_id,omitempty"`
	Title          string           `json:"title"`
	Provider       string           `json:"provider,omitempty"`
	Model          string           `json:"model,omitempty"`
	Effort         string           `json:"effort,omitempty"`
	State          string           `json:"state"`
	CreatedAt      time.Time        `json:"created_at"`
	LastActive     time.Time        `json:"last_active"`
	LastFinishedAt *time.Time       `json:"last_finished_at,omitempty"`
	Error          string           `json:"error,omitempty"`
	Internal       *InternalSession `json:"internal,omitempty"`
	Flow           *FlowPin         `json:"flow,omitempty"`
	EditTarget     *EditTarget      `json:"edit_target,omitempty"`
}

type Snapshot struct {
	Native             *NativeImportView `json:"native,omitempty"`
	QuotaSettings      QuotaSettings     `json:"quota_settings"`
	QuotaSettingsError string            `json:"quota_settings_error,omitempty"`
	Questions          []QuestionRecord  `json:"questions,omitempty"`
	SessionSummary
	ComposerRoute      *ComposerRoute `json:"composer_route,omitempty"`
	ComposerRouteError string         `json:"composer_route_error,omitempty"`
	Queue              []QueueItem    `json:"queue"`
	QueueRevision      uint64         `json:"queue_revision"`
	SteerSupported     bool           `json:"steer_supported"`
	Plan               *Plan          `json:"plan,omitempty"`
	Revision           uint64         `json:"revision"`
	DurableRevision    uint64         `json:"durable_revision"`
	Turns              []Turn         `json:"turns"`
	NextBefore         uint64         `json:"next_before,omitempty"`
	Active             *Turn          `json:"active,omitempty"`
	Live               *LiveState     `json:"live,omitempty"`
	StorageError       string         `json:"storage_error,omitempty"`
	// Thinking is filled for the page only (Service.Thinking), by call ID.
	Thinking map[string]CallThinking `json:"thinking,omitempty"`
}

type TurnReceipt struct {
	Durable   bool   `json:"durable"`
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
	RequestID string `json:"request_id"`
	State     string `json:"state"`
	Revision  uint64 `json:"revision"`
	Replayed  bool   `json:"replayed,omitempty"`
}

type TextWindow struct {
	Text       string `json:"text"`
	Offset     int    `json:"offset"`
	NextOffset int    `json:"next_offset"`
	Total      int    `json:"total"`
}

// Error.Code is a stable HTTP/debug classification, independent of its detail.
type Error struct {
	Code         string `json:"code"`
	Detail       string `json:"error"`
	ActiveTurnID string `json:"active_turn_id,omitempty"`
}

func (e *Error) Error() string { return e.Detail }
