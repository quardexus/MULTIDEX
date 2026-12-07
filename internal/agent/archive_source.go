// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A rooted handle confines all maintenance operations to this exact calls
// directory, even if an ancestor is renamed while a background pass runs.
func (a *callArchive) openDirectory(session string) (*os.Root, error) {
	if !sessionName.MatchString(session) {
		return nil, fmt.Errorf("invalid archive session")
	}
	path, err := attachmentDirectoryPath(a.root, false, session, "calls")
	if err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, fmt.Errorf("archive directory changed while opening")
	}
	return root, nil
}

func openArchiveRegular(root *os.Root, name string) (*os.File, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(before) {
		return nil, fmt.Errorf("archive is not a plain regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) {
		file.Close()
		return nil, fmt.Errorf("archive file changed while opening")
	}
	return file, nil
}

// open serves the exact logical JSONL bytes of a call. When several forms
// exist (only during or after an interrupted maintenance pass), the
// preference is:
//
//  1. call-<id>.jsonl, the append-only original;
//  2. call-<id>.jsonl.mdxz, self-contained compressed blocks;
//  3. call-<id>.jsonl.mdxd, envelopes plus chunks in the chat's packs.
//
// Maintenance publishes a new form exclusively, verifies it completely, and
// only then removes older forms, the .mdxz before the raw original. A form is
// therefore never preferred before it is complete and verified, and a crash
// at any step leaves the call readable.
//
// A form that is missing, or that is being removed (see archiveDeletePending),
// gives way to the next existing form, which holds the same verified bytes.
// When no later form exists the original error is returned. A form that opens
// but fails validation is reported as an error: damage is never masked by a
// fallback to another form.
func (a *callArchive) open(session, call string) (archiveSource, error) {
	path, err := a.path(session, call)
	if err != nil {
		return nil, err
	}
	root, err := a.openDirectory(session)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := filepath.Base(path)
	var removing, missing error
	for _, form := range []string{name, name + archiveCompressedSuffix, name + archiveDedupSuffix} {
		file, err := openArchiveRegular(root, form)
		switch {
		case err == nil:
			return openArchiveForm(root, form, file)
		case os.IsNotExist(err):
			missing = err
		case archiveDeletePending(err):
			if removing == nil {
				removing = err
			}
		default:
			return nil, err
		}
	}
	if removing != nil {
		return nil, removing // No later form exists: report the original error.
	}
	return nil, missing
}

// openArchiveForm validates one opened form. A damaged form fails closed.
func openArchiveForm(root *os.Root, name string, file *os.File) (archiveSource, error) {
	switch {
	case strings.HasSuffix(name, archiveCompressedSuffix):
		compressed, err := openCompressedArchive(file)
		if err != nil {
			file.Close()
			return nil, err
		}
		return compressed, nil
	case strings.HasSuffix(name, archiveDedupSuffix):
		defer file.Close() // The parsed container keeps only its packs open.
		deduplicated, err := openDedupArchive(root, file)
		if err != nil {
			return nil, err
		}
		return deduplicated, nil
	default:
		return file, nil
	}
}

func (a *callArchive) stat(session, call string) (os.FileInfo, error) {
	source, err := a.open(session, call)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return source.Stat()
}
