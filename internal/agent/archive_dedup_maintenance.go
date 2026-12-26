// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"syscall"
	"time"
)

// Calls below this size stay plain JSONL and are never opened by the pass.
// Recorded chats begin around 32 KiB per call (system prompt and catalogue).
const archiveDedupMinBytes = 16 << 10

// The per-chat memo lists calls judged not convertible by name, size and
// modification time, so an unchanged file is never read again at startup.
const archiveMaintenanceStateName = "archive-maintenance.json"
const archiveMaintenanceStateSchema = "mdx-agent-call-maintenance/1"
const archiveMaintenanceStateBytes = 8 << 20
const archivePaceLimit = time.Second

var archivePackFileName = regexp.MustCompile(`^chunks-([0-9]{6})\.pack$`)
var archiveStaleTemporary = regexp.MustCompile(`^\.(call-[a-f0-9]{32}-[a-f0-9]{24}\.compacting|archive-maintenance-[a-f0-9]{24}\.tmp)$`)
var archiveSealLine = regexp.MustCompile(`^\{"seq":[1-9][0-9]*,"kind":"seal"\}\n$`)

type archiveCallForms struct {
	raw, compressed, dedup os.FileInfo
}

type archiveCallOutcome struct {
	converted, compressed, kept, known, worked bool
	before, after                              int64
}

type archiveMaintenanceStats struct {
	converted, compressed, kept, known, failed int
	before, after                              int64
}

func (s *archiveMaintenanceStats) add(out archiveCallOutcome) {
	for _, counted := range []struct {
		yes   bool
		total *int
	}{{out.converted, &s.converted}, {out.compressed, &s.compressed}, {out.kept, &s.kept}, {out.known, &s.known}} {
		if counted.yes {
			*counted.total++
		}
	}
	s.before += out.before
	s.after += out.after
}

type archiveSkipEntry struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime_ns"`
}

type archiveMaintenanceState struct {
	Schema string             `json:"schema"`
	Skip   []archiveSkipEntry `json:"skip"`
}

// archiveSessionPass holds one chat's state for one maintenance pass. Packs
// are scanned only when the first call of the chat needs conversion.
type archiveSessionPass struct {
	archive  *callArchive
	ctx      context.Context
	root     *os.Root
	session  string
	cutoff   time.Time
	packs    []uint32
	store    *archivePackStore
	storeErr error
	skip     map[string]archiveSkipEntry
	present  map[string]bool
	dirty    bool
}

func (p *archiveSessionPass) chunkStore() (*archivePackStore, error) {
	if p.store == nil && p.storeErr == nil {
		p.store, p.storeErr = openArchivePackStore(p.ctx, p.root, p.packs, p.archive.packLimit)
	}
	return p.store, p.storeErr
}

func (p *archiveSessionPass) close() int64 {
	if p.store == nil {
		return 0
	}
	appended := p.store.appended
	p.store.close()
	p.store = nil
	return appended
}

func (p *archiveSessionPass) loadSkip() {
	file, err := openArchiveRegular(p.root, archiveMaintenanceStateName)
	if err != nil {
		p.dirty = !os.IsNotExist(err)
		return
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, archiveMaintenanceStateBytes+1))
	var state archiveMaintenanceState
	if err != nil || len(raw) > archiveMaintenanceStateBytes || json.Unmarshal(raw, &state) != nil || state.Schema != archiveMaintenanceStateSchema {
		p.dirty = true // A damaged memo only means some calls are examined again.
		return
	}
	for _, entry := range state.Skip {
		if _, form := archiveCallForm(entry.Name); form != "" {
			p.skip[entry.Name] = entry
		}
	}
}

func (p *archiveSessionPass) skipped(name string, info os.FileInfo) bool {
	entry, ok := p.skip[name]
	return ok && entry.Size == info.Size() && entry.MTime == info.ModTime().UnixNano()
}

func (p *archiveSessionPass) remember(name string, info os.FileInfo) {
	p.skip[name] = archiveSkipEntry{Name: name, Size: info.Size(), MTime: info.ModTime().UnixNano()}
	p.present[name] = true
	p.dirty = true
}

// saveSkip replaces the memo atomically. It is this pass's own state file,
// never a call representation, so replacing it cannot lose call data.
// Entries of files that no longer exist are dropped.
func (p *archiveSessionPass) saveSkip() error {
	for name := range p.skip {
		if !p.present[name] {
			delete(p.skip, name)
			p.dirty = true
		}
	}
	if !p.dirty {
		return nil
	}
	if len(p.skip) == 0 {
		if err := p.root.Remove(archiveMaintenanceStateName); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	state := archiveMaintenanceState{Schema: archiveMaintenanceStateSchema, Skip: make([]archiveSkipEntry, 0, len(p.skip))}
	for _, entry := range p.skip {
		state.Skip = append(state.Skip, entry)
	}
	sort.Slice(state.Skip, func(i, j int) bool { return state.Skip[i].Name < state.Skip[j].Name })
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := replaceArchiveState(p.root, archiveMaintenanceStateName, raw); err != nil {
		return err
	}
	p.dirty = false
	return nil
}

// replaceArchiveState writes one of the small derived files beside the calls.
func replaceArchiveState(root *os.Root, name string, raw []byte) error {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	temporary := fmt.Sprintf(".archive-maintenance-%x.tmp", nonce)
	if err := writeArchiveExclusive(root, temporary, raw); err != nil {
		return err
	}
	err := root.Rename(temporary, name)
	for pause, until := time.Millisecond, time.Now().Add(2*time.Second); inUseOnWindows(err) && time.Now().Before(until); pause = min(2*pause, 50*time.Millisecond) {
		time.Sleep(pause)
		err = root.Rename(temporary, name)
	}
	if err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	return syncArchiveDirectory(root)
}

// inUseOnWindows: Windows refuses to replace a file while anybody reads it.
func inUseOnWindows(err error) bool {
	const sharingViolation = syscall.Errno(32)
	return runtime.GOOS == "windows" && err != nil && (errors.Is(err, fs.ErrPermission) || errors.Is(err, sharingViolation))
}

// writeArchiveExclusive creates name and never overwrites an existing file.
// A failed write removes the partial file: nothing reads this name while the
// form it was built from still exists.
func writeArchiveExclusive(root *os.Root, name string, data []byte) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.Join(err, root.Remove(name))
	}
	return syncArchiveDirectory(root)
}

// copyArchiveExclusive publishes a verified temporary file on volumes without
// hard links. The exclusive create never replaces an existing container.
func copyArchiveExclusive(ctx context.Context, root *os.Root, from, to string) error {
	source, err := openArchiveRegular(root, from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := root.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, attachmentReader{ctx: ctx, reader: source})
	if err == nil {
		err = target.Sync()
	}
	if closeErr := target.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.Join(err, root.Remove(to))
	}
	return nil
}

func (a *callArchive) maintenanceHook(step, call string) {
	if a.maintenanceStep != nil {
		a.maintenanceStep(step, call)
	}
}

func (a *callArchive) linkArchive(root *os.Root, oldname, newname string) error {
	if a.link != nil {
		return a.link(root, oldname, newname)
	}
	return root.Link(oldname, newname)
}

func (a *callArchive) callActive(session, call string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return true
	}
	for writer := range a.writers {
		if writer.prefix.SessionID == session && writer.prefix.CallID == call {
			return true
		}
	}
	return false
}

// archivePace keeps the background pass near half of one core: after each
// examined call it rests as long as the call took, up to a second.
func archivePace(ctx context.Context, worked time.Duration) {
	pause := min(worked, archivePaceLimit)
	if pause <= 0 {
		return
	}
	timer := time.NewTimer(pause)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// maintainSession visits one chat. It reads only the directory listing for
// calls that are already deduplicated, below the size floor, newer than this
// owner or remembered as not convertible.
func (a *callArchive) maintainSession(ctx context.Context, session string, cutoff time.Time, stats *archiveMaintenanceStats, report func(error)) {
	ctx, end, allowed := a.beginVisit(ctx, session)
	if !allowed {
		return
	}
	defer end()
	lock := a.sessionMaintenanceLock(session)
	lock.Lock()
	defer lock.Unlock()
	root, err := a.openDirectory(session)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		report(err)
		return
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		report(err)
		return
	}
	entries, err := directory.ReadDir(-1)
	directory.Close()
	if err != nil {
		report(err)
		return
	}
	pass := &archiveSessionPass{archive: a, ctx: ctx, root: root, session: session, cutoff: cutoff,
		skip: map[string]archiveSkipEntry{}, present: make(map[string]bool, len(entries))}
	calls, deduplicated := map[string]*archiveCallForms{}, map[string]string{}
	memo := false
	for _, entry := range entries {
		name := entry.Name()
		pass.present[name] = true
		if !entry.Type().IsRegular() {
			continue
		}
		if name == archiveMaintenanceStateName {
			memo = true
			continue
		}
		if match := archivePackFileName.FindStringSubmatch(name); match != nil {
			if number, err := strconv.ParseUint(match[1], 10, 32); err == nil && number > 0 {
				pass.packs = append(pass.packs, uint32(number))
			}
			continue
		}
		call, form := archiveCallForm(name)
		if form == ".jsonl"+archiveDedupSuffix {
			deduplicated[call] = name // Nearly every file: looked at only beside another form.
			continue
		}
		stale := archiveStaleTemporary.MatchString(name)
		if form == "" && !stale {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil {
			continue // Removed since the listing.
		}
		if stale {
			// An interrupted earlier pass left it; nothing references it.
			if info.ModTime().Before(cutoff) {
				if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
					report(err)
				}
			}
			continue
		}
		forms := calls[call]
		if forms == nil {
			forms = &archiveCallForms{}
			calls[call] = forms
		}
		switch form {
		case ".jsonl":
			forms.raw = info
		default:
			forms.compressed = info
		}
	}
	for call, forms := range calls {
		if name := deduplicated[call]; name != "" {
			if info, err := root.Lstat(name); err == nil {
				forms.dedup = info
			}
		}
	}
	if memo {
		pass.loadSkip()
	}
	names := make([]string, 0, len(calls))
	for call := range calls {
		names = append(names, call)
	}
	sort.Strings(names)
	for _, call := range names {
		if ctx.Err() != nil {
			break
		}
		started := time.Now()
		outcome, err := a.maintainCall(ctx, pass, call, *calls[call])
		stats.add(outcome)
		report(err)
		if outcome.worked {
			archivePace(ctx, time.Since(started))
		}
	}
	stats.after += pass.close()
	report(pass.saveSkip())
}

func (a *callArchive) maintainCall(ctx context.Context, pass *archiveSessionPass, call string, forms archiveCallForms) (archiveCallOutcome, error) {
	var out archiveCallOutcome
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if a.callActive(pass.session, call) {
		return out, nil
	}
	sourceName, source := call+".jsonl", forms.raw
	switch {
	case forms.raw != nil:
		if !forms.raw.ModTime().Before(pass.cutoff) {
			return out, nil // Written by this process; a later startup converts it.
		}
		if forms.raw.Size() < archiveDedupMinBytes && forms.compressed == nil && forms.dedup == nil {
			return out, nil
		}
	case forms.compressed != nil:
		sourceName, source = call+".jsonl"+archiveCompressedSuffix, forms.compressed
	default:
		return out, nil // Already deduplicated.
	}
	if pass.skipped(sourceName, source) {
		out.known = true
		return out, nil
	}
	a.maintenanceHook("examine", call)
	out, err := a.convertCall(ctx, pass, call, forms)
	out.worked = true
	var unconvertible archiveUnconvertible
	if errors.As(err, &unconvertible) {
		pass.remember(sourceName, source)
		out.kept = true
		return out, nil
	}
	return out, err
}

// convertCall replaces the preferred existing form of one sealed call by a
// verified .mdxd. Order: chunks are appended and synced, the container is
// created exclusively and synced, the container is reconstructed completely
// and compared with the source length and SHA-256, the source is checked
// unchanged, and only then the .mdxz and finally the raw original are removed.
func (a *callArchive) convertCall(ctx context.Context, pass *archiveSessionPass, call string, forms archiveCallForms) (archiveCallOutcome, error) {
	var out archiveCallOutcome
	root := pass.root
	name := call + ".jsonl"
	sourceName, listed := name, forms.raw
	if forms.raw == nil {
		sourceName, listed = name+archiveCompressedSuffix, forms.compressed
	}
	dedupName := name + archiveDedupSuffix
	file, err := openArchiveRegular(root, sourceName)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return out, err
	}
	if before.Size() != listed.Size() || !before.ModTime().Equal(listed.ModTime()) {
		return out, nil // Changed since the listing; the next startup decides.
	}
	var source io.ReaderAt = file
	size := before.Size()
	if forms.raw == nil {
		compressed, err := openCompressedArchive(file)
		if err != nil {
			return out, archiveUnconvertible{"unreadable compressed archive: " + err.Error()}
		}
		source, size = compressed, compressed.size
	} else if !archiveTailSealed(file, size) {
		return out, archiveUnconvertible{"not sealed"}
	}
	if size > archiveDedupMaxLogical {
		return a.compactFallback(ctx, pass, call, forms)
	}
	if forms.dedup != nil {
		digest, err := archiveSourceDigest(ctx, pass.session, call, source, size)
		if err != nil {
			return out, err
		}
		verifyErr := verifyDedupArchive(ctx, root, dedupName, size, digest)
		if verifyErr == nil {
			return a.finishDedup(ctx, pass, call, forms, file, before, digest)
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		removable, err := archiveDedupRemovable(root, dedupName)
		if err != nil {
			return out, err
		}
		if !removable {
			return out, archiveUnconvertible{"an unknown deduplicated container exists: " + verifyErr.Error()}
		}
		// The source is still preferred by every reader, so this incomplete or
		// mismatched container was never read: it is an interrupted publication.
		if err := root.Remove(dedupName); err != nil && !os.IsNotExist(err) {
			return out, err
		}
		if err := syncArchiveDirectory(root); err != nil {
			return out, err
		}
	}
	store, err := pass.chunkStore()
	if err != nil {
		return out, err
	}
	builder := newArchiveDedupBuilder(store)
	digest, err := scanArchiveForDedup(ctx, pass.session, call, io.NewSectionReader(source, 0, size), size, builder)
	var body []byte
	if err == nil {
		body, err = builder.finish()
	}
	if errors.Is(err, errArchiveNotDecomposable) || errors.Is(err, errArchiveDedupBound) {
		return a.compactFallback(ctx, pass, call, forms)
	}
	if err != nil {
		return out, err
	}
	if err := store.sync(); err != nil {
		return out, err
	}
	a.maintenanceHook("pack-appended", call)
	if err := ctx.Err(); err != nil {
		return out, err
	}
	encoded, err := encodeArchiveDedupContainer(body, size, digest)
	if err != nil {
		return out, err
	}
	if err := writeArchiveExclusive(root, dedupName, encoded); err != nil {
		return out, err
	}
	a.maintenanceHook("container-written", call)
	if err := verifyDedupArchive(ctx, root, dedupName, size, digest); err != nil {
		return out, errors.Join(err, root.Remove(dedupName))
	}
	return a.finishDedup(ctx, pass, call, forms, file, before, digest)
}

func (a *callArchive) finishDedup(ctx context.Context, pass *archiveSessionPass, call string, forms archiveCallForms, file *os.File, before os.FileInfo, digest [32]byte) (archiveCallOutcome, error) {
	var out archiveCallOutcome
	root := pass.root
	name := call + ".jsonl"
	sourceName := name
	if forms.raw == nil {
		sourceName = name + archiveCompressedSuffix
	} else {
		// Re-hash the still-open original immediately before removal.
		hash := sha256.New()
		n, err := io.Copy(hash, attachmentReader{ctx: ctx, reader: io.NewSectionReader(file, 0, before.Size())})
		if err != nil {
			return out, err
		}
		if n != before.Size() || !equalArchiveDigest(hash.Sum(nil), digest) {
			return out, fmt.Errorf("original archive changed before removal")
		}
	}
	dedupInfo, err := root.Lstat(name + archiveDedupSuffix)
	if err != nil {
		return out, err
	}
	if err := archiveFileUnchanged(root, sourceName, before); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	a.maintenanceHook("before-source-removal", call)
	if forms.raw != nil && forms.compressed != nil {
		// While the raw original exists it is preferred, so removing the
		// .mdxz first never exposes a damaged .mdxz instead of the .mdxd.
		if err := root.Remove(name + archiveCompressedSuffix); err != nil && !os.IsNotExist(err) {
			return out, err
		}
		out.before += forms.compressed.Size()
	}
	if err := file.Close(); err != nil {
		return out, err
	}
	if err := root.Remove(sourceName); err != nil {
		return out, err
	}
	out.converted = true
	out.before += before.Size()
	out.after += dedupInfo.Size()
	return out, syncArchiveDirectory(root)
}

// compactFallback keeps the original .mdxz path for a raw call whose records
// do not decompose or whose container would exceed its bounds.
func (a *callArchive) compactFallback(ctx context.Context, pass *archiveSessionPass, call string, forms archiveCallForms) (archiveCallOutcome, error) {
	var out archiveCallOutcome
	if forms.raw == nil {
		return out, archiveUnconvertible{"compressed archive cannot be deduplicated"}
	}
	changed, err := a.compactSealed(ctx, pass.session, call, pass.cutoff)
	if err != nil {
		return out, err
	}
	if !changed {
		return out, archiveUnconvertible{"neither deduplicated nor compressed"}
	}
	out.compressed = true
	out.before = forms.raw.Size()
	compressedName := call + ".jsonl" + archiveCompressedSuffix
	if info, err := pass.root.Lstat(compressedName); err == nil {
		out.after = info.Size()
		// Its logical bytes are the same non-decomposable records: the next
		// startup need not decompress it to learn that again.
		pass.remember(compressedName, info)
	}
	return out, nil
}

func archiveSourceDigest(ctx context.Context, session, call string, source io.ReaderAt, size int64) ([32]byte, error) {
	var digest [32]byte
	hash := sha256.New()
	prefix, err := recoverArchiveReader(session, call, 0, 0, io.TeeReader(attachmentReader{ctx: ctx, reader: io.NewSectionReader(source, 0, size)}, hash))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return digest, ctxErr
	}
	if err != nil || !prefix.Sealed || prefix.UnknownTail || prefix.Bytes != size {
		return digest, archiveUnconvertible{"not sealed"}
	}
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}

// verifyDedupArchive reconstructs the whole logical stream through the same
// reader that serves callers and compares its length and SHA-256.
func verifyDedupArchive(ctx context.Context, root *os.Root, name string, size int64, digest [32]byte) error {
	file, err := openArchiveRegular(root, name)
	if err != nil {
		return err
	}
	defer file.Close()
	source, err := openDedupArchive(root, file)
	if err != nil {
		return err
	}
	defer source.Close()
	if source.layout.size != size || source.layout.digest != digest {
		return fmt.Errorf("deduplicated archive does not match original size and digest")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, attachmentReader{ctx: ctx, reader: io.NewSectionReader(source, 0, size)})
	if err != nil {
		return err
	}
	if n != size || !equalArchiveDigest(hash.Sum(nil), digest) {
		return fmt.Errorf("deduplicated archive reconstruction differs from original")
	}
	return nil
}

// archiveDedupRemovable reports whether an invalid container is this
// version's interrupted publication (torn, zero-filled or version 1) rather
// than a container of an unknown newer format, which is never removed.
func archiveDedupRemovable(root *os.Root, name string) (bool, error) {
	file, err := openArchiveRegular(root, name)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	header := make([]byte, archiveDedupHeaderBytes)
	if n, _ := io.ReadFull(file, header); n < len(header) {
		return true, nil
	}
	if bytes.Equal(header, make([]byte, len(header))) {
		return true, nil
	}
	return bytes.Equal(header[:8], archiveDedupMagic[:]) && binary.LittleEndian.Uint32(header[8:12]) == archiveDedupVersion, nil
}

// archiveTailSealed is a cheap first check that a raw call ends with its seal
// record; a partial call is then remembered without reading it whole.
func archiveTailSealed(file io.ReaderAt, size int64) bool {
	const window = 64
	if size <= 0 {
		return false
	}
	tail := make([]byte, min(size, window))
	if _, err := file.ReadAt(tail, size-int64(len(tail))); err != nil {
		return false
	}
	start := bytes.LastIndexByte(tail[:len(tail)-1], '\n') + 1
	if start == 0 && size > window {
		return false
	}
	return archiveSealLine.Match(tail[start:])
}
