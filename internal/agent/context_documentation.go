// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"sort"

	"github.com/quardexus/multidex/internal/appcontract"
)

// ContextCompactedStep identifies one complete, locally read documentation
// pair. It never changes the durable turn, intent or receipt. Omission is valid
// only while both original sources and their exact revisions still match.
type ContextCompactedStep struct {
	TurnNumber    uint64                `json:"turn_number"`
	TurnID        string                `json:"turn_id"`
	TurnRevision  uint64                `json:"turn_revision"`
	StepID        string                `json:"step_id"`
	StepRevision  uint64                `json:"step_revision"`
	Capability    string                `json:"capability"`
	ReplyRef      string                `json:"reply_ref"`
	ReceiptRef    string                `json:"receipt_ref"`
	ReplySHA256   string                `json:"reply_sha256"`
	ReceiptSHA256 string                `json:"receipt_sha256"`
	StepSHA256    string                `json:"step_sha256"`
	Source        *ContextReadSourcePin `json:"source,omitempty"`
}

func contextLocalReadStep(turn Turn, step ToolStep, name string) bool {
	if !contextSavedLocalRead(turn, step, name) {
		return false
	}
	contract, supported := ToolContractForMode(name, turn.Mode)
	return supported && sameContextJSON(contract, step.Intent.Contract)
}

// contextSavedLocalRead checks a local read against the contract saved with
// it, which an app update may have replaced since.
func contextSavedLocalRead(turn Turn, step ToolStep, name string) bool {
	if turn.State == "running" || turn.Number == 0 || turn.ID == "" || turn.Revision == 0 ||
		step.State != "completed" || step.FinishedAt == nil || step.FinishedAt.IsZero() || step.ID == "" || step.Revision == 0 || step.Revision > turn.Revision ||
		step.Request == nil || step.Intent == nil || step.Receipt == nil || !step.Receipt.OK || step.Receipt.Error != nil ||
		step.Receipt.MayHaveExecuted || step.HostOrigin || step.ArgsTruncated || step.ReplyTruncated || step.ResultTruncated || step.CommentaryTruncated ||
		step.Reply == "" || !json.Valid(step.Receipt.Result) || step.Intent.App != "" {
		return false
	}
	if step.Request.Name != name {
		return false
	}
	if step.Intent.Capability != name || step.Intent.CallID != "local:"+turn.ID+":"+step.ID || step.Receipt.CallID != step.Intent.CallID {
		return false
	}
	var definition struct {
		Input map[string]interface{} `json:"input"`
	}
	var args interface{}
	if json.Unmarshal(step.Intent.Contract, &definition) != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(step.Request.Args))
	decoder.UseNumber()
	var decodeErr error
	args, decodeErr = uniqueValue(decoder, 0)
	if decodeErr != nil {
		return false
	}
	if _, trailingErr := decoder.Token(); trailingErr != io.EOF {
		return false
	}
	normalized, err := appcontract.ApplyDefaultsAndValidate(definition.Input, args)
	if err != nil {
		return false
	}
	raw, _ := json.Marshal(normalized)
	return sameContextJSON(raw, step.Intent.Args)
}

func contextDocumentationStep(turn Turn, step ToolStep) bool {
	return contextLocalReadStep(turn, step, "instructions.read") || contextLocalReadStep(turn, step, "apps.describe")
}

func contextCompactionRead(turns []Turn, turn Turn, step ToolStep) (*ContextReadSourcePin, bool) {
	if contextDocumentationStep(turn, step) {
		return nil, true
	}
	pin, ok := contextSavedReadSource(turns, turn, step)
	if !ok {
		return nil, false
	}
	return &pin, true
}

func sameContextJSON(a, b []byte) bool {
	var x, y interface{}
	decode := func(raw []byte, value *interface{}) bool {
		if !json.Valid(raw) {
			return false
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		parsed, err := uniqueValue(d, 0)
		if err != nil {
			return false
		}
		if _, err = d.Token(); err != io.EOF {
			return false
		}
		*value = parsed
		return true
	}
	return decode(a, &x) && decode(b, &y) && reflect.DeepEqual(x, y)
}

func compactedStepIdentity(turn Turn, step ToolStep) ContextCompactedStep {
	raw, _ := json.Marshal(step.Receipt)
	whole, _ := json.Marshal(step)
	return ContextCompactedStep{TurnNumber: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision,
		StepID: step.ID, StepRevision: step.Revision, Capability: step.Request.Name,
		ReplySHA256: hashString(step.Reply), ReceiptSHA256: hashString(string(raw)), StepSHA256: hashString(string(whole))}
}

func compactedStepMatches(turn Turn, step ToolStep, selected ContextCompactedStep) bool {
	// StepSHA256 pins the contract the read was saved with.
	if !contextSavedLocalRead(turn, step, "instructions.read") && !contextSavedLocalRead(turn, step, "apps.describe") &&
		!(selected.Source != nil && contextSavedLocalRead(turn, step, "results.read")) {
		return false
	}
	want := compactedStepIdentity(turn, step)
	want.ReplyRef, want.ReceiptRef, want.Source = selected.ReplyRef, selected.ReceiptRef, selected.Source
	return reflect.DeepEqual(want, selected)
}

func cloneCompactedSteps(source []ContextCompactedStep) []ContextCompactedStep {
	out := append([]ContextCompactedStep(nil), source...)
	for i := range out {
		if out[i].Source != nil {
			pin := *out[i].Source
			out[i].Source = &pin
		}
	}
	return out
}

func compactedStepPresent(steps []ContextCompactedStep, turn uint64, stepID string) bool {
	for _, step := range steps {
		if step.TurnNumber == turn && step.StepID == stepID {
			return true
		}
	}
	return false
}

// compactionObservation is what the summary worker sees of a step: the
// observation itself, or for a tools/8 instruction read only its stub, since
// the topic can be read again and its body is never summarized.
func compactionObservation(turn Turn, step ToolStep) string {
	if stub, ok := instructionReadStub(turn, step); ok {
		return stub
	}
	return toolObservation(step)
}

// compactedInstructionStub is the stub that replaces a covered tools/8
// instruction read in place when its turn is replayed after a checkpoint.
func compactedInstructionStub(turn Turn, step ToolStep, coverage []ContextCompactedStep) (string, bool) {
	if step.Request == nil || step.Request.Name != "instructions.read" || !contextStepOmitted(turn, step, coverage) {
		return "", false
	}
	return instructionReadStub(turn, step)
}

func contextStepOmitted(turn Turn, step ToolStep, coverage []ContextCompactedStep) bool {
	for _, selected := range coverage {
		if selected.TurnNumber == turn.Number && selected.StepID == step.ID {
			return compactedStepMatches(turn, step, selected)
		}
	}
	return false
}

func sortCompactedSteps(steps []ContextCompactedStep) {
	sort.Slice(steps, func(i, j int) bool {
		if steps[i].TurnNumber != steps[j].TurnNumber {
			return steps[i].TurnNumber < steps[j].TurnNumber
		}
		return steps[i].StepID < steps[j].StepID
	})
}

func exactTurnInList(exact []ContextExactTurn, number uint64) bool {
	for _, item := range exact {
		if item.Number == number {
			return true
		}
	}
	return false
}

// A same-frontier checkpoint must add coverage, never replace/reorder it or
// merely change a summary. Existing tuples are immutable across every advance.
func compactedCoverageAdvances(base, next ContextCheckpointView) bool {
	if !inputCoverageAdvances(base, next) || next.ThroughTurn < base.ThroughTurn {
		return false
	}
	for _, items := range [][]ContextCompactedStep{base.CompactedSteps, next.CompactedSteps} {
		for i, item := range items {
			if i > 0 {
				previous := items[i-1]
				if item.TurnNumber < previous.TurnNumber || item.TurnNumber == previous.TurnNumber && item.StepID <= previous.StepID {
					return false
				}
			}
		}
	}
	for _, old := range base.ExactTurns {
		found := false
		for _, item := range next.ExactTurns {
			if item == old {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, old := range base.CompactedSteps {
		found := false
		for _, item := range next.CompactedSteps {
			if reflect.DeepEqual(item, old) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return next.ThroughTurn > base.ThroughTurn || len(next.CompactedSteps) > len(base.CompactedSteps) || len(next.CompactedInputs) > len(base.CompactedInputs)
}

func validCompactedSteps(session string, turns []Turn, view ContextCheckpointView) bool {
	if len(view.CompactedSteps) > 0 && view.ParentTurnIDNumber(turns) < 3 {
		return false
	}
	previous := ContextCompactedStep{}
	for index, selected := range view.CompactedSteps {
		if selected.TurnNumber == 0 || selected.TurnNumber > view.ThroughTurn || selected.TurnNumber >= view.ParentTurnIDNumber(turns)-1 || selected.TurnNumber > uint64(len(turns)) ||
			index > 0 && (selected.TurnNumber < previous.TurnNumber || selected.TurnNumber == previous.TurnNumber && selected.StepID <= previous.StepID) {
			return false
		}
		turn := turns[selected.TurnNumber-1]
		exact := false
		for _, item := range view.ExactTurns {
			if item.Number == turn.Number && item.ID == turn.ID && item.Revision == turn.Revision {
				exact = true
				break
			}
		}
		if !exact {
			return false
		}
		found := false
		for _, step := range turn.Steps {
			if step.ID == selected.StepID {
				found = compactedStepMatches(turn, step, selected)
				if found && selected.Source != nil {
					pin, ok := contextReadSourcePin(turns, turn, step)
					found = ok && pin == *selected.Source
				}
				break
			}
		}
		if !found {
			return false
		}
		if selected.Source != nil {
			pin := selected.Source
			pinned := false
			for _, item := range view.ExactTurns {
				if item.Number == pin.TurnNumber && item.ID == pin.TurnID && item.Revision == pin.TurnRevision {
					pinned = true
					break
				}
			}
			if !pinned || compactedStepPresent(view.CompactedSteps, pin.TurnNumber, pin.StepID) {
				return false
			}
		}
		for kind, textRef := range map[string]string{"step_reply": selected.ReplyRef, "step_receipt": selected.ReceiptRef} {
			ref, err := decodeHistoryRef(textRef)
			if err != nil || ref.Session != session || ref.Kind != kind || ref.Turn != turn.Number || ref.TurnID != turn.ID || ref.TurnRevision != turn.Revision ||
				ref.StepID != selected.StepID || ref.StepRevision != selected.StepRevision || ref.Through < turn.Number || ref.Through >= view.ParentTurnIDNumber(turns) || ref.Call != "" || ref.Seq != 0 || ref.Bytes != 0 || ref.Field != "step:"+selected.StepID+":"+map[string]string{"step_reply": "reply", "step_receipt": "receipt"}[kind] {
				return false
			}
		}
		previous = selected
	}
	return true
}

func compactedSourcesPinned(steps []ContextCompactedStep, sources []contextSourceBinding) bool {
	for _, step := range steps {
		for _, ref := range []string{step.ReplyRef, step.ReceiptRef} {
			found := false
			for _, source := range sources {
				if source.Ref == ref && source.TurnNumber == step.TurnNumber && source.TurnID == step.TurnID && source.TurnRevision == step.TurnRevision {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

func contextDocumentationMaterial(turns []Turn, turn Turn, step ToolStep, candidates []historyCandidate) (WorkerMaterial, ContextCompactedStep, []contextSourceBinding, []string, bool) {
	pin, eligible := contextCompactionRead(turns, turn, step)
	if !eligible {
		return WorkerMaterial{}, ContextCompactedStep{}, nil, nil, false
	}
	selected := compactedStepIdentity(turn, step)
	selected.Source = pin
	envelope := contextMaterialEnvelope{Schema: "mdx-context-source/1", Turn: turn.Number}
	var bindings []contextSourceBinding
	var refs []string
	for _, item := range []struct{ kind, role, content string }{{"step_reply", "assistant", step.Reply}, {"step_receipt", "user", compactionObservation(turn, step)}} {
		candidate, ok := contextSourceCandidate(candidates, turn.Number, step.ID, item.kind)
		if !ok {
			return WorkerMaterial{}, ContextCompactedStep{}, nil, nil, false
		}
		ref := candidate.source.Ref
		if item.kind == "step_reply" {
			selected.ReplyRef = ref
		} else {
			selected.ReceiptRef = ref
		}
		envelope.Items = append(envelope.Items, contextMaterialEntry{Ref: ref, Role: item.role, Content: item.content})
		bindings = append(bindings, contextSourceBinding{Ref: ref, TurnNumber: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision})
		refs = append(refs, ref)
	}
	raw, _ := json.Marshal(envelope)
	if len(raw) > maxWorkerMaterialBytes {
		return WorkerMaterial{}, ContextCompactedStep{}, nil, nil, false
	}
	return WorkerMaterial{Text: string(raw)}, selected, bindings, refs, true
}

// Merge only complete source pairs from the same turn. Never clip evidence to
// make a packet fit; an unadmitted pair remains exact in the parent.
func appendContextDocumentationMaterial(worker WorkerRequest, material WorkerMaterial) WorkerRequest {
	worker.Material = append([]WorkerMaterial(nil), worker.Material...)
	if len(worker.Material) > 0 {
		var a, b contextMaterialEnvelope
		last := len(worker.Material) - 1
		if json.Unmarshal([]byte(worker.Material[last].Text), &a) == nil && json.Unmarshal([]byte(material.Text), &b) == nil && a.Schema == "mdx-context-source/1" && b.Schema == a.Schema && a.Turn == b.Turn {
			a.Items = append(a.Items, b.Items...)
			raw, _ := json.Marshal(a)
			if len(raw) <= maxWorkerMaterialBytes {
				worker.Material[last].Text = string(raw)
				return worker
			}
		}
	}
	worker.Material = append(worker.Material, material)
	return worker
}
