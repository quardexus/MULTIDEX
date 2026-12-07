// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

func mcpOperationTools() []map[string]interface{} {
	tools := []map[string]interface{}{}
	for _, item := range []struct {
		name, description string
		read              bool
	}{
		{"development__wait", "Wait up to 25 seconds for the existing request, then return its exact saved status. A timeout or transport cancellation never cancels the underlying operation.", true},
		{"development__cancel", "Request cooperative cancellation of an owned accepted operation. Inspect its final saved receipt: an already executed effect is not undone and an unknown outcome remains unknown. Repeated cancellation never reissues the operation.", false},
		{"development__list", "Page through request summaries in this private workspace, without executing or replaying work. Original arguments and private credentials are not exposed in the list.", true},
	} {
		properties := map[string]interface{}{"request_id": map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 256}}
		required := []string{"request_id"}
		if item.name == "development__wait" {
			properties["timeout_ms"] = map[string]interface{}{"type": "integer", "minimum": 0, "maximum": 25000, "default": 25000}
		}
		if item.name == "development__list" {
			properties = map[string]interface{}{"cursor": map[string]interface{}{"type": "string", "maxLength": 64}, "limit": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 100, "default": 25}}
			required = []string{}
		}
		tools = append(tools, map[string]interface{}{"name": item.name, "description": item.description, "inputSchema": map[string]interface{}{"type": "object", "properties": properties, "required": required, "additionalProperties": false}, "annotations": map[string]interface{}{"readOnlyHint": item.read, "idempotentHint": true, "openWorldHint": false}})
	}
	return tools
}

func mcpArgumentInt(raw interface{}, fallback int) int {
	switch value := raw.(type) {
	case json.Number:
		n, err := value.Int64()
		if err == nil {
			return int(n)
		}
	case float64:
		return int(value)
	case int:
		return value
	}
	return fallback
}

func (s *Server) mcpDevelopmentWait(ctx context.Context, session *mcpSession, requestID string, timeout time.Duration) agent.ToolReceipt {
	if denied := s.requireMCPWorkflowPermission(); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	if session == nil || !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return agentToolFailure("workspace_required", "A private development workspace is required")
	}
	key, err := mcpDevelopmentRequestKey(session.Workspace, requestID)
	if err != nil {
		return agentToolFailure("invalid_request_id", err.Error())
	}
	if timeout < 0 || timeout > 25*time.Second {
		return agentToolFailure("invalid_args", "timeout_ms must be between 0 and 25000")
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return agentToolFailure("host_unavailable", "Protected development storage is unavailable")
	}
	runtime.mu.Lock()
	var done <-chan struct{}
	if active := runtime.active[key]; active != nil {
		done = active.done
	}
	runtime.mu.Unlock()
	if done != nil && timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		case <-ctx.Done():
			return agentToolFailure("wait_cancelled", "Waiting stopped; the accepted operation was not cancelled. Read its original request_id.")
		}
	}
	return s.mcpDevelopmentStatus(session, requestID)
}

func (s *Server) mcpDevelopmentCancel(session *mcpSession, requestID string) agent.ToolReceipt {
	if denied := s.requireMCPWorkflowPermission(); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	if session == nil || !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return agentToolFailure("workspace_required", "A private development workspace is required")
	}
	key, err := mcpDevelopmentRequestKey(session.Workspace, requestID)
	if err != nil {
		return agentToolFailure("invalid_request_id", err.Error())
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return agentToolFailure("host_unavailable", "Protected development storage is unavailable")
	}
	runtime.mu.Lock()
	active := runtime.active[key]
	if active == nil {
		runtime.mu.Unlock()
		return s.mcpDevelopmentStatus(session, requestID)
	}
	if !active.CancelRequested {
		previousStamp := active.UpdatedAt
		active.CancelRequested, active.UpdatedAt = true, time.Now().UTC()
		if err := runtime.save(key, active); err != nil {
			active.CancelRequested, active.UpdatedAt = false, previousStamp
			runtime.mu.Unlock()
			return agentToolFailure("journal_failed", "Cancellation could not be recorded; inspect the original request")
		}
	}
	if active.cancel != nil {
		active.cancel()
	}
	receipt := mcpDevelopmentPending(active)
	runtime.mu.Unlock()
	return receipt
}

type mcpOperationSummary struct {
	key             string
	RequestID       string    `json:"request_id"`
	Tool            string    `json:"tool"`
	State           string    `json:"state"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	CancelRequested bool      `json:"cancel_requested"`
}

func (s *Server) mcpDevelopmentList(ctx context.Context, session *mcpSession, cursor string, limit int) agent.ToolReceipt {
	if denied := s.requireMCPWorkflowPermission(); denied != nil {
		return agent.ToolReceipt{Error: denied}
	}
	if session == nil || !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return agentToolFailure("workspace_required", "A private development workspace is required")
	}
	if limit < 1 || limit > 100 || cursor != "" && !mcpDevelopmentOwnerPattern.MatchString(cursor) {
		return agentToolFailure("invalid_args", "Use a returned cursor and a limit between 1 and 100")
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return agentToolFailure("host_unavailable", "Protected development storage is unavailable")
	}
	dir, err := os.Open(runtime.root)
	if err != nil {
		return agentToolFailure("journal_failed", "Cannot read the operation index")
	}
	defer dir.Close()
	// Directory batches and a bounded sorted selection avoid retaining all
	// historical requests. Cursors are immutable record keys; new requests may
	// appear before the cursor and are seen by starting a fresh listing.
	rows := []mcpOperationSummary{}
	for {
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return agentToolFailure("wait_cancelled", "Listing cancelled; no operation was changed")
			}
			key := strings.TrimSuffix(entry.Name(), ".json")
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || key == entry.Name() || !mcpDevelopmentOwnerPattern.MatchString(key) || key <= cursor {
				continue
			}
			if len(rows) > limit && key >= rows[len(rows)-1].key {
				continue
			}
			raw, err := securematerial.Read(filepath.Join(runtime.root, entry.Name()), mcpDevelopmentRecordLimit)
			if securematerial.IsLocked(err) {
				// Sealed on another computer or for another user (or the key
				// store is locked now): it stays on disk untouched, and the
				// operations this computer can read are still listed.
				continue
			}
			if err != nil {
				return agentToolFailure("journal_failed", "A saved operation could not be verified")
			}
			var record mcpDevelopmentRecord
			if json.Unmarshal(raw, &record) != nil || record.Format != "mdx-mcp-development/1" {
				return agentToolFailure("journal_failed", "A saved operation has an invalid format")
			}
			if record.Owner != session.Workspace {
				continue
			}
			verified, err := mcpDevelopmentRequestKey(record.Owner, record.RequestID)
			if err != nil || verified != key || !mcpDevelopmentAllowed(record.Name) {
				return agentToolFailure("journal_failed", "A saved operation identity is invalid")
			}
			runtime.mu.Lock()
			if active := runtime.active[key]; active != nil {
				record.State, record.UpdatedAt, record.CancelRequested = active.State, active.UpdatedAt, active.CancelRequested
			} else if record.State == "pending" {
				record.State = "unknown"
			}
			runtime.mu.Unlock()
			rows = append(rows, mcpOperationSummary{key: key, RequestID: record.RequestID, Tool: record.Name, State: record.State, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt, CancelRequested: record.CancelRequested})
			sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
			if len(rows) > limit+1 {
				rows = rows[:limit+1]
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return agentToolFailure("journal_failed", "Cannot finish reading the operation index")
		}
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[len(rows)-1].key
	}
	return agentToolResult(map[string]interface{}{"operations": rows, "next_cursor": next})
}
