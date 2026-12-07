// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

// Learning stores reusable examples in the owner's memory. A credential-bearing
// example is omitted in full: a redacted credential would not be a working
// argument and its surrounding error/goal may repeat the original value.
var lessonCredentialText = regexp.MustCompile(`(?i)(?:bearer|basic)\s+[a-z0-9+/=_.-]+|(?:password|passwd|api[_ -]?key|access[_ -]?token|refresh[_ -]?token|token|secret|csrf|cookie|authorization|пароль)(?:\s*[=:]\s*|\s+)\S+|https?://[^\s/]+@|-----BEGIN [A-Z ]*PRIVATE KEY-----`)
var lessonQuotedTextKey = regexp.MustCompile(`("(?:\\.|[^"\\])*"|'[^'\r\n]*')\s*[:=]`)
var lessonEscapedTextQuote = regexp.MustCompile(`\\+(["'])`)

func lessonSensitiveQuotedKeys(text string) bool {
	// Errors and goals may prefix JSON with prose, or log an escaped body.
	// Normalize only quote delimiters for conservative credential exclusion;
	// this does not rewrite the stored example into supposedly usable args.
	text = lessonEscapedTextQuote.ReplaceAllString(text, "$1")
	for _, match := range lessonQuotedTextKey.FindAllStringSubmatch(text, -1) {
		quoted := match[1]
		var key string
		if quoted[0] == '"' {
			if json.Unmarshal([]byte(quoted), &key) != nil {
				continue
			}
		} else {
			key = quoted[1 : len(quoted)-1]
		}
		if lessonSensitiveKey(key) {
			return true
		}
	}
	return false
}

func lessonSensitiveKey(key string) bool {
	key = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, key)
	for _, part := range []string{"password", "passwd", "secret", "token", "apikey", "authorization", "cookie", "csrf", "credential", "privatekey", "dsn", "webhook"} {
		if strings.Contains(key, part) {
			return true
		}
	}
	return key == "auth"
}

func lessonSensitiveValue(value any, depth int) bool {
	if depth > 24 {
		return true
	}
	switch value := value.(type) {
	case map[string]any:
		if name, ok := value["name"].(string); ok && lessonSensitiveKey(name) {
			if _, hasValue := value["value"]; hasValue {
				return true
			}
		}
		for key, child := range value {
			if lessonSensitiveKey(key) || key == "private" && child == true || lessonSensitiveValue(child, depth+1) {
				return true
			}
		}
	case []any:
		if len(value) == 2 {
			if key, ok := value[0].(string); ok && lessonSensitiveKey(key) {
				return true
			}
		}
		for _, child := range value {
			if lessonSensitiveValue(child, depth+1) {
				return true
			}
		}
	case string:
		if lessonCredentialText.MatchString(value) || lessonSensitiveQuotedKeys(value) {
			return true
		}
		// Requests sometimes carry JSON or form credentials as a body string.
		trimmed := strings.TrimSpace(value)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var nested any
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				return lessonSensitiveValue(nested, depth+1)
			}
		}
	}
	return false
}

func lessonSensitiveText(text string) bool { return lessonSensitiveValue(text, 0) }

func lessonMayBeShared(lesson Lesson) bool {
	return !lessonSensitiveText(lesson.FailedArgs) && !lessonSensitiveText(lesson.WorkingArgs) &&
		!lessonSensitiveText(lesson.Error) && !lessonSensitiveText(lesson.Goal)
}

// A successful dispatch is not necessarily a successful operation. Reject
// explicit result failures, and interpret Net Request's documented result
// fields instead of confusing its successful dispatch with HTTP success.
func lessonSuccessfulReceipt(step ToolStep) bool {
	// MayHaveExecuted means dispatch occurred, even on a confirmed success.
	// Uncertainty is a noncompleted step or failed/contradictory receipt, not
	// this flag alone. Failed attempts remain excluded by extractLessons.
	if step.State != "completed" || step.Receipt == nil || !step.Receipt.OK || step.Receipt.Error != nil || step.ResultTruncated {
		return false
	}
	capability, app := stepCapability(step)
	var result map[string]json.RawMessage
	if len(step.Receipt.Result) > 0 {
		if !json.Valid(step.Receipt.Result) {
			return false
		}
		_ = json.Unmarshal(step.Receipt.Result, &result)
	}
	truth := func(key string) bool { value, present := lessonResultBool(result[key]); return present && value }
	if value, present := lessonResultBool(result["ok"]); present && !value {
		return false
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(result["result"], &nested) == nil {
		if value, present := lessonResultBool(nested["ok"]); present && !value {
			return false
		}
	}
	// These host tools acknowledge dispatch even when the requested effect
	// was rejected, unchanged or is still running. Use their result contracts.
	if app == "" {
		switch capability {
		case "apps.stage":
			return truth("staged")
		case "apps.dependencies":
			return truth("staged") && truth("dependencies_prepared")
		case "apps.build":
			return truth("built")
		case "apps.install":
			return truth("installed")
		case "context.optimize":
			var state string
			_ = json.Unmarshal(result["state"], &state)
			var checkpoint struct {
				Durable bool `json:"durable"`
			}
			_ = json.Unmarshal(result["checkpoint"], &checkpoint)
			return state == "activated" && truth("durable") && checkpoint.Durable
		case "memory.record", "memory.recall":
			var op MemoryOperationView
			if json.Unmarshal(step.Receipt.Result, &op) != nil || op.State != "completed" || !op.Durable {
				return false
			}
			if capability == "memory.record" {
				return op.Commit != nil && op.Commit.Durable
			}
			return op.Recall != nil
		}
	}
	if app != "net-request" {
		return true
	}
	switch capability {
	case "request", "upload", "request_detailed":
		var status int
		if json.Unmarshal(result["status"], &status) != nil || status < 200 || status >= 300 {
			return false
		}
		if capability == "request_detailed" {
			return truth("network_ok") && truth("http_success") && truth("response_complete")
		}
		return truth("ok") && !truth("body_truncated") && !truth("headers_truncated")
	case "websocket", "websocket_stream":
		return truth("ok")
	default:
		return false // unknown future network result contract is not proof
	}
}

func lessonResultBool(raw json.RawMessage) (bool, bool) {
	var value *bool
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return false, false
	}
	return *value, true
}
