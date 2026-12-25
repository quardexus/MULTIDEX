// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/inference"
)

const (
	workerPolicyVersion     = "worker/1"
	workerSystemVersion     = "worker-system/1"
	workerToolScopeNone     = "none"
	workerToolScopeAgent    = "agent"
	subagentPolicyVersion   = "worker/2"
	subagentSystemVersion   = "agent-task/1"
	maxSubagentDepth        = 4
	maxWorkerPacketBytes    = 64 << 10
	maxWorkerObjectiveChars = 4 << 10
	maxWorkerListTextChars  = 1 << 10
	maxWorkerMaterialChars  = 16 << 10
	maxWorkerMaterialBytes  = 16 << 10 // one part made by the host
)

const workerSystem = subagents.System

type WorkerMaterialProvenance struct {
	Scope      HistoryScope  `json:"scope"`
	Source     HistorySource `json:"source"`
	Offset     int64         `json:"offset"`
	NextOffset int64         `json:"next_offset"`
	Total      int64         `json:"total"`
}

type WorkerMaterial struct {
	Text       string                    `json:"text"`
	Provenance *WorkerMaterialProvenance `json:"provenance,omitempty"`
	Memory     *WorkerMemoryEvidence     `json:"memory,omitempty"`
}

// WorkerMemoryEvidence is host-owned provenance for an exact saved-memory
// recall injected before a public child is admitted. Public worker callers may
// not supply it; the durable worker packet carries it for audit and replay.
type WorkerMemoryEvidence struct {
	OperationID string               `json:"operation_id"`
	Trigger     string               `json:"trigger"`
	TextSHA256  string               `json:"text_sha256"`
	Sources     []MemoryRecallSource `json:"sources"`
}

type WorkerRequest struct {
	RequestID               string                             `json:"request_id"`
	Objective               string                             `json:"objective"`
	Constraints             []string                           `json:"constraints"`
	SuccessCriteria         []string                           `json:"success_criteria"`
	Material                []WorkerMaterial                   `json:"materials"`
	Provider                string                             `json:"provider"`
	Model                   string                             `json:"model,omitempty"`
	Effort                  string                             `json:"effort,omitempty"`
	ToolScope               string                             `json:"tool_scope"`
	Purpose                 string                             `json:"purpose,omitempty"`
	OutputSchema            inference.StructuredOutputContract `json:"output_schema,omitempty"`
	OutputSourceRefs        []string                           `json:"output_source_refs,omitempty"`
	OutputSelectedSourceRef string                             `json:"output_selected_source_ref,omitempty"`
}

type InternalSession struct {
	MemoryOperationID string `json:"memory_operation_id,omitempty"`
	Depth             int    `json:"depth,omitempty"`
	Kind              string `json:"kind"`
	JobID             string `json:"job_id"`
	ParentSessionID   string `json:"parent_session_id"`
	ParentTurnID      string `json:"parent_turn_id"`
	ParentStepID      string `json:"parent_step_id,omitempty"`
	RequestID         string `json:"request_id"`
}

type WorkerChildRef struct {
	SessionID string `json:"session_id"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

type WorkerResultRef struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
	Field     string `json:"field"`
}

type WorkerResult struct {
	State           string                     `json:"state,omitempty"`
	Cause           string                     `json:"cause,omitempty"`
	Output          string                     `json:"output,omitempty"`
	Draft           string                     `json:"draft,omitempty"`
	OutputTruncated bool                       `json:"output_truncated,omitempty"`
	DraftTruncated  bool                       `json:"draft_truncated,omitempty"`
	Ref             *WorkerResultRef           `json:"ref,omitempty"`
	Durable         bool                       `json:"durable"`
	Uncertain       bool                       `json:"uncertain,omitempty"`
	FinishReason    string                     `json:"finish_reason,omitempty"`
	ReportedModel   string                     `json:"reported_model,omitempty"`
	Usage           *inference.CompletionUsage `json:"usage,omitempty"`
	Capacity        *inference.CallCapacity    `json:"capacity,omitempty"`
	DurationMS      int64                      `json:"duration_ms,omitempty"`
	ElapsedMS       *int64                     `json:"elapsed_ms,omitempty"`
}

type WorkerView struct {
	ID               string                      `json:"id"`
	ParentSessionID  string                      `json:"parent_session_id"`
	ParentTurnID     string                      `json:"parent_turn_id"`
	ParentStepID     string                      `json:"parent_step_id,omitempty"`
	ParentTurnNumber uint64                      `json:"parent_turn_number"`
	ParentRevision   uint64                      `json:"parent_revision"`
	RequestID        string                      `json:"request_id"`
	PacketSHA256     string                      `json:"packet_sha256"`
	Provider         string                      `json:"provider"`
	Model            string                      `json:"model,omitempty"`
	Effort           string                      `json:"effort,omitempty"`
	Depth            int                         `json:"depth,omitempty"`
	Profile          inference.GenerationProfile `json:"profile"`
	ToolScope        string                      `json:"tool_scope"`
	Purpose          string                      `json:"purpose,omitempty"`
	State            string                      `json:"state"`
	Cause            string                      `json:"cause,omitempty"`
	Error            string                      `json:"error,omitempty"`
	CreatedAt        time.Time                   `json:"created_at"`
	StartedAt        *time.Time                  `json:"started_at,omitempty"`
	FinishedAt       *time.Time                  `json:"finished_at,omitempty"`
	Durable          bool                        `json:"durable"`
	Replayed         bool                        `json:"replayed,omitempty"`
	Child            WorkerChildRef              `json:"child"`
	Result           WorkerResult                `json:"result"`
	Live             *LiveState                  `json:"live,omitempty"`
}

// validWorkerText counts characters, as the published contracts do.
func validWorkerText(value string, limit int, required bool) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= limit && (!required || strings.TrimSpace(value) != "")
}

// validateWorkerRequest is shared with the host dispatcher so invalid scope,
// routes and bounds can be rejected before a durable tool intent is admitted.
func validateWorkerRequest(request WorkerRequest) (WorkerRequest, error) {
	request.Provider = strings.TrimSpace(request.Provider)
	request.Model = strings.TrimSpace(request.Model)
	if request.Constraints == nil {
		request.Constraints = []string{}
	}
	if request.SuccessCriteria == nil {
		request.SuccessCriteria = []string{}
	}
	if request.Material == nil {
		request.Material = []WorkerMaterial{}
	}
	kind, route, ok := strings.Cut(request.Provider, ":")
	providerAllowed := kind == "api" || kind == "builtin" || kind == "local" || kind == "device" || kind == "cli" && (route == "claude" || route == "codex" || route == "agy" &&
		(request.Purpose == memoryRecordPurpose || request.Purpose == memoryRecallPurpose) && request.OutputSchema != "")
	fullAgent := request.ToolScope == workerToolScopeAgent && request.Purpose == "" && request.OutputSchema == ""
	if fullAgent && subagents.ProviderMode(request.Provider) == subagents.External {
		providerAllowed = true
	}
	outputSchemaAllowed := request.OutputSchema == "" ||
		request.OutputSchema == inference.StructuredOutputContextSummary && request.Purpose == contextOptimizationPurpose ||
		request.OutputSchema == inference.StructuredOutputMemorySelection && (request.Purpose == memoryRecordPurpose || request.Purpose == memoryRecallPurpose) ||
		request.OutputSchema == inference.StructuredOutputMemoryRecord && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryRecordReview && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryReflection && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryRegroup && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryFirstNote && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryFirstNoteRequired && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryFirstNoteHostPath && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryFirstNoteSelection && request.Purpose == memoryRecordPurpose ||
		request.OutputSchema == inference.StructuredOutputMemoryRecall && request.Purpose == memoryRecallPurpose
	if !validWorkerText(request.Objective, maxWorkerObjectiveChars, true) {
		return WorkerRequest{}, &Error{Code: "invalid", Detail: fmt.Sprintf("objective must have 1 to %d characters", maxWorkerObjectiveChars)}
	}
	if !legacyIDPattern.MatchString(request.RequestID) ||
		!ok || strings.TrimSpace(route) == "" || !providerAllowed ||
		(request.ToolScope != workerToolScopeNone && !fullAgent) || (request.Purpose != "" && request.Purpose != contextOptimizationPurpose && request.Purpose != memoryRecordPurpose && request.Purpose != memoryRecallPurpose) || !outputSchemaAllowed || len(request.Constraints) > 16 || len(request.SuccessCriteria) == 0 ||
		len(request.SuccessCriteria) > 16 || len(request.Material) > 8 || !utf8.ValidString(request.Provider) || len(request.Provider) > 256 ||
		!utf8.ValidString(request.Model) || len(request.Model) > 256 || !utf8.ValidString(request.Effort) || len(request.Effort) > 32 || (!fullAgent && request.Effort != "") {
		return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker request requires a bounded packet, tool_scope none or agent and a supported provider route"}
	}
	if request.Effort != "" {
		if err := validateInstanceSpec(InstanceSpec{Key: "worker", Provider: request.Provider, Model: request.Model, Effort: request.Effort}); err != nil {
			return WorkerRequest{}, err
		}
	}
	for _, values := range [][]string{request.Constraints, request.SuccessCriteria} {
		for _, value := range values {
			if !validWorkerText(value, maxWorkerListTextChars, true) {
				return WorkerRequest{}, &Error{Code: "invalid", Detail: fmt.Sprintf("each constraint and success criterion must have 1 to %d characters", maxWorkerListTextChars)}
			}
		}
	}
	if request.OutputSourceRefs != nil || request.OutputSelectedSourceRef != "" || request.OutputSchema == inference.StructuredOutputMemoryFirstNoteHostPath || request.OutputSchema == inference.StructuredOutputMemoryFirstNoteSelection {
		if _, err := inference.StructuredOutputForSelectedSourceRef(request.OutputSchema, request.OutputSourceRefs, request.OutputSelectedSourceRef); err != nil {
			return WorkerRequest{}, &Error{Code: "invalid", Detail: err.Error()}
		}
	}
	for _, material := range request.Material {
		if !validWorkerText(material.Text, maxWorkerMaterialChars, material.Provenance == nil && material.Memory == nil) ||
			material.Provenance != nil && material.Memory != nil {
			return WorkerRequest{}, &Error{Code: "invalid", Detail: fmt.Sprintf("each material needs a text of at most %d characters", maxWorkerMaterialChars)}
		}
		if source := material.Provenance; source != nil {
			if source.Source.Ref == "" || source.Offset < 0 || source.NextOffset < source.Offset || source.Total < source.NextOffset ||
				source.NextOffset-source.Offset > 4096 || source.NextOffset-source.Offset != int64(utf8.RuneCountInString(material.Text)) {
				return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker material provenance is invalid"}
			}
		}
		if evidence := material.Memory; evidence != nil {
			if !memoryOperationName.MatchString(evidence.OperationID) ||
				(evidence.Trigger != "after_compaction" && evidence.Trigger != "before_worker") ||
				!memorySHA256.MatchString(evidence.TextSHA256) || evidence.TextSHA256 != memoryHash([]byte(material.Text)) ||
				len(evidence.Sources) > maxMemorySelectedReads {
				return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker memory evidence is invalid"}
			}
			for _, source := range evidence.Sources {
				if source.Source.Ref == "" || source.Offset < 0 || source.NextOffset < source.Offset || source.Total < source.NextOffset ||
					!memorySHA256.MatchString(source.TextSHA256) {
					return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker memory evidence source is invalid"}
				}
			}
		}
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker packet cannot be normalized"}
	}
	var normalized WorkerRequest
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return WorkerRequest{}, &Error{Code: "invalid", Detail: "worker packet cannot be normalized"}
	}
	envelope, _, err := canonicalWorkerPacket(normalized)
	if err != nil || len(envelope) > maxWorkerPacketBytes {
		return WorkerRequest{}, &Error{Code: "invalid", Detail: fmt.Sprintf("worker packet exceeds %d bytes", maxWorkerPacketBytes)}
	}
	return normalized, nil
}
