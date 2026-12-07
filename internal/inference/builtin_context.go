// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"
)

func hostedLoadedExecutionMode(raw json.RawMessage) string {
	var result struct {
		Gate struct {
			SelectedExecutionMode string `json:"selectedExecutionMode"`
		} `json:"gate"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return ""
	}
	switch result.Gate.SelectedExecutionMode {
	case "webgpu-f16", "webgpu-f32", "wasm":
		return result.Gate.SelectedExecutionMode
	default:
		return ""
	}
}
