// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"unicode/utf8"
)

// A split current intent shares the existing worker's aggregate packet and
// material-count limits. JSON escaping is measured, not guessed from runes.
func contextIntentParts(text string) ([]WorkerMaterial, error) {
	if !utf8.ValidString(text) || len(text) > maxWorkerPacketBytes {
		return nil, &Error{Code: "invalid", Detail: "current intent exceeds the bounded optimization packet"}
	}
	parts := []string{}
	for len(text) > 0 {
		n := min(len(text), maxWorkerMaterialBytes-256)
		for {
			for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
				n--
			}
			raw, _ := json.Marshal(text[:n])
			if len(raw) <= maxWorkerMaterialBytes-256 {
				break
			}
			n /= 2
		}
		parts = append(parts, text[:n])
		text = text[n:]
		if len(parts) > 7 {
			return nil, &Error{Code: "invalid", Detail: "current intent leaves no bounded material slot for historical evidence"}
		}
	}
	materials := make([]WorkerMaterial, 0, len(parts))
	for index, part := range parts {
		raw, _ := json.Marshal(struct {
			Schema string `json:"schema"`
			Text   string `json:"current_user_intent"`
			Part   int    `json:"part"`
			Parts  int    `json:"parts"`
		}{"mdx-context-current/1", part, index + 1, len(parts)})
		materials = append(materials, WorkerMaterial{Text: string(raw)})
	}
	return materials, nil
}
