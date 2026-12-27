// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package portableruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"time"
)

// One startup pass is bounded; whatever it does not reach stays for the next
// launch, which lists the directory again and continues.
const (
	tempSweepDuration = 2 * time.Minute
	tempSweepRemovals = 5000
	ownTempMinAge     = time.Hour
	foreignTempMinAge = 24 * time.Hour
)

type tempEntryKind int

const (
	tempOwnFile tempEntryKind = iota + 1
	tempOwnDirectory
	tempForeignEmptyDirectory
)

// Go's CreateTemp and MkdirTemp append a decimal nonce, so only these exact
// shapes are entries Multidex created for itself. go-toolchain, the live Go
// build cache, and every other name are never touched.
var tempEntryPatterns = []struct {
	pattern *regexp.Regexp
	kind    tempEntryKind
}{
	{regexp.MustCompile(`^multidex-(cli-worker|acp-isolated|container-build)-[0-9]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^mdx-(build|composer-probe)-[0-9]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^multidex-codex-home-[0-9]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^multidex-security-[0-9]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^multidex-tray-[0-9A-Za-z]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^mdx-go-[0-9]+$`), tempOwnDirectory},
	{regexp.MustCompile(`^multidex-[a-z][a-z0-9-]*-instructions-[0-9]+\.md$`), tempOwnFile},
	{regexp.MustCompile(`^multidex-(install|remote|provider)-[0-9]+\.qbox$`), tempOwnFile},
	{regexp.MustCompile(`^qbox-upload-[0-9]+\.qbox$`), tempOwnFile},
	{regexp.MustCompile(`^multidex-legacy-dexus-[0-9]+\.yml$`), tempOwnFile},
	{regexp.MustCompile(`^dexus-single-[0-9]+\.yml$`), tempOwnFile},
	// Child processes inherit this directory as their TMP. Their leftovers are
	// removed only while empty, so nothing they still keep is ever lost.
	{regexp.MustCompile(`^\.tmp[0-9A-Za-z]{6}$`), tempForeignEmptyDirectory},
	{regexp.MustCompile(`^agentkit-models-[0-9]+$`), tempForeignEmptyDirectory},
}

func classifyTempEntry(name string) tempEntryKind {
	for _, entry := range tempEntryPatterns {
		if entry.pattern.MatchString(name) {
			return entry.kind
		}
	}
	return 0
}

// TempSweepResult reports one bounded pass over the portable temp directory.
type TempSweepResult struct {
	Removed int
	Failed  int
	// Exhausted means the time or removal budget ended the pass early.
	Exhausted bool
}

type tempSweepBudget struct {
	duration time.Duration
	removals int
	now      func() time.Time
}

// SweepTemp removes what earlier runs of this installation left in its temp
// directory. Entries Multidex created for itself go once they are older than
// both processStart and one hour; empty leftovers of child processes go after
// a day. Links and reparse points are never followed or removed. Call it only
// from the process that owns the installation, after its window is ready and
// any update was accepted.
func SweepTemp(ctx context.Context, dir string, processStart time.Time) (TempSweepResult, error) {
	return sweepTemp(ctx, dir, processStart, tempSweepBudget{duration: tempSweepDuration, removals: tempSweepRemovals, now: time.Now})
}

func sweepTemp(ctx context.Context, dir string, processStart time.Time, budget tempSweepBudget) (TempSweepResult, error) {
	var result TempSweepResult
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if err := validatePortableDirectory(dir, info); err != nil {
		return result, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	names, err := rootNames(root)
	if err != nil {
		return result, fmt.Errorf("list portable temp directory: %w", err)
	}
	deadline := budget.now().Add(budget.duration)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		kind := classifyTempEntry(name)
		if kind == 0 {
			continue
		}
		now := budget.now()
		if result.Removed >= budget.removals || !now.Before(deadline) {
			result.Exhausted = true
			break
		}
		entry, err := root.Lstat(name)
		if err != nil || !tempEntryRemovable(kind, entry, now, processStart) {
			continue
		}
		switch kind {
		case tempOwnDirectory:
			err = root.RemoveAll(name)
		default:
			// Remove refuses a directory that is not empty, so a child
			// process's leftover with content is kept as it is.
			err = root.Remove(name)
		}
		switch {
		case err == nil:
			result.Removed++
		case kind != tempForeignEmptyDirectory:
			result.Failed++
		}
	}
	return result, nil
}

func tempEntryRemovable(kind tempEntryKind, info fs.FileInfo, now, processStart time.Time) bool {
	if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 || isPortableReparsePoint(info) {
		return false
	}
	touched := lastTouched(info)
	switch kind {
	case tempOwnFile:
		return info.Mode().IsRegular() && touched.Before(processStart) && now.Sub(touched) > ownTempMinAge
	case tempOwnDirectory:
		return info.Mode().Type() == fs.ModeDir && touched.Before(processStart) && now.Sub(touched) > ownTempMinAge
	case tempForeignEmptyDirectory:
		return info.Mode().Type() == fs.ModeDir && now.Sub(touched) > foreignTempMinAge
	}
	return false
}

// An entry copied with its old modification time is new on Windows by its
// creation time; the later of the two decides its age.
func lastTouched(info fs.FileInfo) time.Time {
	touched := info.ModTime()
	if created, ok := portableCreationTime(info); ok && created.After(touched) {
		touched = created
	}
	return touched
}

func rootNames(root *os.Root) ([]string, error) {
	directory, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}
