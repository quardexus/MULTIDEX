// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"strings"
)

func memoryControlTool(name string) bool {
	for _, prefix := range []string{"instructions.", "memory.", "activity.", "plan.", "context.", "history.", "workers."} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	// The question text is model-authored. Actual answers are separate owned
	// turn_user records, and can be retained without treating prompts as facts.
	return name == "user.ask"
}

// Resolve saved-result wrappers to their original tool, including chains.
// Unknown, cyclic and malformed result references are not independent evidence.
func memoryHistoryTools(candidates []historyCandidate) map[string]string {
	requests := map[string]*ToolRequest{}
	for _, candidate := range candidates {
		if candidate.request != nil {
			requests[candidate.source.TurnID+"/"+candidate.source.StepID] = candidate.request
		}
	}
	resolved, visiting := map[string]string{}, map[string]bool{}
	var resolve func(string) string
	resolve = func(ref string) string {
		if name, ok := resolved[ref]; ok {
			return name
		}
		request := requests[ref]
		if request == nil || visiting[ref] {
			return ""
		}
		visiting[ref] = true
		name := request.Name
		if name == "results.read" {
			var args struct {
				Ref string `json:"ref"`
			}
			name = ""
			if json.Unmarshal(request.Args, &args) == nil && args.Ref != "" {
				name = resolve(args.Ref)
			}
		}
		delete(visiting, ref)
		resolved[ref] = name
		return name
	}
	for ref := range requests {
		resolve(ref)
	}
	return resolved
}

func memoryAutomaticHistoryCandidate(candidate historyCandidate, tools map[string]string) bool {
	switch candidate.source.Kind {
	case "step_intent", "step_reply":
		return false // Assistant-authored control data is not a new fact.
	case "step_receipt":
		if candidate.request == nil {
			return true // Preserve older external receipts without request metadata.
		}
		name := candidate.request.Name
		if name == "results.read" {
			name = tools[candidate.source.TurnID+"/"+candidate.source.StepID]
			return name != "" && !memoryControlTool(name)
		}
		return !memoryControlTool(name)
	case "turn_user":
		if strings.HasPrefix(candidate.source.Field, "question:") {
			_, raw, ok := strings.Cut(candidate.text, "\n")
			var question struct {
				State   string                     `json:"state"`
				Answers map[string]json.RawMessage `json:"answers"`
			}
			return ok && json.Unmarshal([]byte(raw), &question) == nil && question.State == "answered" && len(question.Answers) > 0
		}
	}
	return true
}
