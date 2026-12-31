// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qboxstore

import (
	"os"
	"sync"
)

// verifiedArchive is what reading a whole package found.
type verifiedArchive struct {
	file     os.FileInfo
	digest   string    // of the bytes themselves
	manifest *Manifest // shared by every answer, never changed
	invalid  error     // why there is no manifest
}

type verifiedArchives struct {
	reading sync.Mutex // one package at a time
	mu      sync.Mutex
	known   map[string]verifiedArchive
}

// readArchive is replaced by tests that count whole reads.
var readArchive = readWholeArchive

// verified reads a package again only after its file changed, so a visitor's request does not hash the store.
func (s *Store) verified(path string) (verifiedArchive, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return verifiedArchive{}, err
	}
	if found, ok := s.archives.get(path, info); ok {
		return found, nil
	}
	s.archives.reading.Lock()
	defer s.archives.reading.Unlock()
	if found, ok := s.archives.get(path, info); ok {
		return found, nil
	}
	found, err := readArchive(path)
	if err != nil {
		return verifiedArchive{}, err
	}
	s.archives.put(path, found)
	return found, nil
}

func (a *verifiedArchives) get(path string, now os.FileInfo) (verifiedArchive, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	found, ok := a.known[path]
	return found, ok && found.file.Size() == now.Size() && found.file.ModTime().Equal(now.ModTime()) && os.SameFile(found.file, now)
}

func (a *verifiedArchives) put(path string, found verifiedArchive) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.known == nil {
		a.known = map[string]verifiedArchive{}
	}
	for old := range a.known {
		if _, err := os.Lstat(old); err != nil {
			delete(a.known, old)
		}
	}
	a.known[path] = found
}
