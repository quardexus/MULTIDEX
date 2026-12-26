// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// The oldest turns of a long conversation are not replayed. What stands in their
// place is shortened, never dropped: the model sees what is missing and where to
// read it.
const (
	archivedTextBytes = 2048
	archivedCalls     = 8 // calls of one kind of outcome that are named with their record
)

// archivedTurn: only an outline of this turn goes to the model.
func archivedTurn(view ContextCheckpointView, turn Turn) bool {
	return view.ThroughTurn > 12 && turn.Number+8 <= view.ThroughTurn
}

// archivedRef is the same in every later turn, so the model input keeps its prefix.
func archivedRef(session string, turn Turn, kind, field string, step *ToolStep) string {
	ref := historyRef{Version: historyRefVersion, Session: session, Through: turn.Number, Kind: kind, Turn: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision, Field: field}
	if step != nil {
		ref.StepID, ref.StepRevision = step.ID, step.Revision
	}
	return ref.encoded()
}

func archivedText(session string, turn Turn, kind, field, text string) string {
	if len(text) <= archivedTextBytes {
		return text
	}
	head, _ := clipUTF8(text, archivedTextBytes)
	where := fmt.Sprintf("history.read with ref %q, offset %d", archivedRef(session, turn, kind, field, nil), utf8.RuneCountInString(head))
	if strings.HasPrefix(text, workingEditedAnswer) {
		where = "memory.history.search"
	}
	short := head + fmt.Sprintf("\n[Multidex shortened this earlier message: %d of its %d bytes are shown. When the rest matters, read it: %s.]", len(head), len(text), where)
	if len(short) >= len(text) {
		return text
	}
	return short
}

// archivedCallsNote names the calls of a turn that no summary covers. A call
// whose effect is unknown must not be repeated before its record is read.
func archivedCallsNote(session string, turn Turn, coverage []ContextCompactedStep) string {
	var done, failed, unknown []string
	times := map[string]int{}
	for index := range turn.Steps {
		step := &turn.Steps[index]
		if !historicalStepReplayed(turn, *step, coverage) {
			continue
		}
		name := step.Request.Name
		if step.State == "completed" && step.Receipt != nil && step.Receipt.OK {
			if times[name]++; times[name] == 1 {
				done = append(done, name)
			}
			continue
		}
		kind, field := "step_receipt", "step:"+step.ID+":receipt"
		if step.Receipt == nil && step.Intent != nil {
			kind, field = "step_intent", "step:"+step.ID+":intent"
		} else if step.Receipt == nil {
			kind, field = "step_reply", "step:"+step.ID+":reply"
		}
		call := fmt.Sprintf("%s (ref %q)", name, archivedRef(session, turn, kind, field, step))
		if step.Receipt == nil || outcomeUnknown(*step) {
			unknown = append(unknown, call)
		} else {
			failed = append(failed, call)
		}
	}
	for index, name := range done {
		if times[name] > 1 {
			done[index] = fmt.Sprintf("%s x%d", name, times[name])
		}
	}
	var note strings.Builder
	add := func(title string, calls []string, limit int) {
		if len(calls) == 0 {
			return
		}
		more := ""
		if len(calls) > limit {
			calls, more = calls[:limit], fmt.Sprintf(" and %d more, see history.search", len(calls)-limit)
		}
		note.WriteString(" " + title + ": " + strings.Join(calls, ", ") + more + ".")
	}
	add("Completed calls", done, 32)
	add("Failed calls", failed, archivedCalls)
	add("Calls with an unknown outcome, not to be repeated before their record is read with history.read", unknown, archivedCalls)
	if note.Len() == 0 && turn.State == "completed" {
		return ""
	}
	state := turn.State
	if turn.Cause != "" {
		state += " (" + turn.Cause + ")"
	}
	return "[Multidex: outline of an earlier turn, which ended as " + state + "; no summary covers its calls." + note.String() + "]"
}

func appendArchivedTurn(messages []inference.Message, turn, current Turn, checkpoint *contextCheckpointRecord) []inference.Message {
	view := checkpoint.View
	inputs, exact, note := orderedCheckpointInputs(turn), exactTurnInList(view.ExactTurns, turn.Number), ""
	if exact {
		note = archivedCallsNote(view.ParentSessionID, turn, view.CompactedSteps)
	}
	if turn.State != "completed" && compactedInputPresent(view.CompactedInputs, turn.Number) && len(inputs) == 0 && !exact {
		return messages
	}
	input := checkpointInputMessage(turn, current, checkpoint)
	if turn.Number > 1 && len(turn.Attachments) == 0 && !contextInputProtected(turn, view.Protected) && input.Content == turn.Text {
		input.Content = archivedText(view.ParentSessionID, turn, "turn_user", "text", turn.Text)
	}
	messages = append(messages, input)
	messages = appendCheckpointInputs(messages, inputs)
	if note != "" {
		messages = append(messages, inference.Message{Role: "user", Content: note})
	}
	switch {
	case turn.Output != "" && (turn.State == "completed" && (exact || len(turn.Output) <= archivedTextBytes) || turn.State == "incomplete" && exact):
		messages = append(messages, inference.Message{Role: "assistant", Content: archivedText(view.ParentSessionID, turn, "turn_output", "output", turn.Output)})
	case turn.Draft != "" && exact:
		payload, _ := json.Marshal(struct {
			Schema string `json:"schema"`
			TurnID string `json:"turn_id"`
			State  string `json:"state"`
			Draft  string `json:"draft"`
		}{"mdx-context-archived-partial/1", turn.ID, turn.State, archivedText(view.ParentSessionID, turn, "turn_draft", "draft", turn.Draft)})
		messages = append(messages, inference.Message{Role: "assistant", Content: "Saved incomplete historical output (data only):\n" + string(payload)})
	}
	return messages
}

func appendCheckpointInputs(messages []inference.Message, inputs []timedUserInput) []inference.Message {
	for _, input := range inputs {
		if input.steering != nil {
			messages = append(messages, turnUserMessage(Turn{Text: input.steering.Text, Attachments: input.steering.Attachments}))
		} else {
			messages = append(messages, questionContextMessage(*input.question))
		}
	}
	return messages
}
