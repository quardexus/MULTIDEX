// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var legacyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$`)

type legacyMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type legacySnapshot struct {
	Schema     string          `json:"schema"`
	ID         string          `json:"id"`
	Provider   string          `json:"provider"`
	Model      string          `json:"model"`
	Messages   []legacyMessage `json:"messages"`
	CreatedAt  time.Time       `json:"created_at"`
	LastActive time.Time       `json:"last_active"`
}
type legacyEntry struct {
	path, originalID, issue string
	title                   string
	modified                time.Time
	peers                   []*legacyEntry
}

func legacyFilename(id string) (string, bool) {
	if !legacyIDPattern.MatchString(id) {
		return "", false
	}
	stem := strings.ReplaceAll(id, ":", "_")
	upper := strings.ToUpper(stem)
	if upper == "CON" || upper == "PRN" || upper == "AUX" || upper == "NUL" ||
		(len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) && upper[3] >= '1' && upper[3] <= '9') {
		return "", false
	}
	return stem + ".json", true
}

// Legacy messages are archival data. Nothing here restores a flow, checkpoint,
// tool request or frozen system prompt from the previous executable.
func scanLegacy(directories []string) map[string]*legacyEntry {
	out := map[string]*legacyEntry{}
	seenPaths := map[string]bool{}
	byFilename := map[string][]*legacyEntry{}
	for _, directory := range directories {
		directory, err := filepath.Abs(directory)
		if err != nil {
			continue
		}
		entries, err := os.ReadDir(directory)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(directory, entry.Name())
			if seenPaths[path] {
				continue
			}
			seenPaths[path] = true
			hash := sha256.Sum256([]byte(path))
			key := "legacy-" + hex.EncodeToString(hash[:12])
			// Listing an old archive must not deserialize its entire transcript.
			// Identity, schema and duplicate checks run when that archive opens.
			record := &legacyEntry{path: path, title: strings.TrimSuffix(entry.Name(), ".json")}
			if info, err := entry.Info(); err == nil {
				record.modified = info.ModTime()
			}
			byFilename[entry.Name()] = append(byFilename[entry.Name()], record)
			out[key] = record
		}
	}
	for _, record := range out {
		record.peers = byFilename[filepath.Base(record.path)]
	}
	return out
}

func (l *legacyEntry) load() (legacySnapshot, []Turn, error) {
	var saved legacySnapshot
	if l.issue != "" {
		return saved, nil, fmt.Errorf("%s", l.issue)
	}
	if err := readJSON(l.path, &saved); err != nil {
		return saved, nil, err
	}
	expected, valid := legacyFilename(saved.ID)
	if !valid || expected != filepath.Base(l.path) {
		return saved, nil, fmt.Errorf("legacy filename/id mismatch")
	}
	if l.originalID != "" && saved.ID != l.originalID || (saved.Schema != "mdx-agent-session/1" && saved.Schema != "mdx-agent-session/2") {
		return saved, nil, fmt.Errorf("legacy conversation changed identity or schema")
	}
	for _, peer := range l.peers {
		if peer == l {
			continue
		}
		var other legacySnapshot
		if err := readJSON(peer.path, &other); err == nil && other.ID == saved.ID &&
			(other.Schema == "mdx-agent-session/1" || other.Schema == "mdx-agent-session/2") {
			return saved, nil, fmt.Errorf("duplicate legacy conversation id")
		}
	}
	turns := make([]Turn, 0, len(saved.Messages))
	for i, message := range saved.Messages {
		turn := Turn{ID: fmt.Sprintf("archive-%d", i+1), Number: uint64(i + 1), State: "archived", Cause: message.Role,
			Provider: saved.Provider, Model: saved.Model, AcceptedAt: saved.CreatedAt}
		if message.Role == "assistant" {
			turn.Output = message.Content
		} else {
			turn.Text = message.Content
		}
		turns = append(turns, turn)
	}
	return saved, turns, nil
}
