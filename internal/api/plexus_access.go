// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"log"
	"net/http"
	"slices"
)

// plexusTitles are the account titles that try Plexus out. For everybody else it is not there.
var plexusTitles = []string{"wave1", "super_admin"}

func plexusTitled(codes []string) bool {
	return slices.ContainsFunc(codes, func(code string) bool { return slices.Contains(plexusTitles, code) })
}

// titleCodes returns the titles of the signed-in account as IAM last told them. known is false while nobody is
// signed in or IAM has not told them yet.
func (m *profileAuthManager) titleCodes() (codes []string, known bool) {
	user := m.signedInUser()
	if user == nil || m.styleCache == nil {
		return nil, false
	}
	appearance, known := m.styleCache.Appearance(m.baseURL, user.ID)
	for _, title := range appearance.Titles {
		codes = append(codes, title.Code)
	}
	return codes, known
}

// titlesChanged is called without locks when the account or its titles may have changed.
func (m *profileAuthManager) titlesChanged() {
	if m.onTitles != nil {
		m.onTitles()
	}
}

// allowed follows the titles while they are known. Without them a contour that already works goes on: an expired
// sign-in or a lost network must not stop it.
func (l *plexusLayer) allowed() bool {
	if codes, known := l.s.profileAuth.titleCodes(); known {
		return plexusTitled(codes)
	}
	choice := l.chooses()
	return choice.Enabled && choice.Allowed
}

// begin starts Plexus once the installed modules are verified.
func (l *plexusLayer) begin() {
	l.reviewMu.Lock()
	l.begun = true
	l.reviewMu.Unlock()
	l.review()
}

// review starts, stops, shows and hides Plexus as the titles of the account say.
func (l *plexusLayer) review() {
	l.reviewMu.Lock()
	defer l.reviewMu.Unlock()
	choice := l.chooses()
	if codes, known := l.s.profileAuth.titleCodes(); known && choice.Enabled && choice.Allowed != plexusTitled(codes) {
		if err := l.choose(func(c *plexusChoice) { c.Allowed = plexusTitled(codes) }); err != nil {
			log.Printf("Plexus: save settings: %v", err)
		}
	}
	if l.begun && (l.running() != nil) != (choice.Enabled && l.allowed()) {
		if err := l.apply(); err != nil {
			log.Printf("Plexus: %v", err)
		}
	}
	l.tell()
}

// tell lets open pages know that Plexus came into sight or left it.
func (l *plexusLayer) tell() {
	if allowed := l.allowed(); l.shown.Swap(allowed) != allowed {
		l.s.bus.Publish("plexus_changed", map[string]string{})
	}
}

// gate answers as if Plexus did not exist while the account may not use it.
func (l *plexusLayer) gate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !l.allowed() {
			jsonErr(w, "not found", http.StatusNotFound)
			return
		}
		next(w, r)
	}
}
