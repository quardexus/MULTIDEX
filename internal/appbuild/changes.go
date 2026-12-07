// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
)

func invalidChange(path, message string) error {
	return &ChangeError{Err: fmt.Errorf("%s", message), Detail: &ChangeDiagnostic{Code: "invalid_changes", Path: path}}
}

type preparedChange struct {
	Op, Path string
	content  []byte
}

// prepareChanges is read-only. Both legacy replacements and edit batches use
// the same original-file matcher, so replacement text never becomes input to
// another edit. The caller applies the returned bytes only after all pass.
func prepareChanges(ctx context.Context, changes []Change, base *Artifact) ([]preparedChange, error) {
	prepared := make([]preparedChange, 0, len(changes))
	files := map[string]int64{"manifest.json": 0}
	images := map[string]bool{}
	if base != nil {
		for _, file := range base.Files {
			files[file.Path] = file.Bytes
			if file.Role == containerImageRole {
				images[file.Path] = true
			}
		}
	}
	for _, change := range changes {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		next := preparedChange{Op: change.Op, Path: change.Path}
		if base != nil && change.Op != "delete" {
			for _, file := range base.Files {
				if strings.HasPrefix(file.Path, change.Path+"/") || strings.HasPrefix(change.Path, file.Path+"/") {
					return nil, invalidChange(change.Path, "file/directory conversion requires separate source changes")
				}
			}
		}
		switch change.Op {
		case "write":
			next.content = []byte(*change.Content)
		case "replace":
			file, _ := fileByPath(*base, change.Path) // validateChanges checked existence/hash.
			raw, err := verifiedFile(ctx, *base, file)
			if err != nil {
				return nil, err
			}
			next.content, err = replaceOriginal(ctx, raw, change)
			if err != nil {
				return nil, err
			}
		case "delete":
			delete(files, change.Path)
		}
		if change.Op != "delete" {
			if uint64(len(next.content)) > installer.MaxArchiveEntryBytes {
				return nil, invalidChange(change.Path, "changed file exceeds package entry limit")
			}
			files[change.Path] = int64(len(next.content))
		}
		prepared = append(prepared, next)
	}
	// A file cannot simultaneously be a directory. Check the resulting tree
	// before checkout, including collisions introduced by two new paths.
	entries := map[string]bool{}
	var total uint64
	for name, size := range files {
		if !images[name] {
			total += uint64(size)
		}
		entries[strings.ToLower(name)] = true
		for parent := filepath.ToSlash(filepath.Dir(name)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
			if _, exists := files[parent]; exists {
				return nil, invalidChange(name, "file path collides with a source file used as a directory")
			}
			entries[strings.ToLower(parent)] = true
		}
	}
	if len(entries) > installer.MaxArchiveEntries || total > installer.MaxArchiveExpandedBytes {
		return nil, invalidChange("", "changed source tree exceeds package limits")
	}
	return prepared, checkContext(ctx)
}

type replacementRange struct {
	start, end, index int
	text              string
}

func replaceOriginal(ctx context.Context, raw []byte, change Change) ([]byte, error) {
	edits := change.Edits
	if edits == nil {
		edits = []Replacement{{Search: *change.Search, Replacement: change.Replacement}}
	}
	reject := func(code string, index, count int) error {
		detail := &ChangeDiagnostic{Code: code, Path: change.Path, MatchCount: offsetPointer(count)}
		if change.Edits != nil {
			detail.EditIndex = offsetPointer(index)
		}
		return &ChangeError{Err: fmt.Errorf("replace must match exactly once without overlapping edits in %s (%s)", change.Path, code), Detail: detail}
	}
	ranges := make([]replacementRange, 0, len(edits))
	for i, edit := range edits {
		needle := []byte(edit.Search)
		first, previous, count := -1, -1, 0
		overlap := false
		// Advance one byte so self-overlapping matches are counted too.
		for from := 0; from <= len(raw)-len(needle); {
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			at := bytes.Index(raw[from:], needle)
			if at < 0 {
				break
			}
			at += from
			if count == 0 {
				first = at
			} else if at < previous+len(needle) {
				overlap = true
			}
			count++
			previous, from = at, at+1
		}
		if count == 0 {
			return nil, reject("replace_not_found", i, count)
		}
		if overlap {
			return nil, reject("replace_overlap", i, count)
		}
		if count != 1 {
			return nil, reject("replace_ambiguous", i, count)
		}
		ranges = append(ranges, replacementRange{start: first, end: first + len(needle), index: i, text: *edit.Replacement})
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].start == ranges[j].start {
			return ranges[i].index < ranges[j].index
		}
		return ranges[i].start < ranges[j].start
	})
	for i := 1; i < len(ranges); i++ {
		if ranges[i].start < ranges[i-1].end {
			return nil, reject("replace_overlap", ranges[i].index, 1)
		}
	}
	var out bytes.Buffer
	from := 0
	for _, edit := range ranges {
		out.Write(raw[from:edit.start])
		out.WriteString(edit.text)
		from = edit.end
	}
	out.Write(raw[from:])
	return out.Bytes(), nil
}
