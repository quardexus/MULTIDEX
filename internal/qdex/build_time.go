// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"encoding/json"
	"io"
	"time"
)

const buildTimeReadLimit = 64 << 10

// SignedBuildTime reads from signature.json when the package was built and
// signed, in UTC. It is empty when the package does not say; a file date is
// never used instead. The file list that follows created_at is not read.
func SignedBuildTime(signature io.Reader) string {
	decoder := json.NewDecoder(io.LimitReader(signature, buildTimeReadLimit))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return ""
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return ""
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return ""
		}
		if key != "created_at" {
			continue
		}
		var at time.Time
		if json.Unmarshal(value, &at) != nil || at.IsZero() {
			return ""
		}
		return at.UTC().Format(time.RFC3339)
	}
	return ""
}
