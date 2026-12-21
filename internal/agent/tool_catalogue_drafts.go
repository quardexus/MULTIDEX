// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// The published tools/3-7 catalogue is immutable. Only the current tools/8
// adapters accept simultaneous replacements and draft accumulation.
func withCurrentReplaceEdits(descriptor map[string]interface{}) {
	properties := descriptor["input"].(map[string]interface{})["properties"].(map[string]interface{})
	properties["base_ref"].(map[string]interface{})["description"] = "Issued source_ref, candidate_ref or the latest draft_ref of this conversation."
	changes := properties["changes"].(map[string]interface{})["items"].(map[string]interface{})["properties"].(map[string]interface{})
	changes["op"].(map[string]interface{})["description"] = "write: content; replace: expected_sha256 and edits (or the older search/replacement pair, never both); delete: no text."
	changes["edits"] = map[string]interface{}{
		"type": "array", "minItems": 1,
		"description": "replace: regions of the original file; each search occurs exactly once, ranges are disjoint, replacements apply simultaneously.",
		"items": map[string]interface{}{
			// A nested typed property would exceed mdx/1's published depth-5
			// schema bound. The concrete change decoder enforces these exact
			// two string fields (and rejects extras) before any staged write.
			"type": "object", "required": []string{"search", "replacement"}, "additionalProperties": true,
			"description": `Exactly {"search":"...","replacement":"..."}, two strings, no other keys.`,
		},
	}
	changes["search"].(map[string]interface{})["description"] = "Older single replace; prefer edits."
	changes["replacement"].(map[string]interface{})["description"] = "Older single replace; prefer edits."
}

func stageContractFromBuild(raw json.RawMessage) json.RawMessage {
	var descriptor map[string]interface{}
	_ = json.Unmarshal(raw, &descriptor)
	descriptor["tool"] = "apps.stage"
	descriptor["description"] = "Accumulate file and metadata changes into an immutable draft_ref (staged:true,built:false) without compiling, signing or installing. Use it as the next base_ref; finalize with apps.build app/base_ref:draft_ref/changes:[], then apps.install. Backend apps run behind /v1/<app-name>/ (prefix stripped): keep frontend fetch/asset URLs module-relative (fetch('api/...'), src=\"app.js\"), never leading /."
	properties := descriptor["input"].(map[string]interface{})["properties"].(map[string]interface{})
	properties["changes"].(map[string]interface{})["description"] = "One operation per path, at most 64; all arguments at most 256 KiB. Existing files need their observed expected_sha256. A new package needs index.html and its own icon.svg before the final apps.build."
	encoded, _ := json.Marshal(descriptor)
	return encoded
}

// finalBuildContract keeps apps.build's schema whole and leaves the field
// descriptions to apps.stage, which takes the same fields: the build topic
// delivers both contracts in one document, so they are not repeated.
func finalBuildContract(raw json.RawMessage) json.RawMessage {
	var descriptor map[string]interface{}
	_ = json.Unmarshal(raw, &descriptor)
	descriptor["description"] = "Finalize the latest draft with the same fields as apps.stage, normally app, base_ref:draft_ref, plan_ref, plan_revision and changes:[]; it validates, compiles and signs. New authored packages require their own icon.svg. A successful receipt may report built:false with a candidate_ref for repair; built:true returns build_ref. This does not install."
	withoutFieldDescriptions(descriptor["input"])
	encoded, _ := json.Marshal(descriptor)
	return encoded
}

// withoutFieldDescriptions removes the descriptions of a schema's properties
// and array items, at every depth, and keeps every type, bound and enum. A
// property that is itself named description stays.
func withoutFieldDescriptions(schema interface{}) {
	object, ok := schema.(map[string]interface{})
	if !ok {
		return
	}
	if properties, ok := object["properties"].(map[string]interface{}); ok {
		for _, property := range properties {
			if field, ok := property.(map[string]interface{}); ok {
				delete(field, "description")
				withoutFieldDescriptions(field)
			}
		}
	}
	if items, ok := object["items"].(map[string]interface{}); ok {
		delete(items, "description")
		withoutFieldDescriptions(items)
	}
}
