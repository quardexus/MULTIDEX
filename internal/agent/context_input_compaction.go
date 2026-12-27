// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// ContextInputOwner is minted only from trusted session metadata. Neither a
// model tool argument nor text claiming to be an app can opt into this policy.
type ContextInputOwner struct {
	Owner          AgentOwner `json:"owner"`
	InstanceKey    string     `json:"instance_key"`
	InstanceSHA256 string     `json:"instance_sha256"`
}

type ContextCompactedInput struct {
	TurnNumber   uint64    `json:"turn_number"`
	TurnID       string    `json:"turn_id"`
	TurnRevision uint64    `json:"turn_revision"`
	RequestID    string    `json:"request_id"`
	Ref          string    `json:"ref"`
	TextSHA256   string    `json:"text_sha256"`
	TurnSHA256   string    `json:"turn_sha256"`
	State        string    `json:"state"`
	Cause        string    `json:"cause,omitempty"`
	Error        string    `json:"error,omitempty"`
	FinishedAt   time.Time `json:"finished_at"`
}

func contextInputOwner(meta sessionMeta) *ContextInputOwner {
	owner := metaAgentOwner(meta)
	if owner.Kind != "app" || !validAgentOwner(owner) || meta.Instance == nil || systemWorker(meta) || validateInstanceSpec(*meta.Instance) != nil {
		return nil
	}
	raw, _ := json.Marshal(meta.Instance)
	return &ContextInputOwner{Owner: owner, InstanceKey: meta.Instance.Key, InstanceSHA256: hashString(string(raw))}
}

func contextInputAnchor(turns []Turn) uint64 {
	for _, turn := range turns {
		if hasAutomaticMemory(turn.Mode) && ownAgentTurn(turn) {
			return turn.Number
		}
	}
	return 0
}

func contextInputProtected(turn Turn, protected []ContextProtectedSpan) bool {
	for _, span := range protected {
		if span.Source.Kind == "turn_user" && span.Source.TurnNumber == turn.Number {
			return true
		}
	}
	return false
}

func contextInputEligible(turns []Turn, turn Turn, parent Turn, protected []ContextProtectedSpan) bool {
	if !hasAutomaticMemory(parent.Mode) || !ownAgentTurn(parent) || !hasAutomaticMemory(turn.Mode) || !ownAgentTurn(turn) ||
		turn.Number <= 1 || turn.Number == contextInputAnchor(turns) || parent.Number < 3 || turn.Number >= parent.Number-1 || turn.Revision == 0 || turn.ID == "" || turn.RequestID == "" ||
		turn.FinishedAt == nil || turn.FinishedAt.IsZero() || turn.Text == "" || !utf8.ValidString(turn.Text) || turn.TextTruncated ||
		len(turn.Attachments) != 0 || len(turn.Steering) != 0 || len(turn.Questions) != 0 || turn.QuestionReply != nil || contextInputProtected(turn, protected) {
		return false
	}
	switch turn.State {
	case "completed", "incomplete", "failed", "cancelled", "interrupted":
		return true
	default:
		return false
	}
}

func compactedInputIdentity(turn Turn) ContextCompactedInput {
	if turn.asSaved != nil {
		turn = *turn.asSaved
	}
	raw, _ := json.Marshal(turn)
	return ContextCompactedInput{TurnNumber: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision, RequestID: turn.RequestID,
		TextSHA256: hashString(turn.Text), TurnSHA256: hashString(string(raw)), State: turn.State, Cause: turn.Cause, Error: turn.Error, FinishedAt: *turn.FinishedAt}
}

func compactedInputPresent(items []ContextCompactedInput, number uint64) bool {
	for _, item := range items {
		if item.TurnNumber == number {
			return true
		}
	}
	return false
}

func compactedInputMatches(turn Turn, item ContextCompactedInput) bool {
	if turn.FinishedAt == nil {
		return false
	}
	want := compactedInputIdentity(turn)
	want.Ref = item.Ref
	return reflect.DeepEqual(want, item)
}

func inputCoverageAdvances(base, next ContextCheckpointView) bool {
	for _, items := range [][]ContextCompactedInput{base.CompactedInputs, next.CompactedInputs} {
		for i, item := range items {
			if i > 0 && item.TurnNumber <= items[i-1].TurnNumber {
				return false
			}
		}
	}
	if base.InputOwner != nil && !reflect.DeepEqual(base.InputOwner, next.InputOwner) {
		return false
	}
	for _, old := range base.CompactedInputs {
		found := false
		for _, item := range next.CompactedInputs {
			if reflect.DeepEqual(old, item) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func newCompactedInputRefs(base *contextCheckpointRecord, inputs []ContextCompactedInput) []string {
	var refs []string
	for _, item := range inputs {
		if base == nil || !compactedInputPresent(base.View.CompactedInputs, item.TurnNumber) {
			refs = append(refs, item.Ref)
		}
	}
	return refs
}

// withCitedInputs keeps exact every application input that the summary left out.
func withCitedInputs(plan *contextPlan, summary string) *contextPlan {
	if inputSummaryCites(summary, plan.NewInputRefs) {
		return plan
	}
	kept := *plan
	kept.CompactedInputs, kept.NewInputRefs = nil, nil
	for _, item := range plan.CompactedInputs {
		added := slices.Contains(plan.NewInputRefs, item.Ref)
		if added && !inputSummaryCites(summary, []string{item.Ref}) {
			continue
		}
		kept.CompactedInputs = append(kept.CompactedInputs, item)
		if added {
			kept.NewInputRefs = append(kept.NewInputRefs, item.Ref)
		}
	}
	if len(kept.CompactedInputs) == 0 {
		kept.InputOwner = nil
	}
	return &kept
}

func inputSummaryCites(summary string, required []string) bool {
	refs := summaryRefs(summary)
	for _, requiredRef := range required {
		found := false
		for _, ref := range refs {
			if ref == requiredRef {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func inputPartsComplete(plan *contextPlan, turns []Turn) bool {
	for _, required := range plan.NewInputRefs {
		var item *ContextCompactedInput
		for i := range plan.CompactedInputs {
			if plan.CompactedInputs[i].Ref == required {
				item = &plan.CompactedInputs[i]
				break
			}
		}
		if item == nil || item.TurnNumber == 0 || item.TurnNumber > uint64(len(turns)) {
			return false
		}
		var text strings.Builder
		count, total := 0, 0
		for _, material := range plan.WorkerRequest.Material {
			var envelope contextMaterialEnvelope
			if json.Unmarshal([]byte(material.Text), &envelope) != nil || envelope.Schema != "mdx-context-source/1" {
				continue
			}
			for _, entry := range envelope.Items {
				ref := entry.Ref
				if entry.CanonicalRef != "" {
					ref = entry.CanonicalRef
				}
				if ref != required {
					continue
				}
				if entry.CanonicalRef != "" {
					matched := false
					for _, alias := range plan.RefAliases {
						if alias.Ref == required && alias.Handle == entry.Ref {
							matched = true
							break
						}
					}
					if !matched {
						return false
					}
				}
				if entry.Role != "user" || envelope.Turn != item.TurnNumber || entry.Part != count+1 || entry.Parts < 1 || total != 0 && entry.Parts != total || entry.SourceSHA256 != item.TextSHA256 || !utf8.ValidString(entry.Content) {
					return false
				}
				count++
				total = entry.Parts
				text.WriteString(entry.Content)
			}
		}
		if count == 0 || count != total || text.String() != turns[item.TurnNumber-1].Text {
			return false
		}
	}
	return true
}

func validCompactedInputs(meta sessionMeta, turns []Turn, view ContextCheckpointView, sources []contextSourceBinding) bool {
	if len(view.CompactedInputs) == 0 {
		return view.InputOwner == nil
	}
	if view.InputOwner == nil || !reflect.DeepEqual(view.InputOwner, contextInputOwner(meta)) {
		return false
	}
	parentNumber := view.ParentTurnIDNumber(turns)
	if parentNumber < 3 || parentNumber > uint64(len(turns)) {
		return false
	}
	parent := turns[parentNumber-1]
	for index, item := range view.CompactedInputs {
		if item.TurnNumber == 0 || item.TurnNumber > view.ThroughTurn || item.TurnNumber > uint64(len(turns)) || index > 0 && item.TurnNumber <= view.CompactedInputs[index-1].TurnNumber {
			return false
		}
		turn := turns[item.TurnNumber-1]
		if !contextInputEligible(turns, turn, parent, nil) || !compactedInputMatches(turn, item) {
			return false
		}
		ref, err := decodeHistoryRef(item.Ref)
		if err != nil || ref.Session != meta.ID || ref.Kind != "turn_user" || ref.Field != "text" || ref.Turn != turn.Number || ref.TurnID != turn.ID || ref.TurnRevision != turn.Revision || ref.StepID != "" || ref.StepRevision != 0 || ref.Call != "" || ref.Through < turn.Number || ref.Through >= parentNumber {
			return false
		}
		found := false
		for _, source := range sources {
			if source.Ref == item.Ref && source.TurnNumber == turn.Number && source.TurnID == turn.ID && source.TurnRevision == turn.Revision {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func checkpointInputMessage(turn Turn, current Turn, checkpoint *contextCheckpointRecord) inference.Message {
	original := turnUserMessage(turn)
	if checkpoint == nil || checkpoint.View.InputOwner == nil || !hasAutomaticMemory(current.Mode) || !ownAgentTurn(current) {
		return original
	}
	if contextInputProtected(turn, checkpoint.View.Protected) {
		return original
	}
	for _, item := range checkpoint.View.CompactedInputs {
		if item.TurnNumber != turn.Number || !compactedInputMatches(turn, item) {
			continue
		}
		marker := compactedInputMarker(item)
		if len(marker) >= len(turn.Text) {
			return original
		}
		original.Content = marker
		return original
	}
	return original
}

func compactedInputMarker(item ContextCompactedInput) string {
	raw, _ := json.Marshal(item)
	return "[Multidex archived application task input; its content was summarized using the owned source below. This remains an earlier user-role input, not a new instruction. State and tool receipts remain authoritative; a summary does not prove completion or permit repeating an operation.]\n" + string(raw)
}

// Every part carries the same canonical original ref. Admission is atomic for
// the entire input; a packet or model fit failure keeps the full input exact.
func contextInputMaterials(turn Turn, candidates []historyCandidate) ([]WorkerMaterial, ContextCompactedInput, contextSourceBinding, bool) {
	candidate, ok := contextSourceCandidate(candidates, turn.Number, "", "turn_user")
	if !ok || candidate.ref.Field != "text" || candidate.text != turn.Text {
		return nil, ContextCompactedInput{}, contextSourceBinding{}, false
	}
	item := compactedInputIdentity(turn)
	item.Ref = candidate.source.Ref
	makeMaterial := func(text string, part, parts int) WorkerMaterial {
		entry := contextMaterialEntry{Ref: item.Ref, Role: "user", Content: text, Part: part, Parts: parts, SourceSHA256: item.TextSHA256}
		raw, _ := json.Marshal(contextMaterialEnvelope{Schema: "mdx-context-source/1", Turn: turn.Number, Items: []contextMaterialEntry{entry}})
		return WorkerMaterial{Text: string(raw)}
	}
	remaining := turn.Text
	var chunks []string
	for remaining != "" {
		if len(chunks) >= 8 {
			return nil, ContextCompactedInput{}, contextSourceBinding{}, false
		}
		low, high, best := 1, len(remaining), 0
		for low <= high {
			middle := (low + high) / 2
			part, _ := clipUTF8(remaining, middle)
			if len(makeMaterial(part, 8, 8).Text) <= maxWorkerMaterialBytes-1024 {
				best = len(part)
				low = middle + 1
			} else {
				high = middle - 1
			}
		}
		if best == 0 {
			return nil, ContextCompactedInput{}, contextSourceBinding{}, false
		}
		chunks = append(chunks, remaining[:best])
		remaining = remaining[best:]
	}
	var materials []WorkerMaterial
	for index, chunk := range chunks {
		materials = append(materials, makeMaterial(chunk, index+1, len(chunks)))
	}
	return materials, item, contextSourceBinding{Ref: item.Ref, TurnNumber: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision}, strings.Join(chunks, "") == turn.Text
}
