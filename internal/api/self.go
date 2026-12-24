// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// The /api/v1/self namespace: the only admin-grade operations an installed app
// may perform, and only ever on itself. The acting app is taken from its
// identity token (see appscope.go) and never from the request body, so an app
// cannot name a different target no matter what it sends.

package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
)

// callingApp resolves the app behind an /api/v1/self request. The scope check in
// ServeHTTP already rejected invalid tokens, so an empty result here means the
// route was reached some other way and must not be served.
func (s *Server) callingApp(r *http.Request) (string, bool) {
	name := s.credentialAppForRequest(r)
	return name, name != ""
}

func (s *Server) handleSelfIdentity(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	name, ok := s.callingApp(r)
	if !ok {
		jsonErr(w, "app identity is unavailable", http.StatusUnauthorized)
		return
	}
	// Package files and their protected activation receipt change together
	// under moduleOps. In particular, version equality alone cannot detect a
	// same-version replacement between the two reads. Bound the queue wait:
	// a module may request its identity while its installer is observing startup.
	waitCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	_, release, err := s.moduleOps.acquire(waitCtx, name)
	if err != nil {
		jsonErr(w, "app identity is temporarily unavailable during a module operation", http.StatusServiceUnavailable)
		return
	}
	defer release()
	if !s.revalidateAppCredential(r, rawToken, name) {
		jsonErr(w, "app token expired while waiting for identity", http.StatusUnauthorized)
		return
	}
	payload := map[string]interface{}{"name": name}
	if manifest, err := s.readInstalledManifest(name); err == nil {
		payload["version"] = manifest.Version
		payload["display_name"] = manifest.DisplayName
		if digest := s.activeModulePackageDigest(name, manifest.Version); digest != "" {
			payload["package_digest"] = digest
		}
	}
	if versions, err := s.cachedArchivedVersions(name); err == nil {
		payload["versions"] = versions
		if len(versions) > 0 {
			payload["latest_version"] = versions[0]
		}
	}
	if !s.revalidateAppCredential(r, rawToken, name) {
		jsonErr(w, "app token expired while preparing identity", http.StatusUnauthorized)
		return
	}
	jsonOK(w, payload)
}

func (s *Server) handleSelfFrameClose(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	name, ok := s.callingApp(r)
	if !ok {
		jsonErr(w, "app identity is unavailable", http.StatusUnauthorized)
		return
	}
	if s.frameMutationAfterCredentialCheck != nil {
		s.frameMutationAfterCredentialCheck()
	}
	// Revoke first so an already-authenticated ready request either commits
	// before this close and is then cleared, or fails its final token check.
	// The exact session clear cannot erase a replacement minted in between.
	s.revokeFrameToken(rawToken)
	if s.appRegistry != nil {
		s.appRegistry.ClearFrameReadySession(name, frameSessionID(rawToken))
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

// handleSelfRestart stops and starts the calling app. The request is served by
// Multidex, not by the app, so the app's own process dying mid-call does not
// abort the response.
func (s *Server) handleSelfRestart(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	name, ok := s.callingApp(r)
	if !ok {
		jsonErr(w, "app identity is unavailable", http.StatusUnauthorized)
		return
	}
	_, release, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer release()
	if !s.revalidateAppCredential(r, rawToken, name) {
		jsonErr(w, "app token expired while waiting to restart", http.StatusUnauthorized)
		return
	}
	if err := s.dexus.StopModule(name); err != nil &&
		!strings.Contains(err.Error(), "not running") && !strings.Contains(err.Error(), "not found") {
		jsonErr(w, "stop failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.revokeFrameTokens(name)
	if err := s.dexus.StartModule(name); err != nil {
		jsonErr(w, "start failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]interface{}{"name": name, "restarted": true})
}

// handleSelfActivateVersion switches the calling app to one of its own
// archived releases.
func (s *Server) handleSelfActivateVersion(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	name, ok := s.callingApp(r)
	if !ok {
		jsonErr(w, "app identity is unavailable", http.StatusUnauthorized)
		return
	}
	version := r.PathValue("version")
	if !moduleVersionRe.MatchString(version) {
		jsonErr(w, "invalid version", http.StatusBadRequest)
		return
	}
	channel, err := archivedReleaseChannel(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	var admittedLineage moduleLineage
	if s.moduleLineages != nil {
		var exists bool
		admittedLineage, exists = s.moduleLineages.entry(name)
		if !exists || admittedLineage.Tombstoned {
			jsonErr(w, "app has no protected activation receipt", http.StatusConflict)
			return
		}
	}
	_, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()
	if !s.revalidateAppCredential(r, rawToken, name) {
		jsonErr(w, "app token expired while preparing activation", http.StatusUnauthorized)
		return
	}
	if s.moduleLineages != nil {
		current, exists := s.moduleLineages.entry(name)
		if !exists || current.Tombstoned || current.OriginID != admittedLineage.OriginID || current.Revision != admittedLineage.Revision || current.PackageDigest != admittedLineage.PackageDigest || current.AuthorKey != admittedLineage.AuthorKey {
			jsonErr(w, "app changed while preparing activation", http.StatusConflict)
			return
		}
	}
	dexPath, release, cleanup, err := s.copyArchivedRelease(name, version, channel)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	defer cleanup()
	manifest, err := installer.ReadManifestFromDex(dexPath)
	if err != nil || manifest.Name != name || manifest.Version != version {
		jsonErr(w, "archived package identity does not match requested version", http.StatusConflict)
		return
	}
	out, err := s.installDexPackageUnderOperationContext(r.Context(), dexPath, name, moduleInstallExpectation{archivedActivation: true})
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		jsonErr(w, "activate failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.observeVersionActivationStart(r.Context(), &out)
	s.publishInstallUnderOperation(out)
	response := installResponse(out)
	response["release"] = release
	jsonOK(w, response)
}
