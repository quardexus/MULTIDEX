// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Quoted examples are not executable controls. While the model has selected
// actual work, a fenced control reply needs a format correction instead of
// silently ending that work. Only a subsequent standalone reply can execute.
func parseToolReplyForTurn(reply, mode string, conv *conversation, run *activeTurn) (*ToolRequest, error) {
	request, err := parseToolReplyForMode(reply, mode)
	if err != nil && conv != nil && run != nil {
		if named := settleNamelessCall(err, liveReasoning(conv, run), lastStep(conv, run), mode); named != nil {
			return named, nil
		}
	}
	if request != nil || err != nil || !hasAutomaticMemory(mode) || conv == nil || run == nil || !hasFencedToolControl(reply) {
		return request, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if run == nil || conv.active != run || len(conv.turns) == 0 || conv.turns[len(conv.turns)-1].ID != run.id {
		return nil, nil
	}
	if !fencedToolWorkSelected(conv.turns[len(conv.turns)-1], conv.durable) {
		return nil, nil
	}
	return nil, fmt.Errorf("tool control was placed inside a code fence while carrying out the task; nothing was executed. Return one complete tool_call JSON object as the entire reply, without prose or fences. If you are only explaining or quoting a call, select answer activity with activity.set, then give the example")
}

// Activity intentionally persists across replies: requiring a fresh selection
// would miss a follow-up continuing the same work. It permits only a bounded
// correction, never dispatch. The model can select answer before giving an
// example. A plan alone must be confirmed in the current request epoch.
func fencedToolWorkSelected(turn Turn, durable uint64) bool {
	afterStep := 0
	for _, input := range turn.Steering {
		afterStep = max(afterStep, input.AfterStep)
	}
	if afterStep < 0 || afterStep > len(turn.Steps) {
		return false
	}
	activity := cloneActivity(turn.Activity)
	for _, step := range turn.Steps {
		if step.Revision == 0 || step.Revision > durable || step.FinishedAt == nil || step.Intent == nil || step.Intent.Capability != "activity.set" {
			continue
		}
		selected := turnActivity(Turn{Steps: []ToolStep{step}})
		var intent struct {
			Mode string `json:"mode"`
		}
		if selected == nil || json.Unmarshal(step.Intent.Args, &intent) != nil {
			continue
		}
		expected, err := activityFromMode(intent.Mode)
		if err == nil && expected == *selected {
			activity = selected
		}
	}
	if activity != nil {
		return activity.Mode == "build" || activity.Mode == "control"
	}
	turn.Steps = turn.Steps[afterStep:]
	plan := projectPlan([]Turn{turn}, durable)
	if plan != nil {
		return activeTaskPlan(plan)
	}
	return false
}

// Recognise only a top-level control body in a JSON/unlabelled fence. Code
// samples, quoted fences, nested data and inline literals stay ordinary text.
// This is detection for recovery, not extraction or validation for dispatch.
func hasFencedToolControl(text string) bool {
	var fence byte
	length, bodyStart, offset, inlineLength := 0, 0, 0, 0
	jsonFence := false
	for rest := text; rest != ""; {
		line, next, newline := strings.Cut(rest, "\n")
		body := strings.TrimLeft(line, " ")
		fenceLine := false
		if inlineLength == 0 && len(line)-len(body) <= 3 && len(body) > 0 && (body[0] == '`' || body[0] == '~') {
			run := repeatedToolDelimiter(body)
			if length == 0 && run >= 3 {
				fenceLine = true
				fence, length = body[0], run
				info := strings.TrimSpace(body[run:])
				jsonFence = info == "" || strings.EqualFold(info, "json")
				bodyStart = offset + len(line)
				if newline {
					bodyStart++
				}
			} else if body[0] == fence && run >= length && strings.TrimSpace(body[run:]) == "" {
				fenceLine = true
				if jsonFence && fencedToolEnvelope(strings.TrimSpace(text[bodyStart:offset])) {
					return true
				}
				fence, length, jsonFence = 0, 0, false
			}
		}
		if length == 0 && !fenceLine {
			for i := 0; i < len(line); i++ {
				if line[i] != '`' {
					continue
				}
				run := repeatedToolDelimiter(line[i:])
				if inlineLength == 0 {
					inlineLength = run
				} else if inlineLength == run {
					inlineLength = 0
				}
				i += run - 1
			}
		}
		offset += len(line)
		if newline {
			offset++
		}
		rest = next
	}
	return false
}

func fencedToolEnvelope(text string) bool {
	body, prefixed := stripToolCallJSONPrefix(text)
	if prefixed {
		text = body
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	value, err := uniqueValue(decoder, 0)
	object, ok := value.(map[string]interface{})
	if err != nil || !ok {
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false
	}
	if prefixed && implicitToolEnvelope(object, memoryAutoToolsMode) {
		key := toolArgumentKey(object)
		_, ok = object[key].(map[string]interface{})
		return key != "" && len(object) == 2 && ok
	}
	if len(object) == 2 {
		if kind, hasType := object["type"].(string); hasType && kind != "tool_call" {
			if _, known := ToolContractForMode(kind, memoryAutoToolsMode); known {
				if _, hasArgs := object["args"].(map[string]interface{}); hasArgs {
					return true
				}
			}
		}
	}
	if len(object) != 3 || object["type"] != "tool_call" {
		return false
	}
	name, ok := object["tool"].(string)
	if !ok || name == "" {
		return false
	}
	_, ok = object[toolArgumentKey(object)].(map[string]interface{})
	return ok
}
