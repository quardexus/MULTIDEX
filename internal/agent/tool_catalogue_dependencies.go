// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// This operation belongs only to the live tools/8 contract. Older saved tool
// generations retain their original build contracts and instruction roots.
func dependencyToolDefinition() json.RawMessage {
	return json.RawMessage(`{"tool":"apps.dependencies","description":"Generate genuine Composer, Maven or Gradle locks for an exact draft with the ready plan's pinned SDK; returns a NEW draft_ref with lock-file hashes and never builds, signs or installs. Existing locks stay unless refresh:true. Project build logic runs in owned scratch, not a sandbox; after an interruption inspect the saved receipt instead of retrying.","input":{"type":"object","properties":{"app":{"type":"string","minLength":1,"maxLength":128,"pattern":"^[a-z0-9]+(-[a-z0-9]+)*$"},"base_ref":{"type":"string","minLength":1,"maxLength":256,"description":"Exact draft_ref of this conversation or workspace; it stays unchanged."},"plan_ref":{"type":"string","minLength":1,"maxLength":256},"plan_revision":{"type":"integer","minimum":1},"refresh":{"type":"boolean","default":false,"description":"Regenerate locks on purpose; never to bypass a build error."}},"required":["app","base_ref","plan_ref","plan_revision"],"additionalProperties":false}}`)
}
