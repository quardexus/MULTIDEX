// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/securematerial"
)

var archiveCallName = regexp.MustCompile(`^call-[a-f0-9]{32}$`)
var archiveFieldName = regexp.MustCompile(`^[a-z][a-z0-9_/-]{0,95}$`)

type callArchive struct {
	root               string
	mu                 sync.Mutex
	writers            map[*archiveWriter]struct{}
	closed             bool
	closeErr           error
	openedAt           time.Time
	maintenanceCancel  context.CancelFunc
	maintenanceDone    chan struct{}
	sessionMaintenance sync.Map // session ID -> *sync.Mutex; deletion fences compaction
	thinking           callThinking
	visitMu            sync.Mutex
	visits             map[string]context.CancelFunc // chats the maintenance works on
	held               map[string]int                // chats it must leave alone
	// Tests only; zero values are the production behaviour: observe named
	// maintenance steps, replace hard links, and bound pack file size.
	maintenanceStep func(step, call string)
	link            func(root *os.Root, oldname, newname string) error
	packLimit       int64
}

type archiveFile interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

type archiveWriter struct {
	mu      sync.Mutex
	file    archiveFile
	owner   *callArchive
	prefix  ArchivePrefix
	failed  error
	closed  bool
	attempt uint64
}

func newCallArchive(root string) (*callArchive, error) {
	if root == "" {
		return nil, fmt.Errorf("archive directory is required")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &callArchive{root: absolute, writers: map[*archiveWriter]struct{}{}, openedAt: time.Now()}, nil
}

func (a *callArchive) path(session, call string) (string, error) {
	if !sessionName.MatchString(session) || !archiveCallName.MatchString(call) {
		return "", fmt.Errorf("invalid archive identity")
	}
	return filepath.Join(a.root, session, "calls", call+".jsonl"), nil
}

// Begin never reopens an existing call, including a partial one. The caller
// owns admission: input must be committed before it invokes a provider.
func (a *callArchive) Begin(session, call string, input json.RawMessage) (*archiveWriter, error) {
	if !json.Valid(input) || !utf8.Valid(input) {
		return nil, fmt.Errorf("invalid archive input JSON")
	}
	w, err := a.create(session, call)
	if err != nil {
		return nil, err
	}
	// The input can be large: other calls must not wait for it.
	w.mu.Lock()
	// SyncDirectory follows the platform's existing durability convention. On
	// Windows directory-sync is unsupported; this is not a power-loss guarantee.
	if err = securematerial.SyncDirectory(filepath.Join(a.root, session, "calls")); err == nil {
		err = w.record(archiveRecord{Kind: "begin", Schema: archiveSchema, SessionID: session, CallID: call})
	}
	if err == nil {
		err = w.append("input", string(input))
	}
	if err != nil {
		w.failed = err
	}
	w.mu.Unlock()
	if err != nil {
		return w, errors.Join(err, w.Close())
	}
	return w, nil
}

// create opens the new file and registers its writer, so that Close and the
// maintenance know about it from the start.
func (a *callArchive) create(session, call string) (*archiveWriter, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, errArchiveOwnerClosed
	}
	name, err := a.path(session, call)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(name)
	for _, suffix := range []string{archiveCompressedSuffix, archiveDedupSuffix} {
		if _, err := os.Lstat(name + suffix); err == nil {
			return nil, os.ErrExist
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if err = os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	w := &archiveWriter{file: file, owner: a, prefix: ArchivePrefix{SessionID: session, CallID: call, Fields: map[string]int64{}, Source: "synced"}}
	a.writers[w] = struct{}{}
	return w, nil
}

// Close releases owned file handles without waiting for provider callbacks.
// Service admission has already fenced writes; partial calls stay unsealed.
func (a *callArchive) Close() error {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		if a.maintenanceCancel != nil {
			a.maintenanceCancel()
		}
		for writer := range a.writers {
			a.closeErr = errors.Join(a.closeErr, writer.closeFile())
		}
		a.writers = nil
	}
	done, err := a.maintenanceDone, a.closeErr
	a.mu.Unlock()
	a.thinking.stop()
	if done != nil {
		<-done
	}
	a.thinking.running.Wait()
	return err
}

// record writes the records and flushes them together. The prefix tells only
// what is flushed.
func (w *archiveWriter) record(records ...archiveRecord) error {
	written := 0
	for index := range records {
		records[index].Seq = w.prefix.Seq + uint64(index) + 1
		raw, err := json.Marshal(records[index])
		if err == nil && len(raw) >= archiveRecordBytes {
			err = fmt.Errorf("archive record exceeds bound")
		}
		if err != nil {
			if index == 0 {
				return err
			}
			return w.lost(err)
		}
		raw = append(raw, '\n')
		n, err := w.file.Write(raw)
		if err == nil && n != len(raw) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return w.lost(err)
		}
		written += n
	}
	if err := w.file.Sync(); err != nil {
		return w.lost(err)
	}
	w.prefix.Seq += uint64(len(records))
	w.prefix.Bytes += int64(written)
	for _, record := range records {
		if record.Kind == "text" {
			w.prefix.Fields[record.Field] += int64(utf8.RuneCountInString(record.Text))
		}
		if record.Kind == "seal" {
			w.prefix.Sealed = true
		}
	}
	return nil
}

func (w *archiveWriter) lost(err error) error {
	w.failed = err
	w.prefix.UnknownTail = true
	return err
}

func (w *archiveWriter) usable() error {
	if w.failed != nil {
		return w.failed
	}
	if w.closed || w.prefix.Sealed {
		return fmt.Errorf("archive is closed or sealed")
	}
	return nil
}

func (w *archiveWriter) append(field, text string) error {
	if err := w.usable(); err != nil {
		return err
	}
	if !archiveFieldName.MatchString(field) || !utf8.ValidString(text) {
		return fmt.Errorf("invalid archive field or UTF-8")
	}
	// Empty fields are recorded so unavailable and observed-empty stay distinct.
	var records []archiveRecord
	for offset := w.prefix.Fields[field]; ; {
		count := min(len(text), archiveChunkBytes)
		for count < len(text) && !utf8.RuneStart(text[count]) {
			count--
		}
		records = append(records, archiveRecord{Kind: "text", Field: field, Offset: offset, Text: text[:count]})
		offset += int64(utf8.RuneCountInString(text[:count]))
		text = text[count:]
		if text == "" {
			return w.record(records...)
		}
	}
}

func (w *archiveWriter) Append(field, text string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if field != "draft" && field != "reasoning" && field != "final" {
		return fmt.Errorf("unsupported stream field")
	}
	if _, ok := w.prefix.Fields[field]; field == "final" && ok {
		return fmt.Errorf("authoritative final is already recorded")
	}
	return w.append(field, text)
}

func (w *archiveWriter) Dispatch(attempt uint64, transport string, data json.RawMessage, capacity *inference.CallCapacity) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if attempt != w.attempt+1 || transport == "" || !json.Valid(data) || !utf8.Valid(data) {
		return fmt.Errorf("invalid archive dispatch")
	}
	label, err := json.Marshal(transport)
	if err != nil {
		return err
	}
	// Do not re-marshal RawMessage: whitespace in the observed dispatch frame
	// is part of the exact supplied data. Nested wire bodies remain exact too.
	raw := fmt.Sprintf(`{"attempt":%d,"transport":%s,"data":`, attempt, label) + string(data)
	if capacity != nil {
		facts, err := json.Marshal(capacity)
		if err != nil {
			return err
		}
		raw += `,"capacity":` + string(facts)
	}
	raw += "}"
	if err = w.append(fmt.Sprintf("dispatch/%d", attempt), raw); err != nil {
		return err
	}
	w.attempt = attempt
	return nil
}

// Seal records terminal metadata after the separately stored authoritative
// final. A failed terminal write leaves a partial archive and is never retried.
func (w *archiveWriter) Seal(terminal json.RawMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !json.Valid(terminal) || !utf8.Valid(terminal) {
		return fmt.Errorf("invalid archive terminal JSON")
	}
	if err := w.append("terminal", string(terminal)); err != nil {
		return err
	}
	return w.record(archiveRecord{Kind: "seal"})
}

func (w *archiveWriter) Prefix() ArchivePrefix {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.prefix
	p.Fields = make(map[string]int64, len(w.prefix.Fields))
	for field, total := range w.prefix.Fields {
		p.Fields[field] = total
	}
	return p
}

func (w *archiveWriter) Close() error {
	err := w.closeFile()
	// Do not hold writer.mu while taking owner.mu: owner shutdown closes its
	// writers under owner.mu and must also serialize concurrent Close callers.
	if w.owner != nil {
		w.owner.mu.Lock()
		delete(w.owner.writers, w)
		w.owner.mu.Unlock()
	}
	return err
}

func (w *archiveWriter) closeFile() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return w.failed
	}
	w.closed = true
	err := w.file.Close()
	if err != nil {
		w.failed = errors.Join(w.failed, err)
		w.prefix.UnknownTail = true
	}
	return w.failed
}

func archiveLine(reader *bufio.Reader) (archiveRecord, int64, error) {
	raw := []byte{}
	for {
		part, err := reader.ReadSlice('\n')
		raw = append(raw, part...)
		if len(raw) > archiveRecordBytes {
			return archiveRecord{}, int64(len(raw)), fmt.Errorf("archive record exceeds bound")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return archiveRecord{}, int64(len(raw)), err
		}
		var record archiveRecord
		if !utf8.Valid(raw) || json.Unmarshal(raw, &record) != nil {
			return record, int64(len(raw)), fmt.Errorf("invalid archive record")
		}
		return record, int64(len(raw)), nil
	}
}

// Recover observes complete records without truncating or reopening an unknown
// tail. No record is added, and no old call can be dispatched by recovery.
func (a *callArchive) Recover(session, call string) (ArchivePrefix, error) {
	return a.recover(session, call, 0, 0)
}

// RecoverPrefix derives field totals from an exact server-validated byte/seq
// boundary. Client-provided totals are never used by the public reader wrapper.
func (a *callArchive) RecoverPrefix(session, call string, seq uint64, size int64) (ArchivePrefix, error) {
	if seq == 0 || size <= 0 {
		return ArchivePrefix{}, fmt.Errorf("invalid pinned archive boundary")
	}
	return a.recover(session, call, seq, size)
}

func (a *callArchive) recover(session, call string, expectedSeq uint64, size int64) (ArchivePrefix, error) {
	p := ArchivePrefix{SessionID: session, CallID: call, Fields: map[string]int64{}, Source: "recovered"}
	file, err := a.open(session, call)
	if err != nil {
		return p, err
	}
	defer file.Close()
	var source io.Reader = file
	if size > 0 {
		info, statErr := file.Stat()
		if statErr != nil || info.Size() < size {
			return p, fmt.Errorf("pinned archive prefix is unavailable")
		}
		source = io.NewSectionReader(file, 0, size)
	}
	return recoverArchiveReader(session, call, expectedSeq, size, source)
}

func recoverArchiveReader(session, call string, expectedSeq uint64, size int64, source io.Reader) (ArchivePrefix, error) {
	p := ArchivePrefix{SessionID: session, CallID: call, Fields: map[string]int64{}, Source: "recovered"}
	reader := bufio.NewReaderSize(source, archiveRecordBytes)
	for {
		r, n, err := archiveLine(reader)
		if err != nil {
			if err == io.EOF && n == 0 {
				if size > 0 && (p.Bytes != size || p.Seq != expectedSeq) {
					return p, fmt.Errorf("pinned archive boundary differs")
				}
				return p, nil
			}
			p.UnknownTail = true
			if err == io.EOF {
				if size > 0 {
					return p, fmt.Errorf("pinned archive boundary cuts a record")
				}
				return p, nil
			}
			return p, fmt.Errorf("read archive after seq %d: %w", p.Seq, err)
		}
		if err := archiveAdvance(&p, r, n); err != nil {
			return p, err
		}
	}
}

// archiveAdvance applies one complete record of n bytes to the prefix of the
// call named by p, with the exact rules of recovery. Maintenance uses the same
// rules before it converts a call.
func archiveAdvance(p *ArchivePrefix, r archiveRecord, n int64) error {
	if r.Seq != p.Seq+1 || p.Sealed {
		p.UnknownTail = true
		return fmt.Errorf("invalid archive sequence after %d", p.Seq)
	}
	switch r.Kind {
	case "begin":
		if p.Seq != 0 || r.Schema != archiveSchema || r.SessionID != p.SessionID || r.CallID != p.CallID {
			p.UnknownTail = true
			return fmt.Errorf("mismatched archive header")
		}
	case "text":
		if p.Seq == 0 || !archiveFieldName.MatchString(r.Field) || r.Offset != p.Fields[r.Field] || !utf8.ValidString(r.Text) {
			p.UnknownTail = true
			return fmt.Errorf("invalid archive field sequence")
		}
		p.Fields[r.Field] += int64(utf8.RuneCountInString(r.Text))
	case "seal":
		if _, ok := p.Fields["terminal"]; !ok {
			p.UnknownTail = true
			return fmt.Errorf("archive seal has no terminal")
		}
		p.Sealed = true
	default:
		p.UnknownTail = true
		return fmt.Errorf("unknown archive record kind")
	}
	p.Seq = r.Seq
	p.Bytes += n
	return nil
}

// archiveCallForm names the call and representation suffix of a directory
// entry: ".jsonl", ".jsonl.mdxz" or ".jsonl.mdxd".
func archiveCallForm(name string) (string, string) {
	for _, suffix := range []string{".jsonl", ".jsonl" + archiveCompressedSuffix, ".jsonl" + archiveDedupSuffix} {
		if call, ok := strings.CutSuffix(name, suffix); ok && archiveCallName.MatchString(call) {
			return call, suffix
		}
	}
	return "", ""
}

// List returns identities only. Individual prefixes can be recovered lazily.
func (a *callArchive) List(session string) ([]string, error) {
	if !sessionName.MatchString(session) {
		return nil, fmt.Errorf("invalid archive session")
	}
	root, err := a.openDirectory(session)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	entries, err := directory.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	calls := []string{}
	seen := map[string]bool{}
	for _, entry := range entries {
		name, form := archiveCallForm(entry.Name())
		if !entry.IsDir() && form != "" && !seen[name] {
			calls = append(calls, name)
			seen[name] = true
		}
	}
	sort.Strings(calls)
	return calls, nil
}

// holdMaintenance ends the maintenance of these chats and keeps it away until
// release: with its rests one chat can take minutes, and a deletion must not wait.
func (a *callArchive) holdMaintenance(sessions []string) (release func()) {
	a.visitMu.Lock()
	defer a.visitMu.Unlock()
	if a.held == nil {
		a.held = map[string]int{}
	}
	for _, session := range sessions {
		a.held[session]++
		if stop := a.visits[session]; stop != nil {
			stop()
		}
	}
	return func() {
		a.visitMu.Lock()
		defer a.visitMu.Unlock()
		for _, session := range sessions {
			if a.held[session]--; a.held[session] <= 0 {
				delete(a.held, session)
			}
		}
	}
}

func (a *callArchive) beginVisit(ctx context.Context, session string) (_ context.Context, end func(), allowed bool) {
	a.visitMu.Lock()
	defer a.visitMu.Unlock()
	if a.held[session] > 0 {
		return ctx, func() {}, false
	}
	if a.visits == nil {
		a.visits = map[string]context.CancelFunc{}
	}
	ctx, stop := context.WithCancel(ctx)
	a.visits[session] = stop
	return ctx, func() {
		a.visitMu.Lock()
		delete(a.visits, session)
		a.visitMu.Unlock()
		stop()
	}, true
}

func (a *callArchive) sessionMaintenanceLock(id string) *sync.Mutex {
	lock, _ := a.sessionMaintenance.LoadOrStore(id, new(sync.Mutex))
	return lock.(*sync.Mutex)
}
