// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// StartMaintenance visits the files that predate this archive owner; a program
// that keeps running comes back to its own calls (keepArchivesCompact). One chat
// at a time, sealed calls are deduplicated into .mdxd containers and existing
// .mdxz containers are converted too; a call whose records do not decompose
// keeps the .mdxz path. No inference or conversation state is changed.
func (a *callArchive) StartMaintenance(parent context.Context, sessions []string, ready <-chan struct{}) {
	a.mu.Lock()
	if a.closed || a.maintenanceDone != nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	a.maintenanceCancel, a.maintenanceDone = cancel, done
	cutoff := a.openedAt
	sessions = append([]string(nil), sessions...)
	a.mu.Unlock()
	go func() {
		defer close(done)
		if ready != nil {
			select {
			case <-ready:
			case <-ctx.Done():
				return
			}
		}
		a.maintain(ctx, sessions, cutoff)
	}()
}

func (a *callArchive) maintain(ctx context.Context, sessions []string, cutoff time.Time) {
	var stats archiveMaintenanceStats
	report := func(err error) {
		if err != nil && !errors.Is(err, context.Canceled) {
			stats.failed++
			if stats.failed <= 3 {
				log.Printf("Call archive maintenance preserved original: %v", err)
			}
		}
	}
	for _, session := range sessions {
		if ctx.Err() != nil {
			break
		}
		a.maintainSession(ctx, session, cutoff, &stats, report)
	}
	if stats.converted != 0 || stats.compressed != 0 || stats.kept != 0 || stats.failed != 0 {
		log.Printf("Call archive maintenance finished: converted=%d compressed=%d kept=%d known=%d preserved_after_error=%d bytes_before=%d bytes_after=%d",
			stats.converted, stats.compressed, stats.kept, stats.known, stats.failed, stats.before, stats.after)
	}
}

var (
	archivePassEvery = 6 * time.Hour
	archivePassAge   = time.Hour // a call that somebody may still be looking at stays as it is
)

// keepArchivesCompact repeats the pass for the conversations that had calls since
// the last one: a program that runs for weeks would keep every prompt twice.
func (s *Service) keepArchivesCompact(ready <-chan struct{}) {
	if ready != nil {
		select {
		case <-ready:
		case <-s.ctx.Done():
			return
		}
	}
	for last := s.archive.openedAt; ; {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(archivePassEvery):
		}
		begun, sessions := time.Now(), []string{}
		entries, _ := os.ReadDir(s.archive.root)
		for _, entry := range entries {
			if !entry.IsDir() || !sessionName.MatchString(entry.Name()) || s.sessionDeleted(entry.Name()) {
				continue
			}
			if calls, err := os.Stat(filepath.Join(s.archive.root, entry.Name(), "calls")); err == nil && calls.ModTime().After(last) {
				sessions = append(sessions, entry.Name())
			}
		}
		s.archive.maintain(s.ctx, sessions, begun.Add(-archivePassAge))
		last = begun.Add(-archivePassAge)
	}
}

func syncArchiveDirectory(root *os.Root) error {
	// Same convention as securematerial.SyncDirectory: Windows does not offer
	// the supported directory-sync operation; this is not a power-loss promise.
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func archiveFileUnchanged(root *os.Root, name string, before os.FileInfo) error {
	after, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || isMemoryReparsePoint(after) || !os.SameFile(before, after) ||
		after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return fmt.Errorf("archive identity or contents changed during maintenance")
	}
	return nil
}

func verifyCompressedArchive(ctx context.Context, root *os.Root, name string, size int64, digest [32]byte) (os.FileInfo, error) {
	file, err := openArchiveRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	source, err := openCompressedArchive(file)
	if err != nil {
		return nil, err
	}
	if source.size != size || source.digest != digest {
		return nil, fmt.Errorf("compressed archive does not match original size and digest")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, attachmentReader{ctx: ctx, reader: source})
	if err != nil {
		return nil, err
	}
	if n != size || !equalArchiveDigest(hash.Sum(nil), digest) {
		return nil, fmt.Errorf("compressed archive reconstruction differs from original")
	}
	return file.Stat()
}

func equalArchiveDigest(raw []byte, digest [32]byte) bool {
	if len(raw) != len(digest) {
		return false
	}
	for i := range digest {
		if raw[i] != digest[i] {
			return false
		}
	}
	return true
}

func (a *callArchive) compactSealed(ctx context.Context, session, call string, cutoff time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, err := a.path(session, call); err != nil {
		return false, err
	}
	if a.callActive(session, call) {
		return false, nil
	}
	root, err := a.openDirectory(session)
	if err != nil {
		return false, err
	}
	defer root.Close()
	name := call + ".jsonl"
	file, err := openArchiveRegular(root, name)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return false, err
	}
	if before.Size() < archiveBlockBytes || !before.ModTime().Before(cutoff) {
		return false, nil
	}
	if before.Size() > int64(archiveMaxBlocks)*archiveBlockBytes {
		return false, fmt.Errorf("archive exceeds the bounded maintenance index; original retained")
	}
	hash := sha256.New()
	prefix, err := recoverArchiveReader(session, call, 0, 0, io.TeeReader(attachmentReader{ctx: ctx, reader: file}, hash))
	if err != nil {
		return false, err
	}
	if !prefix.Sealed || prefix.UnknownTail || prefix.Bytes != before.Size() {
		return false, nil
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	compressedName := name + archiveCompressedSuffix
	if _, err := root.Lstat(compressedName); os.IsNotExist(err) {
		var nonce [12]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return false, err
		}
		temporaryName := fmt.Sprintf(".%s-%x.compacting", call, nonce)
		temporary, err := root.OpenFile(temporaryName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return false, err
		}
		defer root.Remove(temporaryName)
		writtenDigest, writeErr := writeCompressedArchive(ctx, temporary, io.NewSectionReader(file, 0, before.Size()), before.Size())
		if writeErr == nil {
			writeErr = temporary.Sync()
		}
		closeErr := temporary.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return false, err
		}
		if writtenDigest != digest {
			return false, fmt.Errorf("archive changed while compressing; original retained")
		}
		if _, err := verifyCompressedArchive(ctx, root, temporaryName, before.Size(), digest); err != nil {
			return false, err
		}
		temporaryInfo, err := root.Stat(temporaryName)
		if err != nil {
			return false, err
		}
		if temporaryInfo.Size() >= before.Size() {
			return false, nil // Compression must actually reclaim space.
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// Link is atomic and exclusive. It never overwrites an unknown older
		// container. Volumes without hard links publish the verified copy once
		// through an exclusive create; the container is verified again below.
		if err := a.linkArchive(root, temporaryName, compressedName); err != nil && !os.IsExist(err) {
			if copyErr := copyArchiveExclusive(ctx, root, temporaryName, compressedName); copyErr != nil {
				return false, fmt.Errorf("publish compressed archive: %w", errors.Join(err, copyErr))
			}
		}
		if err := syncArchiveDirectory(root); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	compressedInfo, err := verifyCompressedArchive(ctx, root, compressedName, before.Size(), digest)
	if err != nil {
		return false, err
	}
	if err := syncArchiveDirectory(root); err != nil {
		return false, err
	}
	// Re-read and hash the still-open original immediately before removal.
	// A changed inode, size, time, or byte sequence leaves both files intact.
	hash.Reset()
	n, err := io.Copy(hash, attachmentReader{ctx: ctx, reader: io.NewSectionReader(file, 0, before.Size())})
	if err != nil {
		return false, err
	}
	if n != before.Size() || !equalArchiveDigest(hash.Sum(nil), digest) {
		return false, fmt.Errorf("original archive changed before removal")
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := archiveFileUnchanged(root, name, before); err != nil {
		return false, err
	}
	if err := archiveFileUnchanged(root, compressedName, compressedInfo); err != nil {
		return false, err
	}
	if err := root.Remove(name); err != nil {
		return false, err
	}
	return true, syncArchiveDirectory(root)
}
