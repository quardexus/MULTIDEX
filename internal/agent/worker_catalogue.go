// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// Historical tools/5..7 remain byte-for-byte stable. Only the current profile
// advertises execution-capable children and inherited route defaults.
func fullSubagentContract(raw json.RawMessage) json.RawMessage {
	var descriptor map[string]interface{}
	_ = json.Unmarshal(raw, &descriptor)
	descriptor["description"] = "Start an independent task with its own context and the parent's tool permissions. Omitted provider/model/effort inherit the parent; cross-provider overrides use that provider's default model and effort. tool_scope none requests analysis without tools. Reusing request_id resolves the same job without repeating effects."
	input := descriptor["input"].(map[string]interface{})
	properties := input["properties"].(map[string]interface{})
	properties["tool_scope"] = map[string]interface{}{"type": "string", "enum": []string{"agent", "none"}, "default": "agent"}
	properties["effort"] = map[string]interface{}{"type": "string", "maxLength": 32, "description": "Optional supported effort of the selected provider; unsupported values are rejected."}
	input["required"] = []string{"request_id", "objective", "success_criteria"}
	encoded, _ := json.Marshal(descriptor)
	return encoded
}

const workerToolCatalogueJSON = `[
 {"tool":"workers.start","description":"Start one independent analysis job from an explicit bounded packet. No inherited parent transcript and no child tools. Reusing its request_id with the same packet resolves the same job.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"},"objective":{"type":"string","minLength":1,"maxLength":4096},"constraints":{"type":"array","maxItems":16,"items":{"type":"string","maxLength":1024},"default":[]},"success_criteria":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"string","minLength":1,"maxLength":1024}},"materials":{"type":"array","maxItems":8,"items":{"type":"object","properties":{"text":{"type":"string","maxLength":16384},"ref":{"type":"string","maxLength":4096},"offset":{"type":"integer","minimum":0,"default":0},"limit":{"type":"integer","minimum":1,"maximum":4096,"default":2048}},"additionalProperties":false},"default":[]},"provider":{"type":"string","minLength":1,"maxLength":256},"model":{"type":"string","maxLength":256},"tool_scope":{"type":"string","const":"none"}},"required":["request_id","objective","success_criteria","provider","tool_scope"],"additionalProperties":false}},
 {"tool":"workers.get","description":"Observe a job owned by this parent conversation, including durable result and exact child identities. Does not start or retry inference.","input":{"type":"object","properties":{"job_id":{"type":"string","minLength":1,"maxLength":128}},"required":["job_id"],"additionalProperties":false}},
 {"tool":"workers.wait","description":"Wait for an owned job to finish without repeated model calls. Cancellation stops this wait; only explicit parent Stop cancels its owned running jobs.","input":{"type":"object","properties":{"job_id":{"type":"string","minLength":1,"maxLength":128}},"required":["job_id"],"additionalProperties":false}},
 {"tool":"workers.list","description":"List recent jobs owned by this conversation, including jobs whose start receipt was lost. Observation never creates or restarts a child.","input":{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":100,"default":20}},"additionalProperties":false}},
 {"tool":"workers.read","description":"Read an exact Unicode window of an owned child's durable terminal output or draft; use this when its result preview is truncated.","input":{"type":"object","properties":{"job_id":{"type":"string","minLength":1,"maxLength":128},"field":{"type":"string","enum":["output","draft"],"default":"output"},"offset":{"type":"integer","minimum":0,"default":0},"limit":{"type":"integer","minimum":1,"maximum":4096,"default":2048}},"required":["job_id"],"additionalProperties":false}}
]`
