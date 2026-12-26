// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import "os"

// learnEarlierThinking reads what the headings of an earlier version need: it
// kept nothing beside the conversation. Once it is there, this costs nothing.
func (s *Service) learnEarlierThinking(id string) {
	if _, err := os.Lstat(s.archive.thinkingFile(id)); err == nil {
		return
	}
	for before, more := uint64(0), true; more; {
		snapshot, err := s.Get(id, before, 50)
		if err != nil || snapshot.StorageError != "" {
			return
		}
		<-s.learnThinking(id, finishedCalls(snapshot))
		if s.earlier.stopping() {
			return
		}
		before, more = snapshot.NextBefore, snapshot.NextBefore != 0
	}
	s.archive.keepThinking(id, true)
}
