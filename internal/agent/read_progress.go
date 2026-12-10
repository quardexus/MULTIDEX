// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/quardexus/multidex/internal/appcontract"
)

// readProgress identifies consecutive discovery/immutable-read loops. It observes
// actual receipts, not just requests: a refresh that returns new evidence must
// remain usable. Dynamic capabilities and asynchronous job polling are excluded.
type readProgress struct {
	key, result, ref string
	repeats          int
}

func progressRead(name string) bool {
	switch name {
	case "apps.list", "apps.describe", "instructions.read", "results.read", "file.read", "history.search", "history.read", "memory.history.search", "memory.history.read":
		return true
	default:
		return false
	}
}

func (p *readProgress) observe(step ToolStep) string {
	if step.Request == nil || !progressRead(step.Request.Name) || step.Intent == nil ||
		step.Receipt == nil || !step.Receipt.OK || step.State != "completed" {
		*p = readProgress{}
		return ""
	}
	var result interface{}
	decoder := json.NewDecoder(bytes.NewReader(step.Receipt.Result))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil {
		*p = readProgress{}
		return ""
	}
	canonical, err := json.Marshal(result)
	if err != nil {
		*p = readProgress{}
		return ""
	}
	// The committed intent contains validated defaults. Request formatting and
	// volatile receipt call IDs/timings cannot create apparent progress.
	key := normalizedToolRequest(ToolRequest{Name: step.Request.Name, Args: step.Intent.Args})
	hash := hashString(string(canonical))
	if key != p.key || hash != p.result {
		*p = readProgress{key: key, result: hash, ref: step.ResultRef, repeats: 1}
		return ""
	}
	p.repeats++
	return fmt.Sprintf("[Multidex read progress] The repeated read returned the same evidence as saved result_ref %q. Reconsider the user's request: answer directly if it needs no tools, or use the saved result and continue with relevant new evidence or the next page. Do not repeat this unchanged read.", p.ref)
}

// Two identical successful observations establish no progress. Reject the next
// identical read before execution; different pages, changed data, intervening
// actions and dynamic capability polling remain outside this guard.
func (p *readProgress) repeated(request ToolRequest, mode string) bool {
	if p.repeats < 2 || !progressRead(request.Name) {
		return false
	}
	contract, ok := ToolContractForMode(request.Name, mode)
	if !ok {
		return false
	}
	var definition struct {
		Input map[string]interface{} `json:"input"`
	}
	if json.Unmarshal(contract, &definition) != nil {
		return false
	}
	var args interface{}
	decoder := json.NewDecoder(bytes.NewReader(request.Args))
	decoder.UseNumber()
	if decoder.Decode(&args) != nil {
		return false
	}
	normalized, err := appcontract.ApplyDefaultsAndValidate(definition.Input, args)
	if err != nil {
		return false
	}
	raw, err := json.Marshal(normalized)
	return err == nil && normalizedToolRequest(ToolRequest{Name: request.Name, Args: raw}) == p.key
}
