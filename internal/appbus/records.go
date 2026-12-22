// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

// record is one line of a store: something about a caller and a tool of an app.
// A store is a JSON array of records, sorted and without repeats.
type record interface {
	id() (caller, app, tool string)
}

func (g Grant) id() (caller, app, tool string)   { return g.Principal, g.App, g.Tool }
func (c Consent) id() (caller, app, tool string) { return c.Caller, c.App, c.Tool }
func (s Seed) id() (caller, app, tool string)    { return s.Caller, s.App, s.Tool }

func recordKey(caller, app, tool string) string {
	return caller + "\x00" + app + "\x00" + tool
}

func loadRecords[T record](path string, limit int64) (map[string]T, error) {
	records := map[string]T{}
	if path == "" {
		return records, nil
	}
	raw, err := securematerial.ReadBounded(path, limit)
	if errors.Is(err, fs.ErrNotExist) {
		return records, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []T
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must contain one JSON array")
	}
	if err := addRecords(records, entries); err != nil {
		return nil, err
	}
	return records, nil
}

func addRecords[T record](records map[string]T, entries []T) error {
	for _, entry := range entries {
		caller, app, tool := entry.id()
		if strings.TrimSpace(caller) == "" || strings.TrimSpace(app) == "" || strings.TrimSpace(tool) == "" {
			return errors.New("a record has no caller, app or tool")
		}
		key := recordKey(caller, app, tool)
		if _, exists := records[key]; exists {
			return fmt.Errorf("two records for %q", key)
		}
		records[key] = entry
	}
	return nil
}

func saveRecords[T record](path string, limit int64, records map[string]T) error {
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(sortedRecords(records), "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, limit)
}

func sortedRecords[T record](records map[string]T) []T {
	out := make([]T, 0, len(records))
	for _, key := range slices.Sorted(maps.Keys(records)) {
		out = append(out, records[key])
	}
	return out
}

// withoutApp drops what an app may do and what others may do with it. caller is
// the name of the app in the records; one of its revisions adds "@" and more.
func withoutApp[T record](records map[string]T, app, caller string) map[string]T {
	next := maps.Clone(records)
	maps.DeleteFunc(next, func(_ string, entry T) bool {
		from, to, _ := entry.id()
		return to == app || from == caller || strings.HasPrefix(from, caller+"@")
	})
	return next
}
