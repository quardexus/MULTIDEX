// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

// ResultReviewEnabled is an independent opt-in. Missing old settings remain
// disabled; observing the default never creates a preferences document.
func (s *Store) ResultReviewEnabled() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	return settings.ResultReviewEnabled, err
}
func (s *Store) SetResultReviewEnabled(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return err
	}
	settings.ResultReviewEnabled = enabled
	return s.save(settings)
}
