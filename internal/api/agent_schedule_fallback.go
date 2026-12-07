// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/quardexus/multidex/internal/agent"
)

// An omitted patch preserves the selected fallback; null or {} clears it. A supplied
// object replaces the whole route so a new provider cannot inherit an old model
// or effort. Use the same strict contract for HTTP and agent tools.
func decodeScheduleFallback(raw json.RawMessage) (*agent.FallbackRoute, error) {
	var route *agent.FallbackRoute
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&route); err != nil {
		return nil, scheduleError("invalid", "invalid fallback route: "+err.Error())
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, scheduleError("invalid", "fallback must contain one route object or null")
	}
	if route != nil && *route == (agent.FallbackRoute{}) {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil && len(fields) == 0 {
			// MDX tool schemas have object types rather than nullable unions.
			// Empty object gives tools the same clear operation as HTTP null.
			return nil, nil
		}
	}
	return route, nil
}
