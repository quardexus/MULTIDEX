// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
)

// A repeated read is not new evidence for retrying a known invalid discovery
// request. Receipts and their volatile call IDs are never part of the key.
type discoveryProgress struct {
	seen   map[string]bool
	failed map[string]ToolRequest
}

func discoveryApp(request ToolRequest) string {
	var args struct {
		App string `json:"app"`
	}
	_ = json.Unmarshal(request.Args, &args)
	return args.App
}

func (p *discoveryProgress) repeated(request ToolRequest) bool {
	_, found := p.failed[normalizedToolRequest(request)]
	return found
}

func (p *discoveryProgress) observe(request ToolRequest, receipt ToolReceipt) {
	if request.Name == "apps.install" && receipt.OK {
		p.failed = nil // the application asked for may exist now
	}
	if request.Name != "apps.list" && request.Name != "apps.describe" {
		return
	}
	key := normalizedToolRequest(request)
	if !receipt.OK {
		if !receipt.MayHaveExecuted && receipt.Error != nil && (receipt.Error.Code == "invalid_args" || receipt.Error.Code == "discovery_failed") {
			if p.failed == nil {
				p.failed = make(map[string]ToolRequest)
			}
			p.failed[key] = request
		}
		return
	}
	var result interface{}
	decoder := json.NewDecoder(bytes.NewReader(receipt.Result))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil {
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return
	}
	evidenceKey := key + "\n" + hashString(string(raw))
	if p.seen[evidenceKey] {
		return
	}
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	p.seen[evidenceKey] = true
	var catalogue struct {
		Apps []struct {
			App string `json:"app"`
		} `json:"apps"`
	}
	if request.Name == "apps.list" {
		_ = json.Unmarshal(receipt.Result, &catalogue)
	}
	for failedKey, failed := range p.failed {
		relevant := false
		if request.Name == "apps.describe" {
			relevant = failed.Name == "apps.describe" && discoveryApp(request) == discoveryApp(failed)
		} else if failed.Name == "apps.list" {
			// A newly successful version of the same catalogue request establishes
			// that its earlier validation/discovery failure is no longer current.
			relevant = key == failedKey
		} else {
			for _, app := range catalogue.Apps {
				if app.App == discoveryApp(failed) {
					relevant = true
					break
				}
			}
		}
		if relevant {
			delete(p.failed, failedKey)
		}
	}
}
