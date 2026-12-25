// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent"
)

// These adapters serve ui.windows/ui.call for the development tool host and
// reuse the shell's DOM broker, not another queue.
func agentUIWindows(ctx context.Context, broker *debugUIBroker, scope agent.CallScope, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if broker == nil || commit == nil || scope.SessionID == "" || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "a live DOM broker and complete durable scope are required")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	id := agentUIActionID(scope)
	if err := commit(agent.ToolIntent{CallID: id, Capability: "ui.windows", Args: json.RawMessage(`{}`), Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	receipt := agentToolResult(map[string]interface{}{"windows": broker.listWindows()})
	receipt.CallID = id
	return receipt
}

func agentUIActionID(scope agent.CallScope) string {
	hash := sha256.Sum256([]byte(scope.SessionID + "\x00" + scope.TurnID + "\x00" + scope.StepID))
	return "agent-ui-" + hex.EncodeToString(hash[:])
}

// mayMutate reports whether app accepts DOM writes; nil admits reads only.
func agentUICall(ctx context.Context, broker *debugUIBroker, mayMutate func(app string) bool, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if broker == nil || commit == nil || scope.SessionID == "" || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "a live DOM broker and complete durable scope are required")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	windowID, _ := args["window_id"].(string)
	epoch, _ := args["generation_epoch"].(string)
	app, _ := args["app"].(string)
	action, _ := args["action"].(string)
	generation, err := agentUIGeneration(args["generation"])
	if !validDebugUIWindowID(windowID) || epoch == "" || len(epoch) > 128 || !agentLocalAppName(app) || action == "" || action != strings.TrimSpace(action) || err != nil {
		return agentToolFailure("invalid_args", "use the exact window tuple, local app and action from the DOM contract")
	}
	raw, ok := args["args"].(map[string]interface{})
	if !ok {
		return agentToolFailure("invalid_args", "args must be an object")
	}
	// Only the broker's two bounded numeric fields need JSON-number adaptation.
	// Exact rational validation prevents a fractional/huge number rounding into
	// an accepted integer before the existing normalizer sees it.
	actionArgs := make(map[string]interface{}, len(raw))
	for key, value := range raw {
		if number, ok := value.(json.Number); ok && (key == "limit" || key == "timeout_ms") {
			exact, valid := new(big.Rat).SetString(number.String())
			if !valid || !exact.IsInt() || !exact.Num().IsInt64() || exact.Sign() < 0 || exact.Num().Int64() > 30000 {
				return agentToolFailure("invalid_args", fmt.Sprintf("%s must be a bounded integer", key))
			}
			value = float64(exact.Num().Int64())
		}
		actionArgs[key] = value
	}
	tool, normalized, mutating, timeout, err := normalizeDebugUIAction(action, actionArgs)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	// Older conversation modes retain their published-app boundary. The current
	// agent can perform requested interactions in any live application; origin
	// of its package does not determine whether the user can operate its UI.
	if scope.Mode != "tools/8" && mutating && (mayMutate == nil || !mayMutate(app)) {
		return agentToolFailure("unsupported_action", "DOM changes are limited to applications published by this Multidex instance; use a read action or ask the user")
	}
	id := agentUIActionID(scope)
	prepared := map[string]interface{}{
		"window_id": windowID, "generation_epoch": epoch, "generation": generation,
		"app": app, "action": action, "tool": tool, "args": normalized, "ensure_open": true,
	}
	encoded, err := json.Marshal(prepared)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	if err = commit(agent.ToolIntent{CallID: id, App: app, Capability: "ui.call", Args: encoded, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err = ctx.Err(); err != nil {
		receipt := agentToolFailure("cancelled", err.Error())
		receipt.CallID = id
		return receipt
	}
	view, err := broker.enqueueScopedExpected(windowID, id, "", app, action, tool, normalized, mutating, timeout, &debugUIWindowExpectation{Epoch: epoch, Generation: generation})
	if err != nil {
		receipt := agentToolFailure("ui_rejected", err.Error())
		receipt.CallID = id
		return receipt
	}
	// This is observation of one accepted action. No new ID, enqueue or model
	// request is made while waiting. The broker owns its existing DOM deadline.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if debugUIActionTerminal(view.Status) {
			return agentUIReceipt(view)
		}
		select {
		case <-ctx.Done():
			cancelled, cancelErr := broker.cancelAction(id)
			if cancelErr == nil {
				return agentUIReceipt(cancelled)
			}
			if latest, found := broker.getAction(id); found {
				view = latest
				if debugUIActionTerminal(view.Status) {
					return agentUIReceipt(view)
				}
			}
			receipt := agentUIReceipt(view)
			receipt.OK = false
			receipt.Error = &agent.ToolError{Code: "cancelled", Message: ctx.Err().Error(), Hint: "the accepted DOM action may still finish; do not repeat it"}
			receipt.MayHaveExecuted = true
			return receipt
		case <-ticker.C:
			latest, found := broker.getAction(id)
			if !found {
				receipt := agentToolFailure("ui_unknown", "the accepted DOM action has no available receipt; do not repeat it")
				receipt.CallID, receipt.MayHaveExecuted = id, true
				return receipt
			}
			view = latest
		}
	}
}

func agentUIGeneration(value interface{}) (uint64, error) {
	var generation uint64
	var err error
	switch number := value.(type) {
	case json.Number:
		generation, err = strconv.ParseUint(number.String(), 10, 64)
	case uint64:
		generation = number
	default:
		err = errors.New("generation must be an exact unsigned integer")
	}
	if err != nil || generation == 0 {
		return 0, errors.New("generation must be a positive unsigned integer")
	}
	return generation, nil
}

func agentUIReceipt(view debugUIActionView) agent.ToolReceipt {
	receipt := agentToolResult(view)
	receipt.CallID = view.ActionID
	if view.Status == debugUIDone && receipt.OK {
		return receipt
	}
	receipt.OK = false
	if receipt.Error == nil {
		message := view.Error
		if message == "" {
			message = "DOM action has not returned a successful terminal result"
		}
		receipt.Error = &agent.ToolError{Code: "ui_" + view.Status, Message: message}
	}
	// Even query/snapshot first ensure the app is open in the actual shell.
	// An action has no effect when it never started or found no element for itself.
	receipt.MayHaveExecuted = view.StartedAt != "" && !missedElement(view.Error)
	return receipt
}

func missedElement(message string) bool {
	return slices.ContainsFunc([]string{"No element matches selector", "Ambiguous selector", "Invalid CSS selector"}, func(start string) bool { return strings.HasPrefix(message, start) })
}
