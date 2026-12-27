// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

const toolsMode = "tools/2"
const legacyToolsMode = "tools/1"
const buildToolsMode = "tools/3"
const historyToolsMode = "tools/4"
const workerToolsMode = "tools/5"
const contextToolsMode = "tools/6"
const memoryToolsMode = "tools/7"
const memoryAutoToolsMode = "tools/8"

func isDevelopmentMode(mode string) bool {
	return mode == buildToolsMode || hasHistoryTools(mode)
}

func hasHistoryTools(mode string) bool    { return mode == historyToolsMode || hasWorkerTools(mode) }
func hasWorkerTools(mode string) bool     { return mode == workerToolsMode || hasContextTools(mode) }
func hasContextTools(mode string) bool    { return mode == contextToolsMode || hasMemoryTools(mode) }
func hasMemoryTools(mode string) bool     { return mode == memoryToolsMode || hasAutomaticMemory(mode) }
func hasAutomaticMemory(mode string) bool { return mode == memoryAutoToolsMode }

func isToolsMode(mode string) bool {
	return mode == toolsMode || mode == legacyToolsMode || isDevelopmentMode(mode)
}

const resultPreviewBytes = 6 << 10

// planReceiptBytes keeps a plan that lists many stacks whole: a cut one loses its card and next_call.
const planReceiptBytes = 32 << 10

func resultPreviewLimit(step ToolStep) int {
	if step.Request != nil && strings.HasPrefix(step.Request.Name, "projects.") {
		return planReceiptBytes
	}
	return resultPreviewBytes
}

// Trusted built-in host instruction documents (such as build and environments)
// are bounded by Multidex itself. Delivering a complete verified instruction
// topic inline in one model-facing observation avoids 8-10 sequential
// results.read paging turns while UI/history snapshots remain capped at
// resultPreviewBytes and ordinary tool outputs remain capped at 8 KiB.
const instructionObservationBytes = 64 << 10

type ToolHost interface {
	Call(context.Context, CallScope, ToolRequest, func(ToolIntent) error) ToolReceipt
}

// Mode is the durable session contract, supplied by the host, never model args.
type CallScope struct {
	SessionID, TurnID, StepID, Mode string // saved memory records are sealed over exactly these
	OwnerApproved                   bool   `json:"-"` // set by callTool alone: the owner has just agreed to this one call
}

type ToolRequest struct {
	Name string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

type ToolIntent struct {
	CallID     string          `json:"call_id"`
	App        string          `json:"app,omitempty"`
	Capability string          `json:"capability"`
	Args       json.RawMessage `json:"args"`
	Contract   json.RawMessage `json:"contract"`
	Identity   uint64          `json:"-"` // compared with ToolTarget.Identity
}

type ToolError struct {
	Truncated  bool   `json:"truncated,omitempty"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	SchemaPath string `json:"schema_path,omitempty"`
	Hint       string `json:"hint,omitempty"`
	Retryable  bool   `json:"retryable,omitempty"`
}

type ToolReceipt struct {
	OK              bool            `json:"ok"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           *ToolError      `json:"error,omitempty"`
	CallID          string          `json:"call_id,omitempty"`
	ElapsedMS       int64           `json:"elapsed_ms,omitempty"`
	IdemHit         bool            `json:"idem_hit,omitempty"`
	MayHaveExecuted bool            `json:"may_have_executed,omitempty"`
	// TargetFailed: the application itself answered that the action failed.
	TargetFailed bool `json:"target_failed,omitempty"`
}

type ToolStep struct {
	CompletionID string `json:"completion_id,omitempty"`
	// HostOrigin marks maintenance performed by the engine rather than a
	// model-generated control reply. Only automatic context optimization uses it.
	HostOrigin bool `json:"host_origin,omitempty"`

	Revision            uint64                     `json:"revision"`
	ArgsTruncated       bool                       `json:"args_truncated,omitempty"`
	ID                  string                     `json:"id"`
	State               string                     `json:"state"`
	Reply               string                     `json:"reply,omitempty"`
	Commentary          string                     `json:"commentary,omitempty"`
	CommentaryTruncated bool                       `json:"commentary_truncated,omitempty"`
	Request             *ToolRequest               `json:"request,omitempty"`
	Intent              *ToolIntent                `json:"intent,omitempty"`
	Receipt             *ToolReceipt               `json:"receipt,omitempty"`
	FinishReason        string                     `json:"finish_reason,omitempty"`
	ReportedModel       string                     `json:"reported_model,omitempty"`
	Usage               *inference.CompletionUsage `json:"usage,omitempty"`
	Capacity            *inference.CallCapacity    `json:"capacity,omitempty"`
	DurationMS          int64                      `json:"duration_ms,omitempty"`
	StartedAt           time.Time                  `json:"started_at"`
	FinishedAt          *time.Time                 `json:"finished_at,omitempty"`
	ResultRef           string                     `json:"result_ref,omitempty"`
	ResultPreview       string                     `json:"result_preview,omitempty"`
	ResultChars         int                        `json:"result_chars,omitempty"`
	ResultTruncated     bool                       `json:"result_truncated,omitempty"`
	// InstructionTopic is presentation metadata projected from a successful
	// complete receipt before its body is clipped. It is not inferred from args.
	InstructionTopic string `json:"instruction_topic,omitempty"`
	ReplyTruncated   bool   `json:"reply_truncated,omitempty"`

	// The working-history view of a prior step for model input; never saved.
	workingObservation string
	workingRemoved     bool
}
