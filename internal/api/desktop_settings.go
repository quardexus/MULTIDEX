// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

// CloseToTrayEnabled reads the live desktop preference. Native close callbacks
// must not race settings writes or retain a startup-only copy of this value.
func (s *Server) CloseToTrayEnabled() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.CloseToTray
}
