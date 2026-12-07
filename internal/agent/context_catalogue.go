// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

const contextToolCatalogueJSON = `[
 {"tool":"context.status","description":"Observe this conversation's saved context checkpoint, optimization job and automatic-policy eligibility. Does not start inference or activate a checkpoint.","input":{"type":"object","properties":{},"additionalProperties":false}},
 {"tool":"context.optimize","description":"Explicitly optimize a bounded prior-history prefix using one fresh analysis worker. The host preserves user messages, exact recent turns and uncertain operations. Pins selected owned history windows exactly. A new checkpoint is used only after validation and durable activation.","input":{"type":"object","properties":{"request_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$"},"provider":{"type":"string","minLength":1,"maxLength":256},"model":{"type":"string","maxLength":256},"preserve":{"type":"array","maxItems":8,"items":{"type":"object","properties":{"ref":{"type":"string","minLength":1,"maxLength":4096},"offset":{"type":"integer","minimum":0,"default":0},"limit":{"type":"integer","minimum":1,"maximum":4096,"default":2048}},"required":["ref"],"additionalProperties":false},"default":[]}},"required":["request_id","provider"],"additionalProperties":false}}
]`
