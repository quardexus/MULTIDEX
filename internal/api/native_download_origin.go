// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/url"
	"strconv"
	"strings"
)

// The URI is the download resource, not an authenticated initiating frame.
// Blob exports expose their own origin; other schemes remain unattributed.
func (s *Server) nativeDownloadModule(uri string) (string, string) {
	if !strings.HasPrefix(uri, "blob:") || len(uri) > 4096 || s.appRegistry == nil {
		return "", ""
	}
	value, err := url.Parse(strings.TrimPrefix(uri, "blob:"))
	if err != nil || value.Scheme != "http" || value.User != nil || value.Host == "" {
		return "", ""
	}
	origin := value.Scheme + "://" + value.Host
	if len(origin) > 512 {
		return "", ""
	}
	for _, name := range s.appRegistry.Names() {
		if s.IsInstalledModuleOrigin(name, origin) {
			return name, origin
		}
	}
	return "", ""
}

// IsInstalledModuleOrigin serves the desktop host's native click binding, not
// an HTTP endpoint. The child cannot supply an arbitrary URL or borrow another
// app's lineage: the comparison uses the same registry and origin builder as
// its installed iframe.
func (s *Server) IsInstalledModuleOrigin(app, origin string) bool {
	if !moduleNameRe.MatchString(app) || s.appRegistry == nil || s.appRegistry.IsVirtual(app) {
		return false
	}
	if _, exists := s.appRegistry.Describe(app); !exists {
		return false
	}
	host := s.moduleHostForApp(app)
	if host == "" {
		return false
	}
	s.mu.Lock()
	port := 0
	if s.cfg != nil {
		port = s.cfg.Port
	}
	s.mu.Unlock()
	if port < 1 || port > 65535 {
		return false
	}
	want := "http://" + host
	if port != 80 {
		want += ":" + strconv.Itoa(port)
	}
	return origin == want
}
