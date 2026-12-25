// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qsign"
)

func (s *Server) initProviders() error {
	store, err := inference.OpenUserStore(filepath.Join(s.baseDir, "agent-providers.json"), s.cfg.ProviderStorePath)
	if err != nil {
		return fmt.Errorf("open protected provider store: %w", err)
	}
	// An author key that cannot be opened never stops the start:
	// signing waits for it, and it is never replaced, because another key
	// would make every app this installation signed look captured.
	key, keyState := loadAuthorKey(s.userSecurityDir)
	if s.secrets != nil {
		s.secrets.setKey(keyState)
	}
	s.publisherKey = key
	s.initPublisherAttestation()
	s.publisherAttestation.enableAccountSigners()
	deps := inference.RegistryDeps{Store: store, WorkDir: s.providerWorkDir}
	if s.securityDir != "" {
		deps.ModelCatalogPath = filepath.Join(s.securityDir, "cli-model-catalogs.json")
	}
	s.providers = inference.NewRegistry(deps)
	if active := s.publisherAttestation.currentAuthorKey(); len(active) == ed25519.PrivateKeySize && s.authors != nil {
		pub := active.Public().(ed25519.PublicKey)
		if err := s.authors.add(trustedAuthor{Name: s.publisherName(), Pubkey: installer.AuthorPublicBase64(active), Fingerprint: qsign.Fingerprint(pub), AddedAt: time.Now().UTC()}); err != nil {
			log.Printf("Warning: could not self-trust author key: %v", err)
		}
	}
	s.publisherAttestation.ensureStartupAttestation()
	return nil
}

// PrefetchAgentModels warms the slow native model lists off the startup path,
// so the first model picker does not wait for the CLI to list its models.
func (s *Server) PrefetchAgentModels() {
	if s.providers != nil {
		go s.providers.PrefetchCLIModels(context.Background())
	}
}

// A random device key gives a new local publisher a stable, anonymous name.
// Never derive it from the OS account, or generate a new name on every start.
const defaultPublisherName = "local-author"

func (s *Server) publisherName() string {
	if name := s.publisherAccountName(); name != "" {
		return name
	}
	return s.localPublisherName()
}

func (s *Server) publisherAccountName() string {
	if s.publisherAttestation != nil {
		if verified, _ := s.publisherAttestation.validStored(); verified != nil {
			return "@" + verified.Username
		}
	}
	return ""
}

func (s *Server) localPublisherName() string {
	if s.providers != nil {
		if n := s.providers.Store().Load().AuthorName; n != "" {
			return n
		}
	}
	if public := s.publisherPublicKey(); public != nil {
		return defaultPublisherName + "-" + qsign.Fingerprint(public)
	}
	return defaultPublisherName
}

func (s *Server) publisherIdentity() map[string]interface{} {
	view := s.publisherAttestation.view()
	localName := s.localPublisherName()
	name := localName
	editable := view.State != publisherStateAttested
	if !editable {
		name = "@" + view.Username
	}
	identity := map[string]interface{}{
		"author_name": name, "local_author_name": localName, "author_name_editable": editable,
		"signing": false, "attestation": view,
	}
	if public := s.publisherPublicKey(); public != nil {
		identity["signing"] = true
		identity["fingerprint"] = qsign.Fingerprint(public)
	}
	return identity
}

// initPublisherAttestation connects the publisher key to Quardexus ID: the
// attestation is asked for after a sign-in, refreshed when the username
// changes, and its last outcome forgotten at sign-out.
func (s *Server) initPublisherAttestation() { s.initPublisherAttestationWith(attestationPins) }

// initPublisherAttestationWith is initPublisherAttestation with the given
// attestation keys; tests pass the IAM test vector's key.
func (s *Server) initPublisherAttestationWith(pins []attestationPin) {
	manager := newPublisherAttestationManager(s.userSecurityDir, s.authTestMode, pins,
		func() ed25519.PrivateKey { return s.publisherKey }, s.profileAuth,
		func(name string, payload interface{}) {
			if s.bus != nil {
				s.bus.Publish(name, payload)
			}
		})
	manager.localName = s.localPublisherName
	if s.profileAuth != nil {
		s.profileAuth.onSignIn = manager.onSignedIn
		s.profileAuth.onRefresh = manager.onSessionRefreshed
		s.profileAuth.onSignOut = manager.onSignedOut
		s.profileAuth.publisherView = manager.view
	}
	manager.reconcile()
	s.publisherAttestation = manager
}
func (s *Server) publisherPublicKey() ed25519.PublicKey {
	if manager := s.publisherAttestation; manager != nil && manager.signers != nil {
		key := manager.currentAuthorKey()
		if len(key) != ed25519.PrivateKeySize {
			return nil
		}
		return key.Public().(ed25519.PublicKey)
	}
	if len(s.publisherKey) != ed25519.PrivateKeySize {
		return nil
	}
	return s.publisherKey.Public().(ed25519.PublicKey)
}
func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	settings := s.providers.Store().Load()
	providers := make([]map[string]interface{}, 0, len(settings.Providers))
	for _, p := range settings.Providers {
		headerKeys := make([]string, 0, len(p.ExtraHeaders))
		for k := range p.ExtraHeaders {
			headerKeys = append(headerKeys, k)
		}
		sort.Strings(headerKeys)
		providers = append(providers, map[string]interface{}{
			"id":              p.ID,
			"type":            p.Type,
			"name":            p.Name,
			"base_url":        p.BaseURL,
			"model":           p.Model,
			"max_tokens":      p.MaxTokens,
			"timeout_seconds": p.TimeoutSeconds,
			"has_key":         p.APIKey != "",
			// Header values may carry secrets (e.g. Azure api-key) — only the
			// names leave the machine.
			"header_keys": headerKeys,
		})
	}

	identity := s.publisherIdentity()

	// The saved providers must not wait for the local servers and agents:
	// "scanning" says that those are still being looked for, "checking" that
	// the known state of the local servers is being renewed. Opening the
	// provider settings asks for the agents absent so far (?rescan=1), and the
	// explicit environment refresh forces a full re-probe with versions
	// (?refresh=1), which also settles the versions managed turns are judged by.
	cliAgents, agentsKnown := inference.CLIAgentsFound()
	local, localFresh := inference.LocalServersFound()
	switch {
	case r.URL.Query().Get("refresh") == "1":
		cliAgents, agentsKnown = s.providers.RefreshCLIAgents(r.Context()), true
		local, localFresh = inference.ProbeLocalServers(r.Context()), true
	case r.URL.Query().Get("rescan") == "1" && agentsKnown:
		cliAgents = inference.DetectCLIAgentsCached(r.Context())
	}
	jsonOK(w, map[string]interface{}{
		"providers": providers,
		"local":     append([]inference.LocalServer{}, local...),
		"builtin":   inference.BuiltinCombinedStatus(r.Context()),
		"cli":       append([]inference.CLIAgent{}, cliAgents...),
		"scanning":  !agentsKnown || local == nil,
		"checking":  !localFresh,
		"devices":   s.plexus.offers.list(),
		"identity":  identity,
		// Providers kept with a key that cannot be opened on this computer:
		// the list marks them "enter the key again".
		"locked_providers": s.providers.Store().LockedProviders(),
		// Found providers the user left out of the provider lists.
		"hidden_providers": append([]string{}, settings.HiddenProviders...),
	})
}

// handleAgentBuiltinStatus reports the built-in engine state; the panel polls
// it while the model downloads. A build without the engine reports it absent.
func (s *Server) handleAgentBuiltinStatus(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, inference.BuiltinCombinedStatus(r.Context()))
}

// handleAgentBuiltinEngineStart boots the hidden engine window without
// touching any model — the panel's "Start engine" click. Connection progress
// is polled via handleAgentBuiltinStatus (alive flips true), after which the
// boot cache probe reveals each build's real state: a cached build is then
// activated by the panel automatically, an uncached one shows "Download".
func (s *Server) handleAgentBuiltinEngineStart(w http.ResponseWriter, r *http.Request) {
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	if err := host.StartEngineWindow(); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, inference.ErrBuiltinEnginePortInUse) ||
			errors.Is(err, inference.ErrBuiltinEngineProfileInUse) ||
			errors.Is(err, inference.ErrBuiltinEngineStartBlocked) {
			status = http.StatusConflict
		}
		jsonErr(w, "Cannot start the built-in engine window: "+err.Error(), status)
		return
	}
	if host.PageConnected() {
		jsonOK(w, map[string]interface{}{"status": "connected"})
		return
	}
	jsonOK(w, map[string]interface{}{"status": "starting"})
}

// handleAgentBuiltinEngineRestart gives remote diagnostics the same recovery
// primitive the hosted engine already uses after a worker crash. A connected
// page reloads its worker; an offline engine follows the canonical start path.
func (s *Server) handleAgentBuiltinEngineRestart(w http.ResponseWriter, r *http.Request) {
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	reloaded, err := host.RestartEngineWindow()
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, inference.ErrBuiltinEngineStartBlocked) {
			status = http.StatusConflict
		}
		jsonErr(w, "Cannot restart the built-in engine window: "+err.Error(), status)
		return
	}
	status := "starting"
	if reloaded {
		status = "restarting"
	}
	jsonOK(w, map[string]interface{}{"status": status})
}

// handleAgentBuiltinCacheEvict is the diagnostic OPFS eviction. It accepts an
// offered build or the retired "q2", whose weights would otherwise stay on
// disk with no way to reclaim them.
func (s *Server) handleAgentBuiltinCacheEvict(w http.ResponseWriter, r *http.Request) {
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Variant string `json:"variant"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		jsonErr(w, "Invalid cache eviction request: "+err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	deleted, err := host.EvictVariantCache(ctx, req.Variant)
	if err != nil {
		jsonErr(w, "Cannot evict built-in model cache: "+err.Error(), http.StatusConflict)
		return
	}
	jsonOK(w, map[string]interface{}{"status": "evicted", "variant": host.ResolveCacheVariantID(req.Variant), "deleted": deleted})
}

func (s *Server) handleAgentBuiltinCacheDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Variant string `json:"variant"`
	}
	if err := decodeStrictJSONBody(w, r, 4096, &req); err != nil || strings.TrimSpace(req.Variant) == "" {
		jsonErr(w, "An explicit built-in variant is required", http.StatusBadRequest)
		return
	}
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	deleted, err := host.DeleteVariantCache(ctx, req.Variant)
	if errors.Is(err, inference.ErrBuiltinGenerating) {
		jsonStatus(w, http.StatusConflict, map[string]interface{}{"code": "builtin_generating", "error": "Cannot delete built-in model: " + err.Error()})
		return
	}
	if err != nil {
		jsonErr(w, "Cannot delete built-in model: "+err.Error(), http.StatusConflict)
		return
	}
	jsonOK(w, map[string]interface{}{"status": "evicted", "variant": req.Variant, "deleted": deleted})
}

// handleAgentBuiltinUnload evicts the resident built-in model from the GPU
// (weights stay cached on disk). Fired by the panel from the loaded button's
// confirm dialog. Switching to another internal build needs no separate
// unload: the engine evicts the resident model when the next one loads.
func (s *Server) handleAgentBuiltinUnload(w http.ResponseWriter, _ *http.Request) {
	if host := inference.GetBuiltinHost(); host != nil {
		host.UnloadActive()
	}
	jsonOK(w, map[string]interface{}{"status": "ok"})
}

// handleAgentBuiltinEngineStop shuts down the built-in engine subprocess and
// cancels any in-flight model download, load, recovery or boot probe without
// recording a crash error.
func (s *Server) handleAgentBuiltinEngineStop(w http.ResponseWriter, _ *http.Request) {
	if host := inference.GetBuiltinHost(); host != nil {
		if err := host.StopEngineWindow(); err != nil {
			jsonErr(w, "Cannot stop the built-in engine: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	jsonOK(w, map[string]interface{}{"status": "stopped"})
}

// handleAgentBuiltinDownload starts the built-in model download for the
// requested weight build ({"variant":"q1"|"v25_pq2"|"v25_ptq1"}, defaults to the first).
// A named build the host no longer offers (the retired "q2") is refused, never
// replaced by another model. The call returns immediately; progress is polled
// via handleAgentBuiltinStatus. Downloads of different variants run in
// parallel; loading stays exclusive, and loading one build evicts the resident
// one inside the engine.
func (s *Server) handleAgentBuiltinDownload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Variant string `json:"variant"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) // empty body is fine
	if host := inference.GetBuiltinHost(); host != nil {
		variant, ok := host.ResolveRequestedVariantID(req.Variant)
		if !ok {
			jsonErr(w, "Unknown built-in model variant", http.StatusBadRequest)
			return
		}
		if err := host.StartEngineWindow(); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, inference.ErrBuiltinEnginePortInUse) ||
				errors.Is(err, inference.ErrBuiltinEngineProfileInUse) ||
				errors.Is(err, inference.ErrBuiltinEngineStartBlocked) {
				status = http.StatusConflict
			}
			jsonErr(w, "Cannot start the built-in engine window: "+err.Error(), status)
			return
		}
		if host.PageConnected() && host.VariantLoaded(variant) {
			jsonOK(w, map[string]interface{}{"status": "loaded", "transport": "hosted", "variant": variant})
			return
		}
		// The page needs a moment to boot before it can take the command; a
		// boot timeout surfaces as an errored variant instead of silence.
		go host.StartVariantWhenConnected(variant, 30*time.Second)
		jsonOK(w, map[string]interface{}{"status": "started", "transport": "hosted", "variant": variant})
		return
	}
	// Without the engine there is nothing to download into: the retired
	// bridge on 127.0.0.1:1234 is never driven.
	jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
}

// handleAgentBuiltinLoad admits an automatic native activation only for one
// explicitly named hosted variant whose complete shard set is already in the
// worker cache. It never falls back to the bridge and never delegates to the
// download-capable endpoint.
func (s *Server) handleAgentBuiltinLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Variant string `json:"variant"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		jsonErr(w, "Invalid built-in load request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Variant == "" {
		jsonErr(w, "A built-in model variant is required", http.StatusBadRequest)
		return
	}
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	variant, ok := host.ResolveExplicitVariantID(req.Variant)
	if !ok {
		jsonErr(w, "Unknown built-in model variant", http.StatusBadRequest)
		return
	}
	respond := func(status inference.BuiltinCachedLoadAdmission) {
		jsonOK(w, map[string]interface{}{
			"status": status, "transport": "hosted", "variant": variant,
		})
	}
	if host.PageConnected() && host.VariantLoaded(variant) {
		respond(inference.BuiltinCachedLoadLoaded)
		return
	}
	if !host.PageConnected() {
		if err := host.StartEngineWindow(); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, inference.ErrBuiltinEnginePortInUse) ||
				errors.Is(err, inference.ErrBuiltinEngineProfileInUse) ||
				errors.Is(err, inference.ErrBuiltinEngineStartBlocked) {
				status = http.StatusConflict
			}
			jsonErr(w, "Cannot start the built-in engine window: "+err.Error(), status)
			return
		}
		if !host.PageConnected() {
			host.MarkCachedVariantPending(variant)
			go host.StartCachedVariantWhenConnected(variant, 30*time.Second)
			respond(inference.BuiltinCachedLoadPending)
			return
		}
	}
	status, err := host.StartCachedVariant(variant)
	if err != nil {
		jsonErr(w, "Cannot load the cached built-in model: "+err.Error(), http.StatusConflict)
		return
	}
	if status == inference.BuiltinCachedLoadPending {
		host.MarkCachedVariantPending(variant)
		go host.StartCachedVariantWhenConnected(variant, 30*time.Second)
	}
	respond(status)
}

func (s *Server) handleAgentUpsertProvider(w http.ResponseWriter, r *http.Request) {
	var cfg inference.ProviderConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&cfg); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	saved, err := s.providers.Store().Upsert(cfg)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]interface{}{"id": saved.ID, "status": "saved"})
}

func (s *Server) handleAgentDeleteProvider(w http.ResponseWriter, r *http.Request) {
	if err := s.providers.Store().Delete(r.PathValue("id")); err != nil {
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]string{"status": "removed"})
}

func (s *Server) handleAgentIdentity(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AuthorName string `json:"author_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A concurrent connection may be committing its verified attestation.
	// Check after that flow finishes so a stale editor cannot rename an
	// account-managed publisher; the saved local name stays as its fallback.
	if manager := s.publisherAttestation; manager != nil {
		manager.flow.Lock()
		defer manager.flow.Unlock()
	}
	if s.publisherAccountName() != "" {
		jsonErr(w, "Publisher name is managed by Quardexus ID", http.StatusConflict)
		return
	}
	if err := s.providers.Store().SetAuthorName(body.AuthorName); err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "saved"})
}

// handleAgentModels serves the model picker. Native CLI catalogs may come from
// a stale cache while it refreshes; effort admission revalidates fresh facts.
func (s *Server) handleAgentModels(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("details") == "1" {
		catalog, err := s.providers.DescribeModelsPreview(r.Context(), r.PathValue("id"), r.URL.Query().Get("model"))
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadGateway)
			return
		}
		jsonOK(w, catalog)
		return
	}
	models, err := s.providers.ListModelsPreview(r.Context(), r.PathValue("id"))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	jsonOK(w, map[string]interface{}{"models": models})
}

func (s *Server) handleAgentProbeModels(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var cfg inference.ProviderConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A local runtime (Ollama, LM Studio) can be mid-load when the model list is
	// requested, so allow for a slow answer rather than reporting the provider
	// as broken.
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	models, err := s.providers.ProbeModels(ctx, cfg)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	sort.Strings(models)
	jsonOK(w, map[string]interface{}{"models": models})
}

// registerProviderMethods keeps unsupported methods on live provider endpoints
// distinct from the retired agent subtree's unavailable response.
func registerProviderMethods(mux *http.ServeMux, handlers map[string]http.HandlerFunc) {
	allowed := make(map[string][]string)
	for pattern, handler := range handlers {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(pattern, handler)
		allowed[path] = append(allowed[path], method)
		if method == http.MethodGet {
			allowed[path] = append(allowed[path], http.MethodHead)
		}
	}
	for path, methods := range allowed {
		sort.Strings(methods)
		allow := strings.Join(methods, ", ")
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", allow)
			jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		})
	}
}
