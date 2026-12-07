// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

// A module's frames have one owner unless the user allows several windows.
// Minting a frame then replaces the module's other frames and publishes
// module_frame_taken, and the shell freezes the windows that held them. With
// several windows allowed, every frame keeps its own authenticated session:
// only the single-owner rule is lifted, never the authentication itself.
//
// The choice lives in a file of its own in the security directory, not in
// the protected configuration, which is decoded strictly: a key an older
// build does not know would make it reject every setting after a rollback.
type frameOwnership struct {
	write   sync.Mutex      // serializes saves of the policy file
	loaded  bool            // the fields below are guarded by Server.frameMu
	allowed map[string]bool // modules allowed in several windows
	minted  uint64          // order of the last mint
	retired map[string]map[string]frameRetirement
}

// frameRetirement remembers why the host retired a frame session, so a late
// renewal from that document learns whether another window holds the module.
type frameRetirement struct {
	reason string
	at     time.Time
}

type frameWindowsFile struct {
	MultipleWindows []string `json:"multiple_windows"`
}

const (
	maxFrameWindowsBytes = 64 << 10

	frameSuperseded = "superseded" // another window's frame replaced it
	frameRevision   = "revision"   // the installed module changed under it
	frameOrigin     = "origin"     // another shell origin asked
	frameUnknown    = "unknown"    // the host has no record, e.g. after a restart

	frameRetiredKeep = 24 * time.Hour
	frameRetiredMax  = 64
)

func (s *Server) frameWindowsPath() string {
	if s.securityDir == "" {
		return ""
	}
	return filepath.Join(s.securityDir, "module-windows.json")
}

// A missing, unreadable or invalid file allows no module several windows:
// the single-owner rule is the safe default.
func readFrameWindowsFile(path string) map[string]bool {
	allowed := make(map[string]bool)
	if path == "" {
		return allowed
	}
	raw, err := securematerial.ReadBounded(path, maxFrameWindowsBytes)
	if err != nil {
		return allowed
	}
	var stored frameWindowsFile
	if json.Unmarshal(raw, &stored) != nil {
		return allowed
	}
	for _, name := range stored.MultipleWindows {
		if moduleNameRe.MatchString(name) {
			allowed[name] = true
		}
	}
	return allowed
}

// Called with frameMu held.
func (s *Server) multipleFrameWindowsLocked(name string) bool {
	if !s.frameOwners.loaded {
		s.frameOwners.allowed = readFrameWindowsFile(s.frameWindowsPath())
		s.frameOwners.loaded = true
	}
	return s.frameOwners.allowed[name]
}

func (s *Server) multipleFrameWindows(name string) bool {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	return s.multipleFrameWindowsLocked(name)
}

// nextFrameMintLocked orders mints. Microsecond time keeps the order across a
// host restart, so a window can tell an older frame from a newer one.
func (s *Server) nextFrameMintLocked() uint64 {
	next := uint64(time.Now().UnixMicro())
	if next <= s.frameOwners.minted {
		next = s.frameOwners.minted + 1
	}
	s.frameOwners.minted = next
	return next
}

// Called with frameMu held.
func (s *Server) retireFrameSessionLocked(app, session, reason string, now time.Time) {
	if session == "" {
		return
	}
	if s.frameOwners.retired == nil {
		s.frameOwners.retired = make(map[string]map[string]frameRetirement)
	}
	sessions := s.frameOwners.retired[app]
	if sessions == nil {
		sessions = make(map[string]frameRetirement)
		s.frameOwners.retired[app] = sessions
	}
	oldest := ""
	for other, record := range sessions {
		if now.Sub(record.at) > frameRetiredKeep {
			delete(sessions, other)
		} else if oldest == "" || record.at.Before(sessions[oldest].at) {
			oldest = other
		}
	}
	if len(sessions) >= frameRetiredMax {
		delete(sessions, oldest)
	}
	sessions[session] = frameRetirement{reason: reason, at: now}
}

// Called with frameMu held.
func (s *Server) frameRetirementLocked(app, session string, now time.Time) string {
	record, ok := s.frameOwners.retired[app][session]
	if !ok || now.Sub(record.at) > frameRetiredKeep {
		return ""
	}
	return record.reason
}

// frameOwnedLocked reports whether another window still uses the module's one
// frame: a current credential that is neither expired nor idle. Called with
// frameMu held.
func (s *Server) frameOwnedLocked(app string, now time.Time) bool {
	for _, capability := range s.frameTokens {
		if capability.App == app && capability.Generation == s.frameGenerations[app] &&
			now.Before(capability.Expires) && now.Sub(capability.LastUsed) <= frameTokenIdle {
			return true
		}
	}
	return false
}

// storeFrameWindows persists one module's choice, then applies it in memory.
// A failed save changes nothing.
func (s *Server) storeFrameWindows(name string, allowed bool) error {
	s.frameOwners.write.Lock()
	defer s.frameOwners.write.Unlock()
	s.frameMu.Lock()
	s.multipleFrameWindowsLocked(name)
	names := make([]string, 0, len(s.frameOwners.allowed)+1)
	for other := range s.frameOwners.allowed {
		if other != name {
			names = append(names, other)
		}
	}
	s.frameMu.Unlock()
	if allowed {
		names = append(names, name)
	}
	sort.Strings(names)
	if path := s.frameWindowsPath(); path != "" {
		raw, err := json.Marshal(frameWindowsFile{MultipleWindows: names})
		if err == nil {
			err = securematerial.AtomicWrite(path, raw, maxFrameWindowsBytes)
		}
		if err != nil {
			return err
		}
	}
	s.frameMu.Lock()
	if allowed {
		s.frameOwners.allowed[name] = true
	} else {
		delete(s.frameOwners.allowed, name)
	}
	s.frameMu.Unlock()
	return nil
}

// forgetFrameWindows drops an uninstalled module's choice, so a later module
// under the same name starts with the single-owner rule.
func (s *Server) forgetFrameWindows(name string) error {
	if !s.multipleFrameWindows(name) {
		return nil
	}
	return s.storeFrameWindows(name, false)
}

func (s *Server) frameMinted(token string) uint64 {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	return s.frameTokens[token].Minted
}

func (s *Server) setMultipleFrameWindows(name string, allowed bool) error {
	if err := s.storeFrameWindows(name, allowed); err != nil {
		return err
	}
	if !allowed {
		s.retireExtraFrames(name)
	}
	return nil
}

// retireExtraFrames restores the single-owner rule for a module that may no
// longer run in several windows: the frame minted last keeps control and the
// others are retired the same way a newer window would retire them.
func (s *Server) retireExtraFrames(name string) {
	now := time.Now()
	s.frameMu.Lock()
	kept := ""
	var newest frameCapability
	for token, capability := range s.frameTokens {
		if capability.App == name && capability.Generation == s.frameGenerations[name] &&
			(kept == "" || capability.Minted > newest.Minted) {
			kept, newest = token, capability
		}
	}
	var retired []string
	for token, capability := range s.frameTokens {
		if capability.App != name || token == kept {
			continue
		}
		s.clearFrameReadyLocked(token, capability)
		s.retireFrameSessionLocked(name, frameSessionID(token), frameSuperseded, now)
		delete(s.frameTokens, token)
		retired = append(retired, frameSessionID(token))
	}
	s.frameMu.Unlock()
	for _, session := range retired {
		s.releaseFrameInboxClaims(name, session)
	}
	if kept != "" && len(retired) > 0 {
		s.publishFrameTaken(name, frameSessionID(kept), newest.Minted)
	}
}

// publishFrameTaken tells every shell window which frame session owns the
// module now. minted orders mints, so a window ignores a late event about a
// frame older than its own.
func (s *Server) publishFrameTaken(name, session string, minted uint64) {
	if s.bus == nil || session == "" {
		return
	}
	s.bus.Publish("module_frame_taken", map[string]interface{}{"name": name, "session": session, "minted": minted})
}

func (s *Server) releaseFrameInboxClaims(app, session string) {
	if s.appBus != nil && session != "" {
		s.appBus.Inbox().Release(app, session)
	}
}

// frameSessionLive reports whether one frame session still holds a current
// credential of the app that is neither expired nor idle.
func (s *Server) frameSessionLive(app, session string) bool {
	now := time.Now()
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	for token, capability := range s.frameTokens {
		if capability.App == app && capability.Generation == s.frameGenerations[app] && frameSessionID(token) == session {
			return now.Before(capability.Expires) && now.Sub(capability.LastUsed) <= frameTokenIdle
		}
	}
	return false
}

func (s *Server) frameModuleInstalled(name string) bool {
	if !moduleNameRe.MatchString(name) {
		return false
	}
	info, err := os.Stat(filepath.Join(s.installedAppsDir(), name))
	return err == nil && info.IsDir()
}

func (s *Server) handleGetModuleWindows(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.frameModuleInstalled(name) {
		jsonErr(w, "module not found", http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]interface{}{"name": name, "allow_multiple": s.multipleFrameWindows(name)})
}

func (s *Server) handlePutModuleWindows(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.frameModuleInstalled(name) {
		jsonErr(w, "module not found", http.StatusNotFound)
		return
	}
	var body struct {
		AllowMultiple *bool `json:"allow_multiple"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || body.AllowMultiple == nil {
		jsonErr(w, "allow_multiple must be true or false", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		jsonErr(w, "the window policy must be one JSON object", http.StatusBadRequest)
		return
	}
	if err := s.setMultipleFrameWindows(name, *body.AllowMultiple); err != nil {
		jsonErr(w, "save window policy: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]interface{}{"name": name, "allow_multiple": *body.AllowMultiple})
}
