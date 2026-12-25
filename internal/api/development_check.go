// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	developmentRecordsChecked = 2000
	developmentRecordReaders  = 2
	secretStatusChangedEvent  = "secret_status_changed"
)

// Replaced only by tests.
var (
	readDevelopmentRecord    = securematerial.Read
	developmentCheckPatience = 500 * time.Millisecond
)

// developmentCheck looks for saved MCP requests that cannot be opened here.
// There are thousands of files and the system opens each one, so the state of
// the protected files waits for it only shortly.
type developmentCheck struct {
	mu      sync.Mutex
	opened  map[string]developmentRecordState // readable ones, not opened again until they change
	running chan struct{}                     // closed when the check in progress ends
	report  securematerial.LockedSecrets
}

type developmentRecordState struct {
	size     int64
	modified time.Time
}

// lockedDevelopmentRecords counts the saved MCP development operations whose
// continuation tokens cannot be opened here (bounded). What a longer check
// finds comes with the next answer; secret_status_changed announces it.
func (s *Server) lockedDevelopmentRecords() securematerial.LockedSecrets {
	c := &s.developmentCheck
	for late := time.After(developmentCheckPatience); ; {
		c.mu.Lock()
		done, mine := c.running, c.running == nil
		if mine {
			done = s.startDevelopmentCheckLocked()
		}
		c.mu.Unlock()
		ended := false
		select {
		case <-done:
			ended = true
		case <-late:
		}
		if ended && !mine {
			continue // that one may have begun before what the caller has just changed
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.report
	}
}

func (s *Server) startDevelopmentCheckLocked() chan struct{} {
	c, done, begun := &s.developmentCheck, make(chan struct{}), time.Now()
	c.running = done
	s.maintenance.mu.Lock()
	defer s.maintenance.mu.Unlock()
	if !s.maintenance.spawn(func(ctx context.Context) {
		report := s.checkDevelopmentRecords(ctx)
		c.mu.Lock()
		changed := ctx.Err() == nil && report != c.report
		if changed {
			c.report = report
		}
		c.running = nil
		c.mu.Unlock()
		close(done)
		if changed && time.Since(begun) >= developmentCheckPatience && s.bus != nil {
			s.bus.Publish(secretStatusChangedEvent, map[string]any{})
		}
	}) {
		c.running = nil
		close(done)
	}
	return done
}

func (s *Server) checkDevelopmentRecords(ctx context.Context) securematerial.LockedSecrets {
	report := securematerial.LockedSecrets{Kind: "mcp-development", File: "mcp-development"}
	if s.securityDir == "" {
		return report
	}
	c, records := &s.developmentCheck, map[string]developmentRecordState{}
	_ = filepath.WalkDir(filepath.Join(s.securityDir, "mcp-development"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || len(records) >= developmentRecordsChecked || ctx.Err() != nil {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			records[path] = developmentRecordState{info.Size(), info.ModTime()}
		}
		return nil
	})
	var mu sync.Mutex
	var readers sync.WaitGroup
	next := make(chan string)
	for range developmentRecordReaders {
		readers.Go(func() {
			for path := range next {
				_, err := readDevelopmentRecord(path, mcpDevelopmentRecordLimit)
				mu.Lock()
				if err != nil {
					delete(records, path)
					if !securematerial.IsMissing(err) {
						report.Count(err)
					}
				}
				mu.Unlock()
			}
		})
	}
	mu.Lock()
	unread := make([]string, 0, len(records))
	for path, state := range records {
		if c.opened[path] != state {
			unread = append(unread, path)
		}
	}
	mu.Unlock()
	for _, path := range unread {
		if ctx.Err() != nil {
			break
		}
		next <- path
	}
	close(next)
	readers.Wait()
	if ctx.Err() == nil {
		c.opened = records // one check runs at a time
	}
	return report
}
