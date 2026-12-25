// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// CallThinking is what the heading over the thinking of a finished call shows.
type CallThinking struct {
	Observed   bool   `json:"observed"`
	DurationMS *int64 `json:"duration_ms,omitempty"`
}

const (
	thinkingCacheSize = 8192
	thinkingReaders   = 8
	thinkingFileBytes = 1 << 20
	thinkingFileName  = "thinking.json"
	thinkingSchema    = "mdx-agent-thinking/1"
)

// callThinking keeps what is known: a finished call never changes. A small file
// beside the calls holds it, so that opening a conversation reads no archive.
type callThinking struct {
	mu       sync.Mutex
	known    map[string]*sessionThinking
	size     int                      // calls of all sessions
	learning map[string]chan struct{} // session, closed when its calls are read
	closed   bool
	running  sync.WaitGroup
}

type sessionThinking struct {
	calls   map[string]*CallThinking // nil: the archive does not tell
	read    bool                     // its file
	unsaved bool
}

type savedThinking struct {
	Schema    string                  `json:"schema"`
	SessionID string                  `json:"session_id"`
	Calls     map[string]CallThinking `json:"calls"`
}

func (c *callThinking) session(id string) *sessionThinking {
	if c.known == nil || c.known[id] == nil && c.size >= thinkingCacheSize {
		c.known, c.size = map[string]*sessionThinking{}, 0
	}
	if c.known[id] == nil {
		c.known[id] = &sessionThinking{calls: map[string]*CallThinking{}}
	}
	return c.known[id]
}

func (c *callThinking) get(session, call string) (*CallThinking, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known[session] == nil {
		return nil, false
	}
	thinking, known := c.known[session].calls[call]
	return thinking, known
}

func (c *callThinking) put(session, call string, thinking *CallThinking) {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.session(session)
	if _, again := known.calls[call]; !again {
		c.size++
	}
	known.calls[call], known.unsaved = thinking, known.unsaved || thinking != nil
}

func (a *callArchive) thinkingFile(session string) string {
	return filepath.Join(a.root, session, "calls", thinkingFileName)
}

// openThinking reads the file of a session once. Without it the archives tell.
func (a *callArchive) openThinking(session string) {
	c := &a.thinking
	c.mu.Lock()
	read := c.session(session).read
	c.mu.Unlock()
	if read {
		return
	}
	saved := a.readThinkingFile(session)
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.session(session)
	known.read = true
	for call, thinking := range saved {
		if _, newer := known.calls[call]; !newer {
			known.calls[call] = &thinking
			c.size++
		}
	}
}

func (a *callArchive) readThinkingFile(session string) map[string]CallThinking {
	root, err := a.openDirectory(session)
	if err != nil {
		return nil
	}
	defer root.Close()
	file, err := openArchiveRegular(root, thinkingFileName)
	if err != nil {
		return nil
	}
	defer file.Close()
	var saved savedThinking
	raw, err := io.ReadAll(io.LimitReader(file, thinkingFileBytes+1))
	if err != nil || len(raw) > thinkingFileBytes || json.Unmarshal(raw, &saved) != nil || saved.Schema != thinkingSchema || saved.SessionID != session {
		return nil
	}
	return saved.Calls
}

// saveThinking is called with the maintenance lock of the session.
func (a *callArchive) saveThinking(root *os.Root, session string) {
	a.openThinking(session) // what another run knew stays
	c := &a.thinking
	c.mu.Lock()
	known := c.session(session)
	if !known.unsaved {
		c.mu.Unlock()
		return
	}
	saved := savedThinking{Schema: thinkingSchema, SessionID: session, Calls: make(map[string]CallThinking, len(known.calls))}
	for call, thinking := range known.calls {
		if thinking != nil {
			saved.Calls[call] = *thinking
		}
	}
	known.unsaved = false
	c.mu.Unlock()
	if raw, err := json.Marshal(saved); err == nil && len(raw) <= thinkingFileBytes {
		_ = replaceArchiveState(root, thinkingFileName, raw)
	}
}

// keepThinking saves behind the caller what a finished turn has told. A file
// without a call also tells: there is nothing more to learn.
func (a *callArchive) keepThinking(session string, always bool) {
	c := &a.thinking
	c.mu.Lock()
	defer c.mu.Unlock()
	if always {
		c.session(session).unsaved = true
	}
	if c.closed || c.known[session] == nil || !c.known[session].unsaved {
		return
	}
	c.running.Go(func() {
		fence := a.sessionMaintenanceLock(session)
		fence.Lock()
		defer fence.Unlock()
		if root, err := a.openDirectory(session); err == nil {
			defer root.Close()
			a.saveThinking(root, session)
		}
	})
}

// learn reads these calls once, however many windows show the conversation.
func (c *callThinking) learn(a *callArchive, session string, calls []string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if done := c.learning[session]; done != nil {
		return done
	}
	done := make(chan struct{})
	if c.closed {
		close(done)
		return done
	}
	if c.learning == nil {
		c.learning = map[string]chan struct{}{}
	}
	c.learning[session] = done
	c.running.Go(func() {
		a.readThinking(session, calls)
		c.mu.Lock()
		delete(c.learning, session)
		c.mu.Unlock()
		close(done)
	})
	return done
}

func (c *callThinking) stopping() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *callThinking) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.running.Wait()
}

// readThinking checks and lists the directory once: for every single call that
// costs more than the reading.
func (a *callArchive) readThinking(session string, calls []string) {
	fence := a.sessionMaintenanceLock(session) // no compaction and no deletion meanwhile
	fence.Lock()
	defer fence.Unlock()
	root, err := a.openDirectory(session)
	if err != nil {
		return
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return
	}
	names, err := directory.Readdirnames(-1)
	directory.Close()
	if err != nil {
		return
	}
	forms := map[string]string{} // the one that open prefers
	for _, name := range names {
		if call, form := archiveCallForm(name); form != "" && (forms[call] == "" || form == ".jsonl" || forms[call] == ".jsonl"+archiveDedupSuffix) {
			forms[call] = form
		}
	}
	folder := &thinkingFolder{root: root, packs: map[uint32]*os.File{}}
	defer folder.close()
	next := make(chan string)
	var readers sync.WaitGroup
	for range min(thinkingReaders, len(calls)) {
		readers.Go(func() {
			for call := range next {
				if !a.thinking.stopping() {
					var thinking *CallThinking
					if form := forms[call]; form != "" {
						thinking = folder.read(call + form)
					}
					a.thinking.put(session, call, thinking)
				}
			}
		})
	}
	for _, call := range calls {
		next <- call
	}
	close(next)
	readers.Wait()
	a.saveThinking(root, session)
}

// thinkingFolder opens the packs that the calls share only once.
type thinkingFolder struct {
	root  *os.Root
	mu    sync.Mutex
	packs map[uint32]*os.File
}

func (f *thinkingFolder) close() {
	for _, pack := range f.packs {
		pack.Close()
	}
}

func (f *thinkingFolder) open(name string) (*os.File, error) {
	file, err := f.root.Open(name)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%s is not a plain file", name)
	}
	return file, nil
}

func (f *thinkingFolder) pack(number uint32) (*os.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pack := f.packs[number]; pack != nil {
		return pack, nil
	}
	pack, err := f.open(archivePackName(number))
	if err == nil {
		f.packs[number] = pack
	}
	return pack, err
}

// read looks only at the end of an archive, where the terminal record of a
// sealed call is.
func (f *thinkingFolder) read(name string) *CallThinking {
	file, err := f.open(name)
	if err != nil {
		return nil
	}
	defer file.Close()
	var source archiveSource = file
	switch {
	case strings.HasSuffix(name, archiveCompressedSuffix):
		if source, err = openCompressedArchive(file); err != nil {
			return nil
		}
	case strings.HasSuffix(name, archiveDedupSuffix):
		archive, err := parseDedupArchive(file)
		if err != nil {
			return nil
		}
		for number := range archive.layout.packs {
			if archive.packs[number], err = f.pack(number); err != nil {
				return nil
			}
		}
		source = archive // its Close would close the shared packs
	}
	info, err := source.Stat()
	if err != nil {
		return nil
	}
	for _, size := range []int64{4 << 10, 64 << 10} {
		start := max(0, info.Size()-size)
		end := make([]byte, info.Size()-start)
		if n, err := source.ReadAt(end, start); n != len(end) || err != nil && err != io.EOF {
			return nil
		}
		if thinking, whole := parseThinkingEnd(end); whole || start == 0 {
			return thinking
		}
	}
	return nil
}

// parseThinkingEnd reports whether the end holds the whole terminal record.
func parseThinkingEnd(end []byte) (thinking *CallThinking, whole bool) {
	lines := bytes.Split(end, []byte("\n"))
	if len(lines[len(lines)-1]) > 0 {
		return nil, true // cut while it was written
	}
	terminal := ""
	for index := len(lines) - 2; index >= 0; index-- {
		var record archiveRecord
		if json.Unmarshal(lines[index], &record) != nil {
			return nil, index > 0
		}
		if index == len(lines)-2 {
			if record.Kind != "seal" {
				return nil, true
			}
			continue
		}
		if record.Kind != "text" || record.Field != "terminal" {
			return nil, true
		}
		terminal = record.Text + terminal
		if record.Offset == 0 {
			var result struct {
				Observed   *bool  `json:"reasoning_observed"`
				DurationMS *int64 `json:"reasoning_duration_ms"`
			}
			switch {
			case json.Unmarshal([]byte(terminal), &result) != nil:
			case result.DurationMS != nil:
				return &CallThinking{Observed: true, DurationMS: result.DurationMS}, true
			case result.Observed != nil && !*result.Observed:
				return &CallThinking{}, true
			}
			return nil, true
		}
	}
	return nil, false
}

// OpenedTurns is how many turns the page asks for when it opens a conversation.
const OpenedTurns = 40

func finishedCalls(snapshot Snapshot) map[string]bool {
	calls := map[string]bool{}
	for _, turn := range snapshot.Turns {
		for _, step := range turn.Steps {
			calls[step.CompletionID] = true
		}
		for _, input := range turn.Steering {
			calls[input.PreviousCompletionID] = true
		}
		for _, recovery := range turn.LoopRecoveries {
			calls[recovery.CallID] = true
		}
		if turn.FallbackSwitch != nil {
			calls[turn.FallbackSwitch.CallID] = true
		}
		calls[turn.CompletionID] = true
	}
	if snapshot.Active != nil {
		delete(calls, snapshot.Active.CompletionID) // still written
	}
	delete(calls, "")
	return calls
}

// learnThinking is closed when what the archive tells about these calls is known.
func (s *Service) learnThinking(session string, calls map[string]bool) <-chan struct{} {
	if len(calls) > 0 {
		s.archive.openThinking(session)
	}
	var unread []string
	for call := range calls {
		if _, known := s.archive.thinking.get(session, call); !known {
			unread = append(unread, call)
		}
	}
	if len(unread) == 0 {
		known := make(chan struct{})
		close(known)
		return known
	}
	return s.archive.thinking.learn(s.archive, session, unread)
}

// Thinking tells which finished calls of a snapshot have a thinking part, so
// that the page can draw it together with the conversation. It waits for no
// archive: a call missing in the answer has to be asked for itself.
func (s *Service) Thinking(snapshot Snapshot) map[string]CallThinking {
	calls := finishedCalls(snapshot)
	s.learnThinking(snapshot.ID, calls)
	found := make(map[string]CallThinking, len(calls))
	for call := range calls {
		if thinking, _ := s.archive.thinking.get(snapshot.ID, call); thinking != nil {
			found[call] = *thinking
		}
	}
	return found
}
