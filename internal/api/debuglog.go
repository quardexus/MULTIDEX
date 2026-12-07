// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"strings"
	"sync"
	"sync/atomic"
)

// The debug log tap mirrors host log output into a bounded in-RAM ring while
// the debug port is open, so the port can serve recent host logs without
// re-reading (and racing the writer on) the on-disk file. It is a plain
// io.Writer added to the host's log fan-out (see cmd/app wiring); when capture
// is off it stores nothing and costs one atomic load per write.

const debugLogRingCapacity = 2000

type debugLogRing struct {
	mu    sync.Mutex
	lines []string
	next  int
	tail  strings.Builder // partial trailing line between writes
}

var (
	debugLogCapturing atomic.Bool
	debugLogBuffer    debugLogRing
)

// debugLogSink is the io.Writer the host adds to its log MultiWriter.
type debugLogSink struct{}

// DebugLogWriter returns the sink to add to the host log fan-out.
func DebugLogWriter() interface{ Write([]byte) (int, error) } { return debugLogSink{} }

func (debugLogSink) Write(p []byte) (int, error) {
	if debugLogCapturing.Load() {
		debugLogBuffer.append(string(p))
	}
	return len(p), nil
}

// SetDebugLogCapture arms or drops host-log capture. Dropping releases the ring.
func SetDebugLogCapture(on bool) {
	debugLogCapturing.Store(on)
	if !on {
		debugLogBuffer.reset()
	}
}

func (r *debugLogRing) append(chunk string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// log.Logger writes one record per Write, but a record may or may not end in
	// a newline; stitch partial lines so a record is one ring entry.
	r.tail.WriteString(chunk)
	buffered := r.tail.String()
	for {
		idx := strings.IndexByte(buffered, '\n')
		if idx < 0 {
			break
		}
		r.pushLocked(buffered[:idx])
		buffered = buffered[idx+1:]
	}
	r.tail.Reset()
	r.tail.WriteString(buffered)
}

func (r *debugLogRing) pushLocked(line string) {
	if len(r.lines) < debugLogRingCapacity {
		r.lines = append(r.lines, line)
		return
	}
	r.lines[r.next] = line
	r.next = (r.next + 1) % debugLogRingCapacity
}

func (r *debugLogRing) reset() {
	r.mu.Lock()
	r.lines = nil
	r.next = 0
	r.tail.Reset()
	r.mu.Unlock()
}

func (r *debugLogRing) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.lines)+1)
	if len(r.lines) == debugLogRingCapacity {
		out = append(out, r.lines[r.next:]...)
		out = append(out, r.lines[:r.next]...)
	} else {
		out = append(out, r.lines...)
	}
	if pending := r.tail.String(); pending != "" {
		out = append(out, pending)
	}
	return out
}

// DebugLogTail returns up to limit recent host log lines. The disk tail carries
// history from before the debug port opened; the in-RAM ring carries the live
// portion after it opened. Merge their longest overlap because normal host log
// fan-out writes each live record to both destinations. This keeps history
// visible without returning every captured line twice.
func DebugLogTail(limit int) []string {
	lines := mergeLogTails(readHostLogTail(debugLogRingCapacity), debugLogBuffer.snapshot())
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

func mergeLogTails(disk, live []string) []string {
	if len(disk) == 0 {
		return append([]string(nil), live...)
	}
	if len(live) == 0 {
		return append([]string(nil), disk...)
	}
	maxOverlap := len(disk)
	if len(live) < maxOverlap {
		maxOverlap = len(live)
	}
	overlap := 0
	for candidate := maxOverlap; candidate > 0; candidate-- {
		matches := true
		for i := 0; i < candidate; i++ {
			if disk[len(disk)-candidate+i] != live[i] {
				matches = false
				break
			}
		}
		if matches {
			overlap = candidate
			break
		}
	}
	out := make([]string, 0, len(disk)+len(live)-overlap)
	out = append(out, disk...)
	out = append(out, live[overlap:]...)
	return out
}

func splitLogLines(data string) []string {
	data = strings.ReplaceAll(data, "\r\n", "\n")
	trimmed := strings.TrimRight(data, "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}
