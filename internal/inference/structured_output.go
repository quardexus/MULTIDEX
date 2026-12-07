// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// StructuredOutputContract names one closed, host-owned response schema. The
// version is part of the name so a future shape cannot silently reinterpret a
// durable worker packet or archived request.
type StructuredOutputContract string

const (
	StructuredOutputContextSummary           StructuredOutputContract = "mdx-context-summary/1"
	StructuredOutputMemorySelection          StructuredOutputContract = "mdx-memory-selection/1"
	StructuredOutputMemoryFirstNoteSelection StructuredOutputContract = "mdx-memory-first-note-selection/1"
	StructuredOutputMemoryRecord             StructuredOutputContract = "mdx-memory-record/1"
	StructuredOutputMemoryRecordReview       StructuredOutputContract = "mdx-memory-record/2"
	StructuredOutputMemoryReflection         StructuredOutputContract = "mdx-memory-reflection/1"
	StructuredOutputMemoryRegroup            StructuredOutputContract = "mdx-memory-regroup-plan/1"
	StructuredOutputMemoryFirstNote          StructuredOutputContract = "mdx-memory-first-note/1"
	StructuredOutputMemoryFirstNoteRequired  StructuredOutputContract = "mdx-memory-first-note/2"
	StructuredOutputMemoryFirstNoteHostPath  StructuredOutputContract = "mdx-memory-first-note/3"
	StructuredOutputMemoryRecall             StructuredOutputContract = "mdx-memory-recall/1"
)

// StructuredOutput is the exact provider-independent contract archived for a
// call. Callers cannot substitute a same-named schema: Registry revalidates it
// against the immutable table and bounded host-owned parameters immediately
// before provider resolution. Unparameterized archived contracts stay exact.
type StructuredOutput struct {
	Contract          StructuredOutputContract `json:"contract"`
	Name              string                   `json:"name"`
	Schema            json.RawMessage          `json:"schema"`
	SourceRefs        []string                 `json:"source_refs,omitempty"`
	SelectedSourceRef string                   `json:"selected_source_ref,omitempty"`
}

var structuredOutputDefinitions = map[StructuredOutputContract]struct {
	name   string
	schema string
}{
	StructuredOutputContextSummary: {
		name:   "mdx_context_summary_1",
		schema: contextSummaryOutputSchema,
	},
	StructuredOutputMemorySelection: {
		name:   "mdx_memory_selection_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-selection/1"},"state":{"type":"string","enum":["selected","need_more_data"]},"reads":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":1,"maximum":4096}},"required":["ref","offset","limit"]}},"reason":{"type":"string"}},"required":["schema","state","reads"]}`,
	},
	StructuredOutputMemoryFirstNoteSelection: {
		name:   "mdx_memory_first_note_selection_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-first-note-selection/1"},"ref":{"type":"string"},"reason":{"type":"string","minLength":1,"maxLength":1024,"pattern":"\\S"}},"required":["schema","ref","reason"]}`,
	},
	StructuredOutputMemoryRecord: {
		name:   "mdx_memory_record_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-record/1"},"state":{"type":"string","enum":["complete","need_more_data"]},"reason":{"type":"string"},"next_cache":{"type":"string"},"notes":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"expected_revision":{"type":"integer","minimum":0},"content":{"type":"string"},"patch":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"before":{"type":"string"},"after":{"type":"string"}},"required":["ref","offset","before","after"]}},"required":["path","expected_revision"]}}},"required":["schema","state","next_cache","notes"]}`,
	},
	StructuredOutputMemoryRecordReview: {
		name:   "mdx_memory_record_2",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-record/2"},"state":{"type":"string","enum":["complete","need_more_data","needs_reflection"]},"reason":{"type":"string"},"next_cache":{"type":"string"},"notes":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"expected_revision":{"type":"integer","minimum":0},"content":{"type":"string"},"patch":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"before":{"type":"string"},"after":{"type":"string"}},"required":["ref","offset","before","after"]}},"required":["path","expected_revision"]}},"conflicts":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"text":{"type":"string","minLength":1,"maxLength":4096},"incoming":{"type":"string","minLength":1,"maxLength":4096},"reason":{"type":"string","minLength":1,"maxLength":1024}},"required":["ref","offset","text","incoming","reason"]}}},"required":["schema","state","next_cache","notes","conflicts"]}`,
	},
	StructuredOutputMemoryReflection: {
		name:   "mdx_memory_reflection_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-reflection/1"},"state":{"type":"string","enum":["complete","need_more_data"]},"reason":{"type":"string","maxLength":1024},"assessments":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"verdict":{"type":"string","enum":["supersedes","coexists","uncertain"]},"reason":{"type":"string","minLength":1,"maxLength":1024}},"required":["ref","verdict","reason"]}}},"required":["schema","state","assessments"]}`,
	},
	StructuredOutputMemoryRegroup: {
		name:   "mdx_memory_regroup_plan_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-regroup-plan/1"},"state":{"type":"string","const":"complete"},"reason":{"type":"string"},"next_cache":{"type":"string","const":""},"notes":{"type":"array","minItems":1,"maxItems":9,"items":{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"expected_revision":{"type":"integer","const":0},"content":{"type":"string"}},"required":["path","expected_revision","content"]}}},"required":["schema","state","next_cache","notes"]}`,
	},
	StructuredOutputMemoryFirstNote: {
		name:   "mdx_memory_first_note_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-first-note/1"},"state":{"type":"string","enum":["complete","need_more_data"]},"reason":{"type":"string"},"notes":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"ref":{"type":"string"}},"required":["path","ref"]}}},"required":["schema","state","notes"]}`,
	},
	StructuredOutputMemoryFirstNoteRequired: {
		name:   "mdx_memory_first_note_2",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-first-note/2"},"state":{"type":"string","const":"complete"},"reason":{"type":"string"},"notes":{"type":"array","minItems":1,"maxItems":1,"items":{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"ref":{"type":"string"}},"required":["path","ref"]}}},"required":["schema","state","notes"]}`,
	},
	StructuredOutputMemoryFirstNoteHostPath: {
		name:   "mdx_memory_first_note_3",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-first-note/3"},"state":{"type":"string","const":"complete"},"notes":{"type":"array","minItems":1,"maxItems":1,"items":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"}},"required":["ref"]}}},"required":["schema","state","notes"]}`,
	},
	StructuredOutputMemoryRecall: {
		name:   "mdx_memory_recall_1",
		schema: `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-memory-recall/1"},"state":{"type":"string","enum":["complete","need_more_data"]},"reason":{"type":"string"},"next_cache":{"type":"string"},"items":{"type":"array","maxItems":8,"items":{"type":"object","additionalProperties":false,"properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"text":{"type":"string"}},"required":["ref","offset","text"]}}},"required":["schema","state","next_cache","items"]}`,
	},
}

func StructuredOutputForContract(contract StructuredOutputContract) (*StructuredOutput, error) {
	definition, ok := structuredOutputDefinitions[contract]
	if !ok {
		return nil, fmt.Errorf("structured output contract %q is unsupported", contract)
	}
	return &StructuredOutput{Contract: contract, Name: definition.name, Schema: json.RawMessage([]byte(definition.schema))}, nil
}

// StructuredOutputForSourceRefs binds the mandatory first-note schema to the
// exact candidate handles advertised in its durable worker packet. Candidate
// handles are always the consecutive bounded sequence c1..cN; arbitrary schema
// overrides and arbitrary source identifiers are never accepted.
func StructuredOutputForSourceRefs(contract StructuredOutputContract, refs []string) (*StructuredOutput, error) {
	if (contract != StructuredOutputMemoryFirstNoteRequired && contract != StructuredOutputMemoryFirstNoteHostPath && contract != StructuredOutputMemoryFirstNoteSelection) || len(refs) == 0 || len(refs) > 8 {
		return nil, fmt.Errorf("structured output source refs require a bounded mandatory first-note selection")
	}
	for index, ref := range refs {
		if ref != fmt.Sprintf("c%d", index+1) {
			return nil, fmt.Errorf("structured output source refs differ from the bounded candidate handles")
		}
	}
	output, err := StructuredOutputForContract(contract)
	if err != nil {
		return nil, err
	}
	refSlot := []byte(`"ref":{"type":"string"}`)
	if bytes.Count(output.Schema, refSlot) != 1 {
		return nil, fmt.Errorf("mandatory first-note schema lacks its unique source ref slot")
	}
	choices := append([]string{}, refs...)
	if contract == StructuredOutputMemoryFirstNoteSelection {
		choices = append(choices, "missing_evidence")
	}
	enum, err := json.Marshal(choices)
	if err != nil {
		return nil, err
	}
	output.Schema = bytes.Replace(output.Schema, refSlot,
		[]byte(`"ref":{"type":"string","enum":`+string(enum)+`}`), 1)
	output.SourceRefs = append([]string{}, refs...)
	return output, nil
}

// StructuredOutputForSelectedSourceRef carries a selector's exact decision to
// the apply worker. It narrows the archived candidate enum to one member without
// changing any unparameterized or previously archived contract.
func StructuredOutputForSelectedSourceRef(contract StructuredOutputContract, refs []string, selected string) (*StructuredOutput, error) {
	output, err := StructuredOutputForSourceRefs(contract, refs)
	if err != nil {
		return nil, err
	}
	if selected == "" {
		return output, nil
	}
	if contract != StructuredOutputMemoryFirstNoteHostPath {
		return nil, fmt.Errorf("selected source ref requires the host-path first-note contract")
	}
	found := false
	for _, ref := range refs {
		found = found || ref == selected
	}
	if !found {
		return nil, fmt.Errorf("selected source ref is absent from the candidate binding")
	}
	oldEnum, _ := json.Marshal(refs)
	newEnum, _ := json.Marshal([]string{selected})
	output.Schema = bytes.Replace(output.Schema, append([]byte(`"enum":`), oldEnum...), append([]byte(`"enum":`), newEnum...), 1)
	output.SelectedSourceRef = selected
	return output, nil
}

func validateStructuredOutput(output StructuredOutput) error {
	if output.Contract == StructuredOutputMemoryFirstNoteHostPath && len(output.SourceRefs) == 0 {
		return fmt.Errorf("host-path first-note output requires exact source refs")
	}
	if output.Contract == StructuredOutputMemoryFirstNoteSelection && output.SourceRefs == nil {
		return fmt.Errorf("first-note selector requires exact source refs")
	}
	want, err := StructuredOutputForContract(output.Contract)
	if output.SourceRefs != nil || output.SelectedSourceRef != "" {
		want, err = StructuredOutputForSelectedSourceRef(output.Contract, output.SourceRefs, output.SelectedSourceRef)
	}
	if err != nil {
		return err
	}
	var compact bytes.Buffer
	if len(output.Schema) == 0 || json.Compact(&compact, output.Schema) != nil || output.Name != want.Name || !bytes.Equal(compact.Bytes(), want.Schema) {
		return fmt.Errorf("structured output contract %q differs from its host schema", output.Contract)
	}
	return nil
}
