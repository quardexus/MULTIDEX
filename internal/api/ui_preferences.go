// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"

	"github.com/quardexus/multidex/internal/securematerial"
)

// The shell's theme and language used to live only in the browser's
// localStorage, which is scoped to the origin: another loopback port or a new
// WebView profile after a restart dropped them. The host keeps them in a file
// of their own rather than in the protected configuration, because that file
// is decoded strictly and a key an older build does not know makes it reject
// every setting after a rollback.
type uiPreferences struct {
	Theme string `json:"ui_theme,omitempty"`
	Lang  string `json:"ui_lang,omitempty"`
	// HideLANDisclaimer is set once the user turned "Only localhost" off and
	// ticked "Don't show again" in the warning dialog: later turn-offs only show
	// the alert. Absent (every file written before it existed) means "ask".
	// Every window and client of the installation reads the same answer.
	HideLANDisclaimer bool `json:"ui_hide_lan_disclaimer,omitempty"`
}

const maxUIPreferencesBytes = 4 << 10

// validUITheme mirrors the shell theme allowlist (js/theme.js THEMES).
func validUITheme(value string) bool {
	switch value {
	case "quardex", "dark", "light":
		return true
	}
	return false
}

// validUILang accepts the language catalogue's code shape; the client falls
// back to its default when a stored code is absent from languages.json.
func validUILang(value string) bool {
	return len(value) == 2 && value[0] >= 'a' && value[0] <= 'z' && value[1] >= 'a' && value[1] <= 'z'
}

func (s *Server) uiPreferencesPath() string {
	return filepath.Join(s.securityDir, "ui-preferences.json")
}

// readUIPreferencesLocked treats a missing, unreadable or invalid file as "not
// chosen yet": appearance must never keep the application from starting.
func (s *Server) readUIPreferencesLocked() uiPreferences {
	var value uiPreferences
	raw, err := securematerial.ReadBounded(s.uiPreferencesPath(), maxUIPreferencesBytes)
	if err != nil || json.Unmarshal(raw, &value) != nil {
		return uiPreferences{}
	}
	if !validUITheme(value.Theme) {
		value.Theme = ""
	}
	if !validUILang(value.Lang) {
		value.Lang = ""
	}
	return value
}

func (s *Server) handleGetUIPreferences(w http.ResponseWriter, _ *http.Request) {
	s.uiPreferencesMu.Lock()
	value := s.readUIPreferencesLocked()
	s.uiPreferencesMu.Unlock()
	jsonOK(w, value)
}

func (s *Server) handlePutUIPreferences(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUIPreferencesBytes)).Decode(&body); err != nil {
		jsonErr(w, "invalid preferences", http.StatusBadRequest)
		return
	}
	s.uiPreferencesMu.Lock()
	defer s.uiPreferencesMu.Unlock()
	next := s.readUIPreferencesLocked()
	for key, raw := range body {
		if key == "ui_hide_lan_disclaimer" {
			var hide *bool
			if json.Unmarshal(raw, &hide) != nil || hide == nil {
				jsonErr(w, key+" must be true or false", http.StatusBadRequest)
				return
			}
			next.HideLANDisclaimer = *hide
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			jsonErr(w, key+" must be a string", http.StatusBadRequest)
			return
		}
		switch {
		case key == "ui_theme" && validUITheme(value):
			next.Theme = value
		case key == "ui_lang" && validUILang(value):
			next.Lang = value
		case key == "ui_theme":
			jsonErr(w, "ui_theme must be one of quardex, dark, light", http.StatusBadRequest)
			return
		case key == "ui_lang":
			jsonErr(w, "ui_lang must be a two-letter lowercase language code", http.StatusBadRequest)
			return
		default:
			jsonErr(w, "unknown preference "+key, http.StatusBadRequest)
			return
		}
	}
	raw, err := json.Marshal(next)
	if err == nil {
		err = securematerial.AtomicWrite(s.uiPreferencesPath(), raw, maxUIPreferencesBytes)
	}
	if err != nil {
		jsonErr(w, "save preferences: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, next)
}
