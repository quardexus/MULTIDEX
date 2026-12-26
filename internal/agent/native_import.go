// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/agentkit"
)

func (s *Service) nativeImportDir(id string) string {
	return filepath.Join(s.store.root, id, "native-history")
}

// Only completed archives from older releases are retained. No external
// transcript is read or copied, and archive state never gates continuation.
func (s *Service) restoreNativeImport(conv *conversation) {
	if conv.meta.Native == nil {
		return
	}
	var record nativeImportRecord
	if readJSON(filepath.Join(s.nativeImportDir(conv.meta.ID), "import.json"), &record) != nil ||
		record.Version != "1.0" || record.SessionID != conv.meta.ID || record.Status.ID != conv.meta.Native.ID ||
		record.Status.Provider != conv.meta.Native.Provider || record.Pages < 0 || record.Status.ImportedItems < 0 {
		return
	}
	switch record.Status.State {
	case "ready":
		if record.Snapshot.ID == "" || record.Status.SnapshotID != record.Snapshot.ID || record.Next != "" {
			return
		}
	case "reading", "failed", "cancelled":
		// Keep only the old admission evidence: these states never permitted
		// a turn, so a missing first binding may be initialized on first send.
	default:
		return
	}
	conv.nativeImport = &record
}

func (s *Service) ImportNativeSession(ctx context.Context, owner AgentOwner, input NativeImportRequest) (InstanceView, error) {
	return s.ImportNativeSessionAuthorized(ctx, owner, input, nil)
}

// allowed is checked again at admission after provider metadata I/O, so a
// revoked application credential cannot publish a new import or ownership.
func (s *Service) ImportNativeSessionAuthorized(ctx context.Context, owner AgentOwner, input NativeImportRequest, allowed func() bool) (InstanceView, error) {
	id, replayed, err := s.importNativeSession(ctx, owner, input, allowed)
	if err != nil {
		return InstanceView{}, err
	}
	// Get may recover unloaded history. Do not recursively acquire its lifetime
	// gate while a concurrent Close or deletion is waiting for our admission.
	snapshot, err := s.Get(id, 0, 20)
	return InstanceView{Snapshot: snapshot, Replayed: replayed}, err
}

func (s *Service) importNativeSession(ctx context.Context, owner AgentOwner, input NativeImportRequest, allowed func() bool) (string, bool, error) {
	if !validAgentOwner(owner) || !legacyIDPattern.MatchString(input.RequestID) || !strings.HasPrefix(input.SourceRef, "source-") ||
		!legacyIDPattern.MatchString(input.SourceRef) || input.Key != "" && !legacyIDPattern.MatchString(input.Key) {
		return "", false, &Error{Code: "invalid", Detail: "native import requires request_id, source_ref and an optional stable key"}
	}
	if s.deps.NativeArchives == nil || !s.nativeEnabled() {
		return "", false, &Error{Code: "capability_unsupported", Detail: "native session imports are unavailable"}
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	s.nativeImports.mu.Lock()
	registryErr := s.loadNativeRegistryLocked()
	source, exists := s.nativeImports.sources[input.SourceRef]
	s.nativeImports.mu.Unlock()
	if registryErr != nil {
		return "", false, &Error{Code: "storage", Detail: "native ownership registry is unavailable"}
	}
	if !exists || source.Owner != owner {
		return "", false, &Error{Code: "not_found", Detail: "native source not found"}
	}
	if !nativeArchiveSupportedProvider(source.Provider) {
		return "", false, &Error{Code: "capability_unsupported", Detail: "this provider is no longer supported for native connections; existing local history remains available"}
	}
	requestHash := nativeImportHash(input)
	done := func() (string, bool, error) {
		// A claim is durable before session metadata is published. Its request ID
		// already belongs to this input, even if a crash left no visible session.
		s.nativeImports.mu.Lock()
		claimErr := s.nativeImportRequestClaimLocked(owner, input.RequestID, requestHash)
		s.nativeImports.mu.Unlock()
		if claimErr != nil {
			return "", false, claimErr
		}
		// Replays of a durable import remain available even after the external
		// provider has compacted, archived or removed the original store.
		return s.replayNativeImport(ctx, owner, input, requestHash, allowed)
	}
	s.instances.Lock()
	id, found, err := done()
	s.instances.Unlock()
	if found || err != nil {
		return id, found, err
	}
	// A metadata refresh verifies the source before any new host conversation.
	archive, err := s.deps.NativeArchives(ctx, source.Provider)
	if err != nil {
		return "", false, nativeArchiveError(err)
	}
	descriptor, err := archive.DescribeSession(ctx, source.Descriptor.Ref)
	if err != nil {
		return "", false, nativeArchiveError(err)
	}
	if descriptor.Ref != source.Descriptor.Ref || !descriptor.Capabilities.ResumeExact {
		return "", false, &Error{Code: "capability_unsupported", Detail: "this native source does not provide verified exact resume"}
	}
	if input.Cwd != "" && owner != MainAgentOwner() {
		return "", false, &Error{Code: "invalid", Detail: "only the host can supply a native workspace; use the assigned source workspace"}
	}
	workspace := input.Cwd
	if workspace == "" {
		workspace = source.Descriptor.Cwd
	}
	if err := fillNativeWorkspace(&descriptor, workspace); err != nil {
		return "", false, err
	}
	if !filepath.IsAbs(descriptor.Cwd) || !validComposerRoute(ComposerRoute{Provider: source.Provider, Model: descriptor.Model}) {
		return "", false, &Error{Code: "invalid", Detail: "native source has no valid original workspace or model metadata"}
	}
	// The search in the provider's folders held no lock; the same request may have
	// connected the session meanwhile.
	s.instances.Lock()
	defer s.instances.Unlock()
	if id, found, err := done(); found || err != nil {
		return id, found, err
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() || ctx.Err() != nil {
		return "", false, context.Canceled
	}
	if allowed != nil && !allowed() {
		return "", false, &Error{Code: "unauthorized", Detail: "native import is no longer authorized"}
	}
	s.nativeImports.mu.Lock()
	defer s.nativeImports.mu.Unlock()
	// Stable import identities are owner-wide because no session exists at
	// initial admission. Never create another conversation after a lost reply.
	s.mu.RLock()
	var existing []*conversation
	for _, conv := range s.sessions {
		existing = append(existing, conv)
	}
	s.mu.RUnlock()
	for _, conv := range existing {
		if metaAgentOwner(conv.meta) != owner {
			continue
		}
		if input.Key != "" && conv.meta.Instance != nil && conv.meta.Instance.Key == input.Key {
			return "", false, &Error{Code: "conflict", Detail: "instance key already belongs to another conversation"}
		}
	}
	claim, owned, err := s.nativeClaimLocked(descriptor.Ref)
	if err != nil || owned && claim.Owner != owner || owner.Kind == "app" && !owned {
		return "", false, &Error{Code: "not_found", Detail: "native source is not available to this owner"}
	}
	if owned && claim.RequestID == input.RequestID && claim.RequestHash != "" && claim.RequestHash != requestHash {
		return "", false, &Error{Code: "conflict", Detail: "import request_id already belongs to different input"}
	}
	if owned && claim.SessionID != "" && !s.sessionDeleted(claim.SessionID) {
		if existing, err := s.lookup(claim.SessionID); err == nil {
			if !validSessionMeta(existing.meta) || metaAgentOwner(existing.meta) != owner {
				return "", false, &Error{Code: "storage", Detail: "native ownership does not match its saved conversation"}
			}
			return existing.meta.ID, true, nil
		}
		if claim.RequestID != "" && claim.RequestID != input.RequestID {
			return "", false, &Error{Code: "conflict", Detail: "native source has an unfinished import reservation; retry its original request_id"}
		}
	}
	system, mode, pin, err := s.resolveNewSessionFlow(nil)
	if err != nil {
		return "", false, err
	}
	meta, err := s.store.prepareConfigured(system, mode, pin)
	if err != nil {
		return "", false, err
	}
	importSuffix, err := newID()
	if err != nil {
		return "", false, err
	}
	meta.Owner = &owner
	meta.Native = &nativeImportOrigin{ID: "import-" + importSuffix, RequestID: input.RequestID, RequestHash: requestHash,
		SourceRef: source.ID, Provider: source.Provider, Descriptor: descriptor}
	key := input.Key
	if key == "" {
		key = "native-" + importSuffix
	}
	// Archived model metadata describes previous messages, not a requested
	// override. Empty model/effort preserve the native session's current choice.
	meta.Instance = &InstanceSpec{Key: key, Provider: source.Provider}
	if !validSessionMeta(meta) {
		return "", false, &Error{Code: "invalid", Detail: "native source cannot create a valid import binding"}
	}
	claim = nativeSourceClaim{Version: "1.0", Ref: descriptor.Ref, Owner: owner, SessionID: meta.ID, RequestID: input.RequestID, RequestHash: requestHash}
	if err := s.saveNativeRegistry("claims", nativeRefKey(claim.Ref), claim); err != nil {
		return "", false, &Error{Code: "storage", Detail: "reserve native source: " + err.Error()}
	}
	s.nativeImports.claims[nativeRefKey(claim.Ref)] = claim
	if err := s.store.publishPrepared(meta); err != nil {
		return "", false, &Error{Code: "storage", Detail: "create native import: " + err.Error()}
	}
	route := ComposerRoute{Provider: source.Provider, Revision: 1, UpdatedAt: time.Now().UTC()}
	conv := &conversation{meta: meta, loaded: true, composerRouteLoaded: true, composerRoute: &route}
	if err := s.store.commit(filepath.Join(s.store.root, meta.ID, "composer-route.json"), composerRouteRecord{composerRouteSchema, route}); err != nil {
		conv.composerRouteError = err.Error()
	}
	s.mu.Lock()
	s.sessions[meta.ID] = conv
	s.mu.Unlock()
	return meta.ID, false, nil
}

// Deprecated compatibility endpoint. Connecting is synchronous and does not
// run an archive reader; cancelling an old import must not interrupt a turn.
func (s *Service) CancelNativeImport(id string) (Snapshot, error) {
	conv, err := s.lookup(id)
	if err != nil || conv.meta.Native == nil {
		return Snapshot{}, &Error{Code: "not_found", Detail: "native connection not found"}
	}
	return s.Get(id, 0, 20)
}

// Called under the conversation mutex before admitting any new local turn.
func (s *Service) nativeImportAdmissionError(conv *conversation, request SendRequest) error {
	if conv.meta.Native == nil {
		return nil
	}
	if !nativeArchiveSupportedProvider(conv.meta.Native.Provider) {
		return &Error{Code: "capability_unsupported", Detail: "this provider is no longer supported for native continuation; existing local history remains available"}
	}
	if !s.nativeEnabled() {
		return &Error{Code: "capability_unsupported", Detail: "exact native continuation is unavailable; this connection cannot start a replacement session"}
	}
	if request.Provider != conv.meta.Native.Provider {
		return &Error{Code: "conflict", Detail: "this conversation continues its original native provider; use a new conversation for another provider"}
	}
	if request.Fallback != nil {
		return &Error{Code: "conflict", Detail: "an imported native conversation cannot silently switch to a different session through fallback"}
	}
	return nil
}

func (s *Service) nativeConversationKind(conv *conversation, provider string) string {
	return nativeKindFor(provider)
}

// Keep the imported origin and completed archive independent of local turns.
func importedNativeBinding(origin *nativeImportOrigin) *nativeBinding {
	return &nativeBinding{Schema: nativeBindingSchema, Kind: strings.TrimPrefix(origin.Provider, "cli:"), NativeID: origin.Descriptor.Ref.ID,
		Generation: 1, State: nativeStateClean, CWD: origin.Descriptor.Cwd, Fingerprint: nativeFingerprint{Protocol: nativeProtocol}, UpdatedAt: time.Now().UTC()}
}

// Replay returns the same connection without restarting work or resetting its
// native delivery boundary. Archive availability is irrelevant to this path.
func (s *Service) replayNativeImport(ctx context.Context, owner AgentOwner, input NativeImportRequest, hash string, allowed func() bool) (string, bool, error) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() || ctx.Err() != nil {
		return "", false, context.Canceled
	}
	if allowed != nil && !allowed() {
		return "", false, &Error{Code: "unauthorized", Detail: "native import is no longer authorized"}
	}
	s.mu.RLock()
	var matched *conversation
	for _, conv := range s.sessions {
		if metaAgentOwner(conv.meta) == owner && conv.meta.Native != nil && conv.meta.Native.RequestID == input.RequestID {
			matched = conv
			break
		}
	}
	s.mu.RUnlock()
	if matched == nil {
		return "", false, nil
	}
	if !nativeArchiveSupportedProvider(matched.meta.Native.Provider) {
		return "", true, &Error{Code: "capability_unsupported", Detail: "this provider is no longer supported for native connections; existing local history remains available"}
	}
	s.loadPrepared(matched)
	if matched.meta.Native.RequestHash != hash {
		return "", true, &Error{Code: "conflict", Detail: "import request_id already belongs to different input"}
	}
	matched.mu.Lock()
	available := matched.loaded && matched.storageError == "" && matched.pendingWrite == nil
	matched.mu.Unlock()
	if !available {
		return "", true, &Error{Code: "storage", Detail: "native connection replay requires readable durable conversation history"}
	}
	return matched.meta.ID, true, nil
}

// A workspace supplied by the host fills missing catalog metadata only. It
// never replaces a known original path or changes the native profile/store.
func fillNativeWorkspace(descriptor *agentkit.NativeSessionDescriptor, fallback string) error {
	if fallback != "" && descriptor.Cwd != "" && filepath.Clean(fallback) != filepath.Clean(descriptor.Cwd) && !agentkit.SameWorkingDirectory(fallback, descriptor.Cwd) {
		return &Error{Code: "conflict", Detail: "native workspace differs from the original workspace"}
	}
	if descriptor.Cwd == "" {
		descriptor.Cwd = fallback
	}
	if !filepath.IsAbs(descriptor.Cwd) || !utf8.ValidString(descriptor.Cwd) || strings.ContainsAny(descriptor.Cwd, "\x00\r\n") {
		return &Error{Code: "invalid", Detail: "native workspace is unknown; the host must supply an absolute cwd"}
	}
	info, err := os.Stat(descriptor.Cwd)
	if err != nil || !info.IsDir() {
		return &Error{Code: "invalid", Detail: "native cwd must name an existing directory"}
	}
	return nil
}

// Caller holds the admission gate and conv.writes, before persisting a turn.
// Old incomplete imports never admitted input. Initialize only that proven
// unused boundary, never a missing/corrupt binding from a completed connection.
func (s *Service) initializeLegacyNativeConnection(conv *conversation) error {
	conv.mu.Lock()
	origin := conv.meta.Native
	unused := origin != nil && nativeArchiveSupportedProvider(origin.Provider) && conv.nativeImport != nil && conv.nativeImport.Status.State != "ready" &&
		len(conv.turns) == 0 && conv.active == nil && conv.storageError == "" && conv.pendingWrite == nil
	conv.mu.Unlock()
	if !unused {
		return nil
	}
	kind := strings.TrimPrefix(origin.Provider, "cli:")
	path, err := s.store.nativeBindingPath(conv.meta.ID, kind)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(path); err == nil || !os.IsNotExist(err) {
		return err
	}
	if err = s.commitNativeBindingAdmitted(conv.meta.ID, importedNativeBinding(origin)); err != nil {
		return &Error{Code: "storage", Detail: "initialize native connection: " + err.Error()}
	}
	return nil
}
