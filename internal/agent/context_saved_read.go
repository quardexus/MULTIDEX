// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/appcontract"
)

// ContextReadSourcePin binds a cached read to its original durable HTTP
// receipt. The original operation is retained exactly; this pin authorizes
// neither executing it again nor interpreting HTTP success as business success.
type ContextReadSourcePin struct {
	TurnNumber    uint64 `json:"turn_number"`
	TurnID        string `json:"turn_id"`
	TurnRevision  uint64 `json:"turn_revision"`
	StepID        string `json:"step_id"`
	StepRevision  uint64 `json:"step_revision"`
	ReceiptSHA256 string `json:"receipt_sha256"`
	StepSHA256    string `json:"step_sha256"`
}

func contextReadObject(raw []byte) (map[string]interface{}, bool) {
	if len(raw) == 0 || len(raw) > 8<<20 || !utf8.Valid(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := uniqueValue(d, 0)
	if err != nil {
		return nil, false
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, false
	}
	m, ok := v.(map[string]interface{})
	return m, ok
}

func contextReadInt(v interface{}) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil || i < 0 || int64(int(i)) != i {
		return 0, false
	}
	return int(i), true
}

func contextSavedReadSource(turns []Turn, turn Turn, step ToolStep) (ContextReadSourcePin, bool) {
	if !contextLocalReadStep(turn, step, "results.read") {
		return ContextReadSourcePin{}, false
	}
	return contextReadSourcePin(turns, turn, step)
}

// contextReadSourcePin pins the source of a proven results.read.
func contextReadSourcePin(turns []Turn, turn Turn, step ToolStep) (ContextReadSourcePin, bool) {
	var empty ContextReadSourcePin
	args, ok := contextReadObject(step.Intent.Args)
	if !ok {
		return empty, false
	}
	ref, ok := args["ref"].(string)
	if !ok {
		return empty, false
	}
	sourceTurnID, sourceStepID, ok := strings.Cut(ref, "/")
	if !ok || sourceTurnID == "" || sourceStepID == "" || strings.Contains(sourceStepID, "/") {
		return empty, false
	}
	offset, ok := contextReadInt(args["offset"])
	if !ok {
		return empty, false
	}
	limit, ok := contextReadInt(args["limit"])
	if !ok || limit < 1 || limit > 4096 {
		return empty, false
	}
	window, ok := contextReadObject(step.Receipt.Result)
	if !ok || len(window) != 4 {
		return empty, false
	}
	text, ok := window["text"].(string)
	if !ok || text == "" {
		return empty, false
	}
	start, a := contextReadInt(window["offset"])
	end, b := contextReadInt(window["next_offset"])
	total, c := contextReadInt(window["total"])
	if !a || !b || !c || start != offset || end <= start || end > total || end-start > limit || end-start != utf8.RuneCountInString(text) {
		return empty, false
	}
	for _, sourceTurn := range turns {
		if sourceTurn.ID != sourceTurnID {
			continue
		}
		if sourceTurn.Number == 0 || sourceTurn.Number > turn.Number || sourceTurn.Revision == 0 || sourceTurn.State == "running" {
			return empty, false
		}
		for _, source := range sourceTurn.Steps {
			if source.ID != sourceStepID {
				continue
			}
			if !contextSavedHTTPSource(sourceTurn, source) || source.Revision >= step.Revision {
				return empty, false
			}
			runes := []rune(string(source.Receipt.Result))
			if total != len(runes) || end > len(runes) || string(runes[start:end]) != text {
				return empty, false
			}
			receipt, _ := json.Marshal(source.Receipt)
			whole, _ := json.Marshal(source)
			return ContextReadSourcePin{TurnNumber: sourceTurn.Number, TurnID: sourceTurn.ID, TurnRevision: sourceTurn.Revision,
				StepID: source.ID, StepRevision: source.Revision, ReceiptSHA256: hashString(string(receipt)), StepSHA256: hashString(string(whole))}, true
		}
		return empty, false
	}
	return empty, false
}

// httpRequestApp is the app of the Store that makes HTTP requests for the agent.
const httpRequestApp = "net-request"

// Only a complete document that httpRequestApp got with GET qualifies. POSTs,
// failed or partial responses and results of other apps remain exact.
func contextSavedHTTPSource(turn Turn, step ToolStep) bool {
	if step.State != "completed" || step.Revision == 0 || step.Revision > turn.Revision || step.FinishedAt == nil ||
		step.Request == nil || step.Request.Name != "apps.call" || step.Intent == nil || step.Receipt == nil ||
		!step.Receipt.OK || step.Receipt.Error != nil || step.HostOrigin || step.ArgsTruncated || step.ReplyTruncated ||
		step.ResultTruncated || step.CommentaryTruncated || step.Intent.App != httpRequestApp || step.Intent.Capability != "request" ||
		step.Intent.CallID == "" || step.Receipt.CallID != step.Intent.CallID {
		return false
	}
	request, ok := contextReadObject(step.Request.Args)
	if !ok || request["app"] != httpRequestApp || request["tool"] != "request" {
		return false
	}
	requestArgs, ok := request["args"].(map[string]interface{})
	if !ok {
		return false
	}
	intentArgs, ok := contextReadObject(step.Intent.Args)
	if !ok || intentArgs["method"] != "GET" {
		return false
	}
	u, ok := intentArgs["url"].(string)
	if !ok {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	if body, present := intentArgs["body"]; present && body != "" {
		return false
	}
	contract, ok := contextReadObject(step.Intent.Contract)
	if !ok || contract["app"] != httpRequestApp || contract["available"] != true {
		return false
	}
	definition, ok := contract["contract"].(map[string]interface{})
	if !ok || definition["name"] != "request" {
		return false
	}
	input, ok := definition["input"].(map[string]interface{})
	if !ok {
		return false
	}
	normalized, err := appcontract.ApplyDefaultsAndValidate(input, requestArgs)
	if err != nil {
		return false
	}
	raw, _ := json.Marshal(normalized)
	if !sameContextJSON(raw, step.Intent.Args) {
		return false
	}
	result, ok := contextReadObject(step.Receipt.Result)
	if !ok || result["ok"] != true || result["body_truncated"] != false || result["body_base64"] != false || result["error"] != "" {
		return false
	}
	status, ok := contextReadInt(result["status"])
	if !ok || status != 200 {
		return false
	}
	body, ok := result["body"].(string)
	if !ok || body == "" {
		return false
	}
	// Retain structured status/operation documents, including WAIT/UNKNOWN,
	// verbatim. This limited path only summarizes cached textual documents.
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || json.Valid([]byte(trimmed)) || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return false
	}
	headers, ok := result["headers"].([]interface{})
	if !ok {
		return false
	}
	contentType := ""
	for _, value := range headers {
		header, ok := value.(map[string]interface{})
		if !ok {
			return false
		}
		name, n := header["name"].(string)
		value, v := header["value"].(string)
		if !n || !v {
			return false
		}
		if strings.EqualFold(name, "Content-Type") {
			if contentType != "" {
				return false
			}
			contentType = strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
		}
	}
	return contentType == "text/html" || contentType == "application/xhtml+xml" || contentType == "text/plain"
}
