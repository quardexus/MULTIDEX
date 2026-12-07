// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

type JournalEntry struct {
	At          time.Time   `json:"at"`
	TraceID     string      `json:"trace_id,omitempty"`
	Principal   string      `json:"principal"`
	App         string      `json:"app"`
	Tool        string      `json:"tool"`
	Effects     string      `json:"effects,omitempty"`
	OK          bool        `json:"ok"`
	ErrorCode   string      `json:"error_code,omitempty"`
	ElapsedMS   int64       `json:"elapsed_ms"`
	ArgsBytes   int         `json:"args_bytes"`
	ResultBytes int         `json:"result_bytes"`
	ArgsHash    string      `json:"args_sha256_16"`
	ResultHash  string      `json:"result_sha256_16,omitempty"`
	Args        interface{} `json:"args,omitempty"`
	Result      interface{} `json:"result,omitempty"`
	IdemHit     bool        `json:"idem_hit,omitempty"`
}

type Journal struct {
	mu       sync.RWMutex
	entries  []JournalEntry
	path     string
	payloads bool
}

func NewJournal(path string, payloads bool) *Journal {
	return &Journal{path: path, payloads: payloads}
}

func (j *Journal) Append(principal string, request CallRequest, response CallResponse, effects string) {
	argsRaw, _ := json.Marshal(request.Args)
	resultRaw, _ := json.Marshal(response.Result)
	entry := JournalEntry{
		At: time.Now().UTC(), TraceID: request.Meta.TraceID,
		Principal: principal, App: seedTarget(request.To), Tool: request.Tool,
		Effects: effects,
		OK:      response.OK, ElapsedMS: response.ElapsedMS, ArgsBytes: len(argsRaw),
		ResultBytes: len(resultRaw), ArgsHash: shortHash(argsRaw), ResultHash: shortHash(resultRaw),
		IdemHit: response.IdemHit,
	}
	if response.Error != nil {
		entry.ErrorCode = response.Error.Code
	}
	if j.payloads {
		entry.Args = redactJournalPayload(request.Args)
		entry.Result = redactJournalPayload(response.Result)
	}
	j.mu.Lock()
	j.entries = append(j.entries, entry)
	if len(j.entries) > 512 {
		j.entries = j.entries[len(j.entries)-512:]
	}
	if j.path != "" {
		if raw, err := json.Marshal(entry); err == nil {
			if file, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
				_, _ = file.Write(append(raw, '\n'))
				_ = file.Close()
			}
		}
	}
	j.mu.Unlock()
}

var sensitiveJournalKeyParts = []string{
	"password", "passwd", "secret", "token", "api_key", "apikey",
	"authorization", "cookie", "dsn", "webhook",
}

// redactJournalPayload clones the JSON-like value and removes credential
// fields before optional diagnostic payload logging. Size and hashes above are
// intentionally computed from the original call, so audit correlation remains
// useful without placing reusable credentials in memory or on disk.
func redactJournalPayload(value interface{}) interface{} {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var cloned interface{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&cloned); err != nil {
		return nil
	}
	return redactJournalNode(cloned)
}

func redactJournalNode(value interface{}) interface{} {
	switch current := value.(type) {
	case map[string]interface{}:
		for key, child := range current {
			if journalKeyIsSensitive(key) {
				current[key] = "[redacted]"
				continue
			}
			current[key] = redactJournalNode(child)
		}
	case []interface{}:
		for index, child := range current {
			current[index] = redactJournalNode(child)
		}
	}
	return value
}

func journalKeyIsSensitive(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	for _, part := range sensitiveJournalKeyParts {
		if strings.Contains(normalized, part) {
			return true
		}
	}
	return false
}

func (j *Journal) Tail(count int) []JournalEntry {
	if count <= 0 || count > 512 {
		count = 200
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	start := len(j.entries) - count
	if start < 0 {
		start = 0
	}
	out := make([]JournalEntry, len(j.entries)-start)
	copy(out, j.entries[start:])
	return out
}

func shortHash(raw []byte) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}
