// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import "errors"

// ErrSelfImprovementNeedsMemory refuses changing self-improvement while Smart
// Memory is off: the control is inactive then.
var ErrSelfImprovementNeedsMemory = errors.New("self-improvement requires Smart Memory")

// SelfImprovement reports the effective setting: the saved choice, in effect
// only while Smart Memory is on. Observing it never creates a document.
func (s *Store) SelfImprovement() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	return settings.SmartMemoryEnabled && settings.SelfImprovement, err
}

// SetSelfImprovement saves the choice. While Smart Memory is off the choice
// is kept as it was and cannot be changed.
func (s *Store) SetSelfImprovement(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return err
	}
	if !settings.SmartMemoryEnabled {
		return ErrSelfImprovementNeedsMemory
	}
	settings.SelfImprovement = enabled
	return s.save(settings)
}
