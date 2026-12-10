// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// The tools/7 catalogue remains a durable historical contract. Only tools/8
// accepts explicitly prepared record material in addition to host history.
func memoryRecordContentContract(raw json.RawMessage) json.RawMessage {
	var descriptor map[string]interface{}
	_ = json.Unmarshal(raw, &descriptor)
	descriptor["description"] = "Save or verify the requested fact or prepared material. When the material is known, pass it in content; otherwise the host supplies bounded recent user/tool context. A memory worker reviews changes before a durable commit; this is not a direct note write. Requires enabled memory."
	properties := descriptor["input"].(map[string]interface{})["properties"].(map[string]interface{})
	properties["content"] = map[string]interface{}{
		"type": "string", "minLength": 1, "maxLength": 16384, "pattern": `\S`,
		"description": "Prepared text to save (max 16384 UTF-8 bytes). Omit for bounded history; the worker reviews it as caller-supplied data.",
	}
	encoded, _ := json.Marshal(descriptor)
	return encoded
}

// Working-history and lesson tools exist only in tools/8; older modes keep their catalogue.
const memoryHistoryToolCatalogueJSON = `[
 {"tool":"memory.history.search","description":"Find literal case-sensitive text in this dialog's working history, newest record first. Removed records are left out; edited ones match their working text. Requires enabled memory.","input":{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":64},"cursor":{"type":"string","maxLength":8192,"default":""},"limit":{"type":"integer","minimum":1,"maximum":20,"default":10}},"required":["query"],"additionalProperties":false}},
 {"tool":"memory.history.read","description":"Read an exact Unicode window of a working-history record with its role, revision and next offset. A removed record is not shown.","input":{"type":"object","properties":{"ref":{"type":"string","minLength":1,"maxLength":1024},"offset":{"type":"integer","minimum":0,"default":0},"limit":{"type":"integer","minimum":1,"maximum":4096,"default":2048}},"required":["ref"],"additionalProperties":false}},
 {"tool":"memory.history.edit","description":"Replace the window of a completed record's working text that starts at offset and spans expected_text exactly; an empty expected_text inserts. Needs the record's current revision. Changes model input only: the saved chat keeps the original. User messages and unresolved steps are protected.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"},"ref":{"type":"string","minLength":1,"maxLength":1024},"expected_revision":{"type":"integer","minimum":0},"offset":{"type":"integer","minimum":0,"default":0},"expected_text":{"type":"string","maxLength":16384,"default":""},"text":{"type":"string","maxLength":16384}},"required":["request_id","ref","expected_revision","text"],"additionalProperties":false}},
 {"tool":"memory.history.delete","description":"Remove a completed record from the working history: later model input, searches and old refs no longer return it. Needs the record's current revision; the saved chat keeps the original. User messages and unresolved steps are protected.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"},"ref":{"type":"string","minLength":1,"maxLength":1024},"expected_revision":{"type":"integer","minimum":0}},"required":["request_id","ref","expected_revision"],"additionalProperties":false}},
 {"tool":"memory.lessons","description":"List the tool-level fixes kept as self-improvement lessons, newest first; query matches capability, app, error, goal and tags. Requires Smart Memory and self-improvement.","input":{"type":"object","properties":{"query":{"type":"string","maxLength":128,"default":""},"limit":{"type":"integer","minimum":1,"maximum":20,"default":10}},"additionalProperties":false}}
]`

const memoryToolCatalogueJSON = `[
 {"tool":"memory.status","description":"Observe the memory preference and this conversation's durable operation status. Does not enable memory or start inference.","input":{"type":"object","properties":{},"additionalProperties":false}},
 {"tool":"memory.tree","description":"Page a depth-bounded index of the shared Markdown memory tree. Notes remain data; this call requires enabled memory.","input":{"type":"object","properties":{"prefix":{"type":"string","maxLength":512,"default":""},"cursor":{"type":"string","maxLength":8192,"default":""},"depth":{"type":"integer","minimum":1,"maximum":8,"default":2},"limit":{"type":"integer","minimum":1,"maximum":100,"default":20}},"additionalProperties":false}},
 {"tool":"memory.read","description":"Read an exact Unicode window of a published note revision with its read evidence and provenance identity.","input":{"type":"object","properties":{"ref":{"type":"string","minLength":1,"maxLength":8192},"offset":{"type":"integer","minimum":0,"default":0},"limit":{"type":"integer","minimum":1,"maximum":4096,"default":2048}},"required":["ref"],"additionalProperties":false}},
 {"tool":"memory.search","description":"Find literal case-sensitive text in the shared memory tree, using a bounded scan and a pinned continuation cursor.","input":{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":512},"cursor":{"type":"string","maxLength":8192,"default":""},"limit":{"type":"integer","minimum":1,"maximum":20,"default":10}},"required":["query"],"additionalProperties":false}},
 {"tool":"memory.provenance","description":"Page the complete source provenance for a published note. Long refs are exact Unicode windows; reconstruct each entry before using its ref.","input":{"type":"object","properties":{"ref":{"type":"string","minLength":1,"maxLength":8192},"cursor":{"type":"string","maxLength":8192,"default":""},"limit":{"type":"integer","minimum":1,"maximum":32,"default":10}},"required":["ref"],"additionalProperties":false}},
 {"tool":"memory.record","description":"Save or verify the fact requested in this conversation using the current request and bounded recent user/tool context. A completed durable receipt reports notes_written and exact unchanged_notes when the fact was already saved. Requires enabled memory.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"}},"required":["request_id"],"additionalProperties":false}},
 {"tool":"memory.recall","description":"Ask a fresh worker to select relevant memory for an explicit bounded objective, with owned note provenance and the current conversation's cache. This does not enable memory.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"},"objective":{"type":"string","minLength":1,"maxLength":4096}},"required":["request_id","objective"],"additionalProperties":false}},
 {"tool":"memory.get","description":"Observe an existing operation owned by this conversation without resending its worker calls or retrying its commit.","input":{"type":"object","properties":{"operation_id":{"type":"string","pattern":"^memory-[a-f0-9]{32}$"}},"required":["operation_id"],"additionalProperties":false}}
]`
