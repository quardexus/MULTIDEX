// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/quardexus/agentkit"
)

func (s *Service) nativeRegistryDir(kind string) string {
	return filepath.Join(s.store.root, "native-imports", kind)
}

// Called with nativeImports.mu. A damaged claim hides only its own session. A
// damaged source is forgotten: the next listing writes it again.
func (s *Service) loadNativeRegistryLocked() error {
	runtime := s.nativeImports
	if runtime.loaded {
		return runtime.err
	}
	runtime.loaded = true
	for _, kind := range []string{"sources", "claims"} {
		entries, err := os.ReadDir(s.nativeRegistryDir(kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			runtime.err = err
			break
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(s.nativeRegistryDir(kind), entry.Name())
			if kind == "sources" {
				var record nativeSourceRecord
				err = readJSON(path, &record)
				if err == nil && (record.Version != "1.0" || !validAgentOwner(record.Owner) || !validNativeSourceRef(record.Descriptor.Ref) || !nativeImportedProvider(record.Provider) ||
					record.ID != nativeSourceID(record.Owner, record.Provider, record.Descriptor.Ref) || entry.Name() != record.ID+".json") {
					err = fmt.Errorf("invalid native source registry record")
				}
				if err != nil {
					log.Printf("A saved external session source is skipped: %s: %v", entry.Name(), err)
					err = nil
					continue
				}
				runtime.sources[record.ID] = record
			} else {
				var claim nativeSourceClaim
				err = readJSON(path, &claim)
				if err == nil && (claim.Version != "1.0" || !validAgentOwner(claim.Owner) || !validNativeSourceRef(claim.Ref) ||
					entry.Name() != nativeRefKey(claim.Ref)+".json" || claim.SessionID != "" && !sessionName.MatchString(claim.SessionID) ||
					claim.RequestID != "" && (!legacyIDPattern.MatchString(claim.RequestID) || !editTargetDigest.MatchString(claim.RequestHash))) {
					err = fmt.Errorf("invalid native ownership record")
				}
				if err != nil {
					log.Printf("The owner of an external session is unknown, it stays hidden: %s: %v", entry.Name(), err)
					err, claim = nil, nativeSourceClaim{Version: "1.0", Owner: unprovenOwner}
				}
				runtime.claims[strings.TrimSuffix(entry.Name(), ".json")] = claim
			}
		}
	}
	return runtime.err
}

func nativeSourceID(owner AgentOwner, provider string, ref agentkit.NativeSessionRef) string {
	return "source-" + sha256Hex([]byte(owner.Kind+"\n"+owner.ID+"\n"+provider+"\n"+nativeRefKey(ref)))
}

func (s *Service) saveNativeRegistry(kind, name string, value any) error {
	dir := s.nativeRegistryDir(kind)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return s.store.commit(filepath.Join(dir, name+".json"), value)
}

// Older current and retired bindings already own their data. Include deleted
// session metadata until purge has captured its content-free durable claims.
// The old format had no profile ID, so matching its family/UUID conservatively
// reserves that UUID across profiles instead of exposing another owner.
func (s *Service) legacyNativeClaim(ref agentkit.NativeSessionRef) (nativeSourceClaim, bool, error) {
	claims, err := s.legacyNativeClaims(ref.Kind)
	if err != nil {
		return nativeSourceClaim{}, false, err
	}
	return resolveLegacyNativeClaim(ref, claims)
}

// unprovenOwner holds the external sessions of a chat without readable metadata.
// It is equal to no real owner, so they are neither listed nor connected.
var unprovenOwner = AgentOwner{Kind: "unproven"}

var nativeIDInText = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// namedNativeClaims reserves every session that a chat's record names, even a
// damaged one.
func (s *Service) namedNativeClaims(id string, kind agentkit.Kind, owner AgentOwner) []nativeSourceClaim {
	path, err := s.store.nativeBindingPath(id, string(kind))
	if err != nil {
		return nil
	}
	raw, err := readJSONBytes(path)
	if err != nil {
		return nil
	}
	var claims []nativeSourceClaim
	for _, native := range nativeIDInText.FindAllString(string(raw), -1) {
		claims = append(claims, nativeSourceClaim{Version: "1.0", Ref: agentkit.NativeSessionRef{Kind: kind, ID: native}, Owner: owner, SessionID: id})
	}
	return claims
}

func (s *Service) legacyNativeClaims(kind agentkit.Kind) (map[string][]nativeSourceClaim, error) {
	metadata, err := s.store.scan()
	if err != nil {
		return nil, err
	}
	claims := map[string][]nativeSourceClaim{}
	deletions, err := s.store.sessionDeletionRecords()
	if err != nil {
		return nil, err
	}
	purging := map[string]bool{}
	for _, deletion := range deletions {
		if deletion.Purge != nil {
			for _, id := range deletion.Sessions {
				purging[id] = true
			}
		}
		for _, claim := range deletion.NativeClaims {
			if claim.Ref.Kind == kind {
				claims[claim.Ref.ID] = append(claims[claim.Ref.ID], claim)
			}
		}
	}
	reserve := func(id string, owner AgentOwner) {
		for _, claim := range s.namedNativeClaims(id, kind, owner) {
			claims[claim.Ref.ID] = append(claims[claim.Ref.ID], claim)
		}
	}
	for _, meta := range metadata {
		if purging[meta.ID] {
			continue
		} // ownership is preserved in the durable deletion record
		// scan keeps unreadable directories visible with an ID-only placeholder.
		// Such a placeholder cannot prove the original owner; treating its nil
		// Owner as a legacy main session would expose an app's native archive.
		if !validSessionMeta(meta) {
			log.Printf("Conversation %s cannot be read; its external sessions stay hidden", meta.ID)
			reserve(meta.ID, unprovenOwner)
			continue
		}
		if meta.Internal != nil {
			continue
		}
		if meta.Native != nil {
			ref := meta.Native.Descriptor.Ref
			if ref.Kind == kind {
				claims[ref.ID] = append(claims[ref.ID], nativeSourceClaim{Version: "1.0", Ref: ref, Owner: metaAgentOwner(meta), SessionID: meta.ID})
			}
		} else {
			// The ordinary loader treats corrupt and absent bindings alike so a
			// new conversation can bootstrap. Ownership cannot use that fallback.
			path, err := s.store.nativeBindingPath(meta.ID, string(kind))
			var binding nativeBinding
			if err == nil {
				err = readJSON(path, &binding)
			}
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !validNativeBinding(binding, string(kind)) {
				log.Printf("Conversation %s has a damaged record of its %s session", meta.ID, kind)
				reserve(meta.ID, metaAgentOwner(meta))
				continue
			}
			ids := []string{binding.NativeID}
			for _, retired := range binding.Retired {
				ids = append(ids, retired.NativeID)
			}
			for _, id := range ids {
				if id != "" {
					claims[id] = append(claims[id], nativeSourceClaim{Version: "1.0", Ref: agentkit.NativeSessionRef{Kind: kind, ID: id}, Owner: metaAgentOwner(meta), SessionID: meta.ID})
				}
			}
		}
	}
	return claims, nil
}

// Caller holds nativeImports.mu after loading the registry. Claims reserve an
// owner-wide request identity even before publishPrepared creates metadata.
func (s *Service) nativeImportRequestClaimLocked(owner AgentOwner, requestID, hash string) error {
	for _, claim := range s.nativeImports.claims {
		if claim.Owner == owner && claim.RequestID == requestID && claim.RequestHash != hash {
			return &Error{Code: "conflict", Detail: "import request_id already belongs to different input"}
		}
	}
	return nil
}

func resolveLegacyNativeClaim(ref agentkit.NativeSessionRef, claims map[string][]nativeSourceClaim) (nativeSourceClaim, bool, error) {
	var found nativeSourceClaim
	matched := false
	for _, candidate := range claims[ref.ID] {
		if candidate.Ref.ProfileID != "" && candidate.Ref.ProfileID != ref.ProfileID {
			continue
		}
		if matched && (found.Owner != candidate.Owner || found.SessionID != candidate.SessionID) {
			return nativeSourceClaim{}, false, &Error{Code: "conflict", Detail: "native session has ambiguous existing ownership"}
		}
		found, matched = candidate, true
	}
	if matched {
		found.Ref = ref
	}
	return found, matched, nil
}

func (s *Service) nativeClaimLocked(ref agentkit.NativeSessionRef) (nativeSourceClaim, bool, error) {
	if claim, ok := s.nativeImports.claims[nativeRefKey(ref)]; ok {
		return claim, true, nil
	}
	return s.legacyNativeClaim(ref)
}

func nativeSourceView(record nativeSourceRecord, claim nativeSourceClaim) NativeSourceView {
	return NativeSourceView{NeedsCwd: record.Descriptor.Cwd == "", SourceRef: record.ID, Provider: record.Provider, Title: record.Descriptor.Title,
		Model: record.Descriptor.Model, UpdatedAt: record.Descriptor.UpdatedAt, SessionID: claim.SessionID, Capabilities: record.Descriptor.Capabilities}
}

// DiscoverNativeSessions exposes global metadata only to the host. App callers
// use their assigned source list, never the provider's global session catalogue.
func (s *Service) DiscoverNativeSessions(ctx context.Context, owner AgentOwner, provider, cursor string, limit int) (NativeSourcesPage, error) {
	if owner != MainAgentOwner() {
		return NativeSourcesPage{}, &Error{Code: "not_found", Detail: "native session catalogue not found"}
	}
	if !nativeArchiveSupportedProvider(provider) || s.deps.NativeArchives == nil {
		return NativeSourcesPage{}, &Error{Code: "capability_unsupported", Detail: "provider does not expose a native session archive"}
	}
	archive, err := s.deps.NativeArchives(ctx, provider)
	if err != nil {
		return NativeSourcesPage{}, nativeArchiveError(err)
	}
	page, err := archive.ListSessions(ctx, agentkit.NativeSessionListOptions{Cursor: cursor, Limit: limit})
	if err != nil {
		return NativeSourcesPage{}, nativeArchiveError(err)
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() || ctx.Err() != nil {
		return NativeSourcesPage{}, context.Canceled
	}
	s.nativeImports.mu.Lock()
	defer s.nativeImports.mu.Unlock()
	if err := s.loadNativeRegistryLocked(); err != nil {
		return NativeSourcesPage{}, &Error{Code: "storage", Detail: "native ownership registry is unavailable"}
	}
	result := NativeSourcesPage{Version: "1.0", Sources: []NativeSourceView{}, NextCursor: page.NextCursor}
	legacy, err := s.legacyNativeClaims(agentkit.CanonicalNativeKind(agentkit.Kind(strings.TrimPrefix(provider, "cli:"))))
	if err != nil {
		return NativeSourcesPage{}, &Error{Code: "storage", Detail: "existing native ownership is unavailable"}
	}
	for _, descriptor := range page.Sessions {
		if !validNativeSourceRef(descriptor.Ref) {
			continue
		}
		claim, owned := s.nativeImports.claims[nativeRefKey(descriptor.Ref)]
		var err error
		if !owned {
			claim, owned, err = resolveLegacyNativeClaim(descriptor.Ref, legacy)
		}
		if err != nil || owned && claim.Owner != owner {
			continue // Do not leak titles/IDs from another owner's retained copy.
		}
		if !owned && s.nativeRoot != "" {
			rel, err := filepath.Rel(s.nativeRoot, descriptor.Cwd)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue // Host-created source whose original owner cannot be proven.
			}
		}
		if claim.SessionID != "" && s.sessionDeleted(claim.SessionID) {
			claim.SessionID = "" // Reservation survives deletion; stale links do not.
		}
		record := nativeSourceRecord{Version: "1.0", Owner: owner, Provider: provider, Descriptor: descriptor}
		record.ID = nativeSourceID(owner, provider, descriptor.Ref)
		previous, known := s.nativeImports.sources[record.ID]
		if known && record.Descriptor.Cwd == "" {
			record.Descriptor.Cwd = previous.Descriptor.Cwd
		}
		if !known || !reflect.DeepEqual(previous, record) {
			if err := s.saveNativeRegistry("sources", record.ID, record); err != nil {
				return NativeSourcesPage{}, &Error{Code: "storage", Detail: "persist native source reference: " + err.Error()}
			}
			s.nativeImports.sources[record.ID] = record
		}
		result.Sources = append(result.Sources, nativeSourceView(record, claim))
	}
	return result, nil
}

// AssignNativeSource is a host operation selecting an external source for an
// existing app owner. The app cannot choose a different owner in an import.
func (s *Service) AssignNativeSource(ctx context.Context, sourceID string, owner AgentOwner) (NativeSourceView, error) {
	return s.AssignNativeSourceWorkspace(ctx, sourceID, owner, "")
}

// AssignNativeSourceWorkspace allows the trusted host to supply a workspace
// when a metadata-only provider catalog cannot report it.
func (s *Service) AssignNativeSourceWorkspace(ctx context.Context, sourceID string, owner AgentOwner, cwd string) (NativeSourceView, error) {
	if owner.Kind != "app" || !validAgentOwner(owner) || ctx.Err() != nil {
		return NativeSourceView{}, &Error{Code: "invalid", Detail: "a valid application owner is required"}
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return NativeSourceView{}, context.Canceled
	}
	s.nativeImports.mu.Lock()
	defer s.nativeImports.mu.Unlock()
	if err := s.loadNativeRegistryLocked(); err != nil {
		return NativeSourceView{}, &Error{Code: "storage", Detail: "native ownership registry is unavailable"}
	}
	source, ok := s.nativeImports.sources[sourceID]
	if !ok || source.Owner != MainAgentOwner() {
		return NativeSourceView{}, &Error{Code: "not_found", Detail: "native source not found"}
	}
	if !nativeArchiveSupportedProvider(source.Provider) {
		return NativeSourceView{}, &Error{Code: "capability_unsupported", Detail: "this provider is no longer supported for native connections"}
	}
	assignedID := nativeSourceID(owner, source.Provider, source.Descriptor.Ref)
	if previous, exists := s.nativeImports.sources[assignedID]; exists && previous.Descriptor.Cwd != "" {
		if err := fillNativeWorkspace(&source.Descriptor, previous.Descriptor.Cwd); err != nil {
			return NativeSourceView{}, err
		}
	}
	if cwd != "" {
		if err := fillNativeWorkspace(&source.Descriptor, cwd); err != nil {
			return NativeSourceView{}, err
		}
	}
	claim, owned, err := s.nativeClaimLocked(source.Descriptor.Ref)
	if owned && claim.Owner == MainAgentOwner() && claim.SessionID == "" {
		owned = false // given back by an application that is gone
	}
	if err != nil || owned && claim.Owner != owner {
		return NativeSourceView{}, &Error{Code: "conflict", Detail: "native source already belongs to a conversation owner"}
	}
	if !owned {
		claim = nativeSourceClaim{Version: "1.0", Ref: source.Descriptor.Ref, Owner: owner}
		if err := s.saveNativeRegistry("claims", nativeRefKey(claim.Ref), claim); err != nil {
			return NativeSourceView{}, &Error{Code: "storage", Detail: err.Error()}
		}
		s.nativeImports.claims[nativeRefKey(claim.Ref)] = claim
	}
	source.Owner, source.ID = owner, nativeSourceID(owner, source.Provider, source.Descriptor.Ref)
	if err := s.saveNativeRegistry("sources", source.ID, source); err != nil {
		return NativeSourceView{}, &Error{Code: "storage", Detail: err.Error()}
	}
	s.nativeImports.sources[source.ID] = source
	return nativeSourceView(source, claim), nil
}

// ReleaseNativeSources gives the external conversations of an application that is
// removed with its data back to the user.
func (s *Service) ReleaseNativeSources(owner AgentOwner) error {
	if owner.Kind != "app" || !validAgentOwner(owner) {
		return nil
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return context.Canceled
	}
	s.nativeImports.mu.Lock()
	defer s.nativeImports.mu.Unlock()
	if err := s.loadNativeRegistryLocked(); err != nil {
		return &Error{Code: "storage", Detail: "native ownership registry is unavailable"}
	}
	for key, claim := range s.nativeImports.claims {
		if claim.Owner != owner || claim.SessionID != "" && !s.sessionDeleted(claim.SessionID) {
			continue
		}
		// Not removed: the record of the deleted chat still names the old owner.
		free := nativeSourceClaim{Version: "1.0", Ref: claim.Ref, Owner: MainAgentOwner()}
		if err := s.saveNativeRegistry("claims", key, free); err != nil {
			return &Error{Code: "storage", Detail: err.Error()}
		}
		s.nativeImports.claims[key] = free
	}
	for id, source := range s.nativeImports.sources {
		if source.Owner != owner {
			continue
		}
		if err := os.Remove(filepath.Join(s.nativeRegistryDir("sources"), id+".json")); err != nil && !os.IsNotExist(err) {
			return &Error{Code: "storage", Detail: err.Error()}
		}
		delete(s.nativeImports.sources, id)
	}
	return nil
}

func (s *Service) AssignedNativeSources(owner AgentOwner, cursor string, limit int) (NativeSourcesPage, error) {
	if !validAgentOwner(owner) {
		return NativeSourcesPage{}, &Error{Code: "not_found", Detail: "native sources not found"}
	}
	s.nativeImports.mu.Lock()
	defer s.nativeImports.mu.Unlock()
	if err := s.loadNativeRegistryLocked(); err != nil {
		return NativeSourcesPage{}, &Error{Code: "storage", Detail: "native ownership registry is unavailable"}
	}
	page := NativeSourcesPage{Version: "1.0", Sources: []NativeSourceView{}}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return page, &Error{Code: "invalid", Detail: "native source limit must be 1..200"}
	}
	for _, source := range s.nativeImports.sources {
		if source.Owner != owner || !nativeArchiveSupportedProvider(source.Provider) {
			continue
		}
		claim, owned := s.nativeImports.claims[nativeRefKey(source.Descriptor.Ref)]
		if owned && claim.Owner != owner || owner.Kind == "app" && !owned {
			continue
		}
		if claim.SessionID != "" && s.sessionDeleted(claim.SessionID) {
			claim.SessionID = ""
		}
		page.Sources = append(page.Sources, nativeSourceView(source, claim))
	}
	sort.Slice(page.Sources, func(i, j int) bool { return page.Sources[i].SourceRef < page.Sources[j].SourceRef })
	encoded, _ := json.Marshal(page.Sources)
	position := nativePageCursor{Session: owner.Kind + ":" + owner.ID, Snapshot: sha256Hex(encoded)}
	if cursor != "" {
		var parsed nativePageCursor
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &parsed) != nil || parsed.Session != position.Session || parsed.Snapshot != position.Snapshot || parsed.Page < 0 || parsed.Page > len(page.Sources) {
			return NativeSourcesPage{}, &Error{Code: "invalid", Detail: "invalid or changed native source cursor"}
		}
		position = parsed
	}
	total := len(page.Sources)
	end := min(position.Page+limit, total)
	page.Sources = page.Sources[position.Page:end]
	if end < total {
		position.Page = end
		page.NextCursor = encodeNativePageCursor(position)
	}
	return page, nil
}

func nativeArchiveError(err error) error {
	code := "unavailable"
	switch {
	case errors.Is(err, agentkit.ErrNativeSessionNotFound), errors.Is(err, os.ErrNotExist):
		code = "not_found"
	case errors.Is(err, agentkit.ErrNativeHistoryChanged):
		code = "conflict"
	case errors.Is(err, agentkit.ErrInvalidHistoryCursor):
		code = "invalid"
	case errors.Is(err, agentkit.ErrNotSupported):
		code = "capability_unsupported"
	}
	return &Error{Code: code, Detail: "native session archive: " + err.Error()}
}
