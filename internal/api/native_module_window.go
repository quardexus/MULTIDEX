// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/http"
	"regexp"
	"time"
)

var nativeModuleWindowID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// A record is one native lifetime, not an HTTP caller's assertion of ownership.
// Reusing an ID creates a different record, so an already-admitted old request
// still cannot commit after the original window was destroyed.
type nativeModuleWindow struct {
	name, session string
	generation    uint64
	uiBroker      *debugUIBroker
	uiWindowID    string
	uiGeneration  uint64
}

type nativeWindowAdmission struct {
	window     *nativeModuleWindow
	generation uint64
}

// RegisterNativeModuleWindow is called only by the desktop adapter before
// navigating a child. No HTTP route can register a native window.
func (s *Server) RegisterNativeModuleWindow(name, id string) bool {
	if !nativeModuleWindowID.MatchString(id) || !s.NativeModuleWindowAllowed(name) {
		return false
	}
	s.nativeWindowMu.Lock()
	defer s.nativeWindowMu.Unlock()
	if len(s.nativeWindows) >= 16 || s.nativeWindows[id] != nil {
		return false
	}
	if s.nativeWindows == nil {
		s.nativeWindows = make(map[string]*nativeModuleWindow)
	}
	s.nativeWindows[id] = &nativeModuleWindow{name: name}
	return true
}

func (s *Server) nativeModuleWindowAdmission(name, id string) *nativeWindowAdmission {
	s.nativeWindowMu.Lock()
	defer s.nativeWindowMu.Unlock()
	entry := s.nativeWindows[id]
	if entry == nil || entry.name != name {
		return nil
	}
	entry.generation++
	return &nativeWindowAdmission{window: entry, generation: entry.generation}
}

// mintNativeModuleFrame runs only after launch verification, then commits the
// capability and its native owner together. Close and this commit share one
// lock: even a lost HTTP response cannot leave an untracked child credential.
func (s *Server) mintNativeModuleFrame(name, id, binding, origin string, admission *nativeWindowAdmission) (string, bool) {
	s.nativeWindowMu.Lock()
	defer s.nativeWindowMu.Unlock()
	if admission == nil || s.nativeWindows[id] != admission.window || admission.window.name != name || admission.window.generation != admission.generation {
		return "", false
	}
	token, _ := s.mintFrameToken(name, binding, origin, time.Now().Add(frameTokenTTL), false)
	if token != "" {
		if admission.window.session != "" {
			s.CloseNativeModuleFrame(name, admission.window.session)
		}
		admission.window.session = frameSessionID(token)
	}
	return token, true
}

// CloseNativeModuleWindow must run before native destruction is acknowledged.
// It fences requests still verifying a package and revokes a completed mint
// even when the child never received its response or called Track.
func (s *Server) CloseNativeModuleWindow(name, id string) {
	s.nativeWindowMu.Lock()
	defer s.nativeWindowMu.Unlock()
	entry := s.nativeWindows[id]
	if entry == nil || entry.name != name {
		return
	}
	delete(s.nativeWindows, id)
	if entry.uiBroker != nil {
		entry.uiBroker.disconnectWindow(entry.uiWindowID, entry.uiGeneration)
	}
	if entry.session != "" {
		s.CloseNativeModuleFrame(name, entry.session)
	}
}

// registerSSEUIWindow binds the browser connection to one native lifetime.
// Registration and native destruction share the lock so an SSE admitted just
// before close cannot leave a callable target behind. A document reload may
// replace its event identity, but never leaves two targets for the same child.
func (s *Server) registerSSEUIWindow(r *http.Request, broker *debugUIBroker, windowID, nativeID string) (uint64, debugUIWindowView, error) {
	if nativeID != "" {
		if !nativeModuleWindowID.MatchString(nativeID) {
			return 0, debugUIWindowView{}, &debugUIRequestError{Status: http.StatusBadRequest, Message: "invalid native UI window id"}
		}
		if !requestTrustedLocal(r) || requestHostname(r) != "127.0.0.1" || requestScheme(r) != "http" {
			return 0, debugUIWindowView{}, &debugUIRequestError{Status: http.StatusForbidden, Message: "native UI windows require the local desktop shell"}
		}
	}
	s.nativeWindowMu.Lock()
	defer s.nativeWindowMu.Unlock()
	for id, existing := range s.nativeWindows {
		if existing.uiWindowID == windowID && id != nativeID {
			return 0, debugUIWindowView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI window belongs to a different native owner"}
		}
	}
	if nativeID == "" {
		return broker.registerWindow(windowID)
	}
	entry := s.nativeWindows[nativeID]
	if entry == nil {
		return 0, debugUIWindowView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "native UI window is no longer current"}
	}
	replaceID, replaceGeneration := "", uint64(0)
	if entry.uiBroker == broker {
		replaceID, replaceGeneration = entry.uiWindowID, entry.uiGeneration
	}
	generation, view, err := broker.registerModuleWindowReplacing(windowID, entry.name, nativeID, replaceID, replaceGeneration)
	if err != nil {
		return 0, debugUIWindowView{}, err
	}
	if entry.uiBroker != nil && entry.uiBroker != broker {
		entry.uiBroker.disconnectWindow(entry.uiWindowID, entry.uiGeneration)
	}
	entry.uiBroker, entry.uiWindowID, entry.uiGeneration = broker, windowID, generation
	return generation, view, nil
}

// NativeModuleWindowAllowed admits installed modules; the detached shell also
// validates frontend/running status. This process-local desktop-host API is
// never an HTTP endpoint or module capability.
func (s *Server) NativeModuleWindowAllowed(name string) bool {
	if !moduleNameRe.MatchString(name) || s.appRegistry == nil || s.appRegistry.IsVirtual(name) {
		return false
	}
	_, exists := s.appRegistry.Describe(name)
	return exists
}

// CloseNativeModuleFrame revokes only the exact document registered by this
// native window. A delayed close cannot revoke a newer main-window session.
func (s *Server) CloseNativeModuleFrame(name, session string) {
	if s.revokeFrameSession(name, session) && s.appRegistry != nil {
		s.appRegistry.ClearFrameReadySession(name, session)
	}
}
