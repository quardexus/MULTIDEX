// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// sharing.go contains the dex sharing, local store, and remote catalog/install
// HTTP handlers that let one Multidex instance publish and pull .qbox apps
// to and from another.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/modulekind"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qdex"
)

// ── Dex Sharing / Store ──────────────────────────────────────────────────────

// sharingEnabled and defaultStoreURL read the two sharing settings under the
// config lock — handlePutSharingSettings mutates them at runtime.
func (s *Server) sharingEnabled() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.SharingEnabled
}

func (s *Server) defaultStoreURL() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.DefaultStoreURL
}

func (s *Server) handleGetSharing(w http.ResponseWriter, r *http.Request) {
	// Never scan the store on this path: it is a full walk of the archive, which
	// costs seconds on a network share and blew the client timeout right after a
	// delete invalidated the cache. Serve what the cache has and let the
	// background refresh fill in the archived details.
	products, err := s.cachedProducts()
	if err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Snapshot the shared-apps map under the config lock; installs mutate it
	// concurrently and an unlocked map read is a runtime panic.
	s.cfgMu.RLock()
	shared := make(map[string]bool, len(s.cfg.SharedApps))
	for name, flag := range s.cfg.SharedApps {
		shared[name] = flag
	}
	enabled := s.cfg.SharingEnabled
	storeURL := s.cfg.DefaultStoreURL
	s.cfgMu.RUnlock()

	byName := make(map[string]qboxstore.Product, len(products))
	for _, product := range products {
		product.Shared = shared[product.Name]
		byName[product.Name] = product
	}
	list := make([]qboxstore.Product, 0)
	installedVersions := make(map[string]string)
	for _, mod := range s.dexus.ListModules() {
		installedVersions[mod.Name] = mod.Version
		product := s.sharingProduct(mod, byName[mod.Name])
		product.Shared = shared[mod.Name]
		list = append(list, product)
	}
	sortProducts(list)

	// Shared rows use the offered package's classification while preserving
	// the same custom group assignments as the installed Modules section.
	grouped := make([]map[string]interface{}, 0, len(list))
	counts := make(map[string]int)
	for _, product := range list {
		raw, err := json.Marshal(product)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var item map[string]interface{}
		if err := json.Unmarshal(raw, &item); err != nil {
			jsonErr(w, err.Error(), http.StatusInternalServerError)
			return
		}
		groupID := s.groups.Resolve(product.Name, product.Type)
		item["group_id"] = groupID
		// The row/checkbox describes the offered archive; the private download
		// button exports the installed revision, which can be a different version.
		item["installed_version"] = installedVersions[product.Name]
		if account, key := s.installedAccount(product.Name); account != nil && key != "" {
			if view := accountView(account); view != nil {
				item["author_account"] = view
			}
		}
		if s.moduleLineages != nil {
			if receipt, ok := s.moduleLineages.entry(product.Name); ok && !receipt.Tombstoned && receipt.Publisher != "" {
				item["author_fingerprint"] = receipt.Publisher
			}
		}
		counts[groupID]++
		grouped = append(grouped, item)
	}

	jsonOK(w, map[string]interface{}{
		"enabled":           enabled,
		"archive_path":      s.store.Root(),
		"default_store_url": storeURL,
		// Hand out the bare origin: a consumer pastes just the domain or IP and
		// the remote-catalog resolver finds the /api/v1/store mount itself. The
		// suffix stays internal (release download URLs still carry it).
		"local_store_url": requestBaseURL(r),
		"apps":            grouped,
		"groups":          s.moduleGroupViewsWithCounts(counts),
	})
}

// Public sharing offers the latest archived package. Keep its presentation as one
// release snapshot even when a different version is installed locally. A
// module with no exportable archive can only describe its live installation.
func (s *Server) sharingProduct(mod dexussrv.ModuleInfo, archived qboxstore.Product) qboxstore.Product {
	if archived.Archived {
		archived.Type = modulekind.Normalize(archived.Type)
		if archived.DisplayName == "" {
			archived.DisplayName = mod.Name
		}
		return archived
	}
	product := qboxstore.Product{Name: mod.Name, DisplayName: mod.Name, Version: mod.Version,
		Type: s.moduleType(mod.Name), Frontend: mod.Frontend}
	if strings.TrimSpace(mod.Command) == "" {
		product.Runtime.Mode = "web"
	} else {
		product.Runtime.Mode = "native"
	}
	if s.appRegistry != nil {
		if app, ok := s.appRegistry.Describe(mod.Name); ok && (app.Version == mod.Version || mod.Version == "") {
			product.DisplayName, product.Description, product.Category = app.Title, app.Description, app.Category
			product.Platforms = append([]string(nil), app.Platforms...)
		}
	}
	return product
}

func (s *Server) handlePutSharingSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled         *bool  `json:"enabled"`
		DefaultStoreURL string `json:"default_store_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.cfgMu.Lock()
	previousEnabled, previousStoreURL := s.cfg.SharingEnabled, s.cfg.DefaultStoreURL
	if body.Enabled != nil {
		s.cfg.SharingEnabled = *body.Enabled
	}
	if body.DefaultStoreURL != "" {
		s.cfg.DefaultStoreURL = strings.TrimRight(body.DefaultStoreURL, "/")
	}
	enabled := s.cfg.SharingEnabled
	err := s.cfg.Save()
	if err != nil {
		// The shell reverts its toggle when this request fails. The running
		// instance must stay in that same state, never sharing while the user
		// is shown that sharing is off.
		s.cfg.SharingEnabled, s.cfg.DefaultStoreURL = previousEnabled, previousStoreURL
	}
	s.cfgMu.Unlock()
	if err != nil {
		jsonErr(w, "save settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.bus.Publish("sharing_changed", map[string]interface{}{"enabled": enabled})
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) handlePutSharingApp(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// Validate before touching the config, like every sibling module handler.
	// Writing the key first meant a rejected name stayed in memory and rode the
	// next unrelated settings save into the (sealed) config file, where startup
	// then refused it — an unbootable app the user could not hand-repair.
	if !moduleNameRe.MatchString(name) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	var body struct {
		Shared bool `json:"shared"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()
	if body.Shared {
		if s.dexus == nil {
			jsonErr(w, "module registry is unavailable", http.StatusServiceUnavailable)
			return
		}
		if _, err := s.dexus.GetModuleConfig(name); err != nil {
			jsonErr(w, "cannot share an app that is not installed", http.StatusConflict)
			return
		}
		if pending, err := protectedModuleRemovalPending(s.securityDir, name); err != nil {
			jsonErr(w, "inspect pending uninstall: "+err.Error(), http.StatusInternalServerError)
			return
		} else if pending {
			jsonErr(w, "cannot share an app while uninstall recovery is pending", http.StatusConflict)
			return
		}
	}
	// The store is the authority: only a flag it accepted may enter the config,
	// so the two can never disagree about what is shared.
	if err := s.store.SetShared(name, body.Shared); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.cfgMu.Lock()
	previous, existed := s.cfg.SharedApps[name]
	s.cfg.SharedApps[name] = body.Shared
	err = s.cfg.Save()
	if err != nil {
		if existed {
			s.cfg.SharedApps[name] = previous
		} else {
			delete(s.cfg.SharedApps, name)
		}
	}
	s.cfgMu.Unlock()
	if err != nil {
		// The shell reverts the row toggle when this request fails; withdraw
		// the store flag too, so the archive is served exactly as shown.
		if restoreErr := s.store.SetShared(name, previous); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore the previous sharing flag: %w", restoreErr))
		}
		jsonErr(w, "save settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.bus.Publish("sharing_changed", map[string]interface{}{"name": name, "shared": body.Shared})
	jsonOK(w, map[string]string{"status": "ok"})
}

// ── Uniform P2P store protocol (server side) ─────────────────────────────────
// These expose the same core content-addressed endpoints as a standalone
// qbox-store: /api/v1/p2p/sharing/catalog and
// /api/v1/p2p/sharing/blob/{sha256}, gated by the sharing switch. The surface is
// immutable distribution only: it has no package/author disable or remote-kill
// routes.

func (s *Server) handleServeP2PIdentity(w http.ResponseWriter, r *http.Request) {
	if s.nodeKeyUnavailable(w) {
		return
	}
	qboxstore.ServeIdentity(w, signedAPIRequest(r), s.identity, s.peerName())
}

func (s *Server) handleServeP2PCatalog(w http.ResponseWriter, r *http.Request) {
	// A disabled instance refuses like the snapshot and blob routes: every
	// consumer of this endpoint rejects an unsigned body, so an unsigned empty
	// catalog would reach the caller as a signature failure instead of a plain
	// "sharing is off".
	if !s.sharingEnabled() {
		jsonErr(w, "dex sharing is disabled", http.StatusForbidden)
		return
	}
	if s.nodeKeyUnavailable(w) {
		return
	}
	s.store.ServeP2PCatalog(w, signedAPIRequest(r), true, r.URL.Query().Get("channel"), s.identity)
}

func (s *Server) handleServeP2PSnapshot(w http.ResponseWriter, r *http.Request) {
	if !s.sharingEnabled() {
		jsonErr(w, "dex sharing is disabled", http.StatusForbidden)
		return
	}
	if s.nodeKeyUnavailable(w) {
		return
	}
	s.store.ServeP2PSnapshot(w, signedAPIRequest(r), true, s.identity)
}

// peerName is the human label this node advertises to peers.
func (s *Server) peerName() string {
	if s.cfg.AppName != "" {
		return s.cfg.AppName
	}
	return "Multidex"
}

func (s *Server) handleServeP2PBlob(w http.ResponseWriter, r *http.Request) {
	if !s.sharingEnabled() {
		jsonErr(w, "dex sharing is disabled", http.StatusForbidden)
		return
	}
	s.store.ServeP2PBlob(w, r, r.PathValue("sha256"), true)
}

// ── Uniform P2P store protocol (client side) ─────────────────────────────────

// handleP2PPeerCatalog pulls a peer's shared catalog in one round-trip from its
// /api/v1/p2p/sharing/catalog endpoint. base_url may be the peer origin or its full base.
func (s *Server) handleP2PPeerCatalog(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"base_url"`
		Channel string `json:"channel,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	base, err := normalizeP2PBaseURL(firstNonEmpty(body.BaseURL, s.defaultStoreURL()))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	selection := storeCapabilityQuery(body.Channel, false)
	if _, err := qboxstore.ParseClientCapabilities(selection); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	catalogPath := "/catalog?" + selection.Encode()

	raw, hdr, err := fetchSigned(r.Context(), base+catalogPath, s.cfg.AllowLoopbackStore)
	if err != nil {
		jsonErr(w, "fetch p2p catalog: "+err.Error(), http.StatusBadGateway)
		return
	}

	// Authenticate the catalog: a signed response proves it came from the holder
	// of the advertised key; pinning that key to a paired peer stops a MITM from
	// impersonating a known instance.
	signer, err := s.verifyPeerSignature(base, "/catalog", raw, hdr)
	if err != nil {
		jsonErr(w, "verify catalog signature: "+err.Error(), http.StatusBadGateway)
		return
	}
	if s.cfg.RequireTrustedPeer && (signer == nil || !signer.Trusted) {
		jsonErr(w, "peer is not a trusted (paired) instance", http.StatusForbidden)
		return
	}

	var resp struct {
		Products  []qboxstore.CatalogProduct    `json:"products"`
		Selection *qboxstore.ClientCapabilities `json:"selection"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		jsonErr(w, "decode catalog: "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := checkStoreSelection(selection, resp.Selection); err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	products := make([]storeProductView, 0, len(resp.Products))
	for _, p := range resp.Products {
		view := storeProductView{Product: p.Product, Releases: []storeReleaseView{}}
		for _, release := range p.Releases {
			release.DownloadURL = selectionDownloadURL(release.DownloadURL, selection, release.FormatVersion == "2.0" || release.Compatibility != nil && len(release.Compatibility.Targets) > 0)
			view.Releases = append(view.Releases, s.projectStoreRelease(r.Context(), release, signer != nil && signer.Trusted && (resp.Selection != nil || release.FormatVersion != "2.0")))
		}
		products = append(products, view)
	}
	jsonOK(w, map[string]interface{}{
		"base_url": base,
		"channel":  body.Channel,
		"signer":   signer,
		"products": products,
	})
}

// handleP2PPeerSnapshot fetches a peer's signed catalog snapshot and verifies
// both its signature and its expiry — a stale (frozen) snapshot is rejected.
func (s *Server) handleP2PPeerSnapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"base_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	base, err := normalizeP2PBaseURL(firstNonEmpty(body.BaseURL, s.defaultStoreURL()))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, hdr, err := fetchSigned(r.Context(), base+"/snapshot", s.cfg.AllowLoopbackStore)
	if err != nil {
		jsonErr(w, "fetch snapshot: "+err.Error(), http.StatusBadGateway)
		return
	}
	signer, err := s.verifyPeerSignature(base, "/snapshot", raw, hdr)
	if err != nil {
		jsonErr(w, "verify snapshot signature: "+err.Error(), http.StatusBadGateway)
		return
	}
	if s.cfg.RequireTrustedPeer && (signer == nil || !signer.Trusted) {
		jsonErr(w, "peer is not a trusted (paired) instance", http.StatusForbidden)
		return
	}
	var snap qboxstore.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		jsonErr(w, "decode snapshot: "+err.Error(), http.StatusBadGateway)
		return
	}
	// A snapshot must carry a future expiry; a zero or past expiry is rejected
	// so a stripped or ancient snapshot cannot pass the freshness check.
	now := time.Now()
	if snap.ExpiresAt.IsZero() || now.After(snap.ExpiresAt) {
		jsonErr(w, "snapshot is missing or past its expiry (possible freeze attack)", http.StatusBadGateway)
		return
	}
	jsonOK(w, map[string]interface{}{"base_url": base, "signer": signer, "snapshot": snap})
}

// handleP2PPeerInstall downloads a package from a peer's content-addressed blob
// endpoint and installs it. sha256 is mandatory here: the URL carries no name,
// so the digest is both the locator and the integrity proof.
func (s *Server) handleP2PPeerInstall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
		URL    string `json:"url"`
		Sha256 string `json:"sha256"`
		sourceDecision
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Sha256) == "" {
		jsonErr(w, "sha256 is required for a p2p blob install", http.StatusBadRequest)
		return
	}
	downloadURL, err := normalizeBlobURL(body.URL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Derive the peer base from the URL's path (not string trimming) so query
	// strings, trailing slashes, or a repeated digest cannot misdirect source
	// identity and snapshot verification.
	sha := strings.ToLower(strings.TrimSpace(body.Sha256))
	parsed, _ := url.Parse(downloadURL)
	suffix := "/blob/" + sha
	if parsed == nil || !strings.HasSuffix(strings.ToLower(parsed.Path), suffix) {
		jsonErr(w, "blob URL path does not match sha256", http.StatusBadRequest)
		return
	}
	basePath := parsed.Path[:len(parsed.Path)-len(suffix)]
	base := parsed.Scheme + "://" + parsed.Host + basePath
	sourceIdentity, err := s.fetchSourceIdentity(r.Context(), base)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	attested, err := s.fetchSourceAttestationForSelection(r.Context(), sourceIdentity, downloadCapabilityQuery(downloadURL))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !attested.hasDigest(sha) {
		jsonErr(w, "the signed source snapshot does not attest this package digest", http.StatusBadGateway)
		return
	}
	tmp, err := s.downloadDex(r.Context(), downloadURL)
	if err != nil {
		jsonErr(w, "download blob: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer os.Remove(tmp)

	if err := verifyFileSHA256(tmp, body.Sha256); err != nil {
		jsonErr(w, "package integrity check failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	sigResult, err := inspectRemotePackageSignature(tmp)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	candidate := sourceCandidateFromSignature(sha, sigResult)
	if manifest, err := qboxstore.ReadManifest(tmp); err == nil {
		candidate.Name = manifest.Name
		candidate.Version = manifest.Version
	}
	source, ok := s.authorizeResolvedSourceInstall(w, sourceIdentity, candidate, body.sourceDecision)
	if !ok {
		return
	}

	out, err := s.installDexPackageFromApprovedSourceWithExpectationContext(r.Context(), tmp, sha, sigResult, moduleInstallExpectation{executionTarget: body.Target, expectedPackageDigest: sha})
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		if writeExecutionChoiceError(w, err) {
			return
		}
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.publishInstall(out)
	resp := installResponse(out)
	resp["source_url"] = downloadURL
	resp["source"] = source
	jsonOK(w, resp)
}

// handleSharingExport streams the installed revision's archived .qbox as a file
// download. Unlike the public store routes it ignores the shared flag — this
// is the user exporting their own archive.
func (s *Server) handleSharingExport(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.prepareInstalledPackageExport(r.Context(), r.PathValue("name"))
	if err != nil {
		writePackageExportError(w, err)
		return
	}
	defer snapshot.Close()
	snapshot.ServeHTTP(w, r)
}

// handleStoreIndex answers the store base URL with a small human-friendly
// descriptor. The public catalog is mounted at /api/v1/store.
func (s *Server) handleStoreIndex(w http.ResponseWriter, r *http.Request) {
	shared := 0
	enabled := s.sharingEnabled()
	if enabled {
		// Counted from the cached list rather than a fresh ListProducts(true):
		// the scan walks every product's channels and releases, which costs
		// seconds on a network share, and this descriptor is fetched by a
		// browser that is waiting. Products carry Shared, so the public subset
		// is a filter, not a second scan.
		if products, err := s.cachedProducts(); err == nil {
			for _, product := range products {
				if product.Shared {
					shared++
				}
			}
		}
	}
	const mount = "/api/v1/store"
	jsonOK(w, map[string]interface{}{
		"service":      "multidex-store",
		"enabled":      enabled,
		"shared_count": shared,
		"catalog_url":  requestBaseURL(r) + mount + "/products",
		"endpoints": map[string]string{
			"products": mount + "/products",
			"releases": mount + "/{product}/releases",
			"download": mount + "/{product}/download/{version}/{filename}",
		},
		"hint": "Enable 'Allow app sharing' and toggle apps as shared for them to appear here.",
	})
}

func (s *Server) handleStoreProducts(w http.ResponseWriter, r *http.Request) {
	if !s.sharingEnabled() {
		jsonOK(w, map[string]interface{}{"products": []qboxstore.Product{}})
		return
	}
	// The peer's declared capabilities decide which package formats it sees.
	s.store.ServeProductsRequest(w, r, true)
}

func (s *Server) handleStoreReleases(w http.ResponseWriter, r *http.Request) {
	product := r.PathValue("product")
	if !s.sharingEnabled() {
		if !qboxstore.ValidName(product) {
			jsonErr(w, fmt.Sprintf("invalid product name %q", product), http.StatusBadRequest)
			return
		}
		jsonOK(w, map[string]interface{}{
			"product":  product,
			"releases": []qboxstore.Release{},
		})
		return
	}
	s.store.ServeReleases(w, r, product, true, "/api/v1/store", r.URL.Query().Get("channel"))
}

func (s *Server) handleStoreDownload(w http.ResponseWriter, r *http.Request) {
	if !s.sharingEnabled() {
		jsonErr(w, "dex sharing is disabled", http.StatusForbidden)
		return
	}
	s.store.ServeDownload(w, r, r.PathValue("product"), r.PathValue("version"), r.PathValue("filename"), true)
}

func (s *Server) handleRemoteCatalog(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"base_url"`
		Channel string `json:"channel,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	baseURL, err := normalizeStoreURL(firstNonEmpty(body.BaseURL, s.defaultStoreURL()))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}

	selection := storeCapabilityQuery(body.Channel, false)
	if _, err := qboxstore.ParseClientCapabilities(selection); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	channelQuery := "?" + selection.Encode()

	// Accept a bare domain: a dedicated qbox-store or catalog proxy can serve
	// the catalog at the root, while a directly reached Multidex instance
	// serves it under /api/v1/store. Resolve which one this host is so the user
	// never has to know the path.
	var productsResp struct {
		Products []qboxstore.Product `json:"products"`
	}
	baseURL, err = s.resolveStoreBase(r.Context(), baseURL, channelQuery, &productsResp)
	if err != nil {
		jsonErr(w, "fetch products: "+err.Error(), http.StatusBadGateway)
		return
	}

	// /products and /{product}/releases are unsigned even on the official
	// mirror, so for the pinned host they are only believed as far as its signed
	// snapshot backs them. Failing here is deliberate: falling back to
	// unattested metadata would hand the package list and the digests — the sole
	// integrity check on the .qbox that follows — back to whoever holds the
	// mirror.
	var attested *storeAttestation
	if requireStoreAttestation(baseURL) {
		attested, err = s.fetchStoreAttestationForSelection(r.Context(), baseURL, selection)
		if err != nil {
			jsonErr(w, "verify store catalog: "+err.Error(), http.StatusBadGateway)
			return
		}
	}

	authenticatedMetadata := s.signedStoreMetadata(r.Context(), baseURL, selection)
	remoteProducts := make([]storeProductView, 0, len(productsResp.Products))
	for _, product := range productsResp.Products {
		// A product the snapshot never mentions was injected into the list. The
		// reverse is fine: the snapshot spans every channel, the list may be
		// filtered to one.
		if attested != nil && !attested.hasProduct(product.Name) {
			jsonErr(w, "verify store catalog: the signed snapshot does not list "+product.Name, http.StatusBadGateway)
			return
		}
		var releasesResp struct {
			Releases []qboxstore.Release `json:"releases"`
		}
		releasesURL := baseURL + "/" + url.PathEscape(product.Name) + "/releases" + channelQuery
		if err := fetchJSON(r.Context(), releasesURL, &releasesResp, s.cfg.AllowLoopbackStore); err != nil {
			// Losing a release list hides an app; it cannot forge one. Keep the
			// existing degrade-and-log so one flaky product does not blank the
			// whole store page.
			log.Printf("remote catalog: could not fetch %s releases: %v", product.Name, err)
		}
		// Inspect all newest-first candidates before choosing the latest known
		// compatible release. An incompatible newest target must not hide an
		// older usable archive; legacy unknown remains a visible fallback.
		latest := releasesResp.Releases
		// Do not pass the store's advertised URL through blindly. A hosted
		// qbox-store may advertise its internal reverse-proxy mount, while a
		// Multidex peer is mounted under /api/v1/store. The base above is the one
		// we actually resolved and fetched successfully, so make the install
		// URL part of the server contract instead of asking the browser to
		// reconstruct it independently.
		for i := range latest {
			if attested != nil {
				if err := attested.checkRelease(product.Name, latest[i].Version, latest[i].Sha256); err != nil {
					jsonErr(w, "verify store catalog: "+err.Error(), http.StatusBadGateway)
					return
				}
			}
			latest[i].DownloadURL = remoteReleaseDownloadURL(baseURL, product.Name, latest[i])
		}
		projected := make([]storeReleaseView, 0, len(latest))
		for _, release := range latest {
			verified, ok := authenticatedMetadata[product.Name+"\x00"+release.Version+"\x00"+strings.ToLower(release.Sha256)]
			if ok {
				verified.DownloadURL = release.DownloadURL
				release = verified
			}
			release.DownloadURL = selectionDownloadURL(release.DownloadURL, selection, release.FormatVersion == "2.0" || release.Compatibility != nil && len(release.Compatibility.Targets) > 0)
			projected = append(projected, s.projectStoreRelease(r.Context(), release, ok))
		}
		projected = latestStoreCandidate(projected)
		if len(projected) > 0 {
			selected := projected[0].Release
			product.Version, product.FormatVersion, product.Compatibility, product.Source = selected.Version, selected.FormatVersion, selected.Compatibility, selected.Source
			product.Requirements, product.Admission, product.Runtime, product.Platforms = selected.Requirements, selected.Admission, selected.Runtime, selected.Platforms
		}
		remoteProducts = append(remoteProducts, storeProductView{
			Product:  product,
			Releases: projected,
		})
	}

	jsonOK(w, map[string]interface{}{
		"base_url": baseURL,
		"channel":  body.Channel,
		"attested": attested != nil,
		"products": remoteProducts,
	})
}

// resolveStoreBase finds the catalog root for a user-supplied store address by
// trying the base as given, then the /api/v1/store mount a Multidex instance
// exposes. The first candidate whose /products answers wins and is returned so
// the caller reuses it for the per-product release lookups; products decode
// into out. When no candidate answers, the base-as-given error is returned so
// the message points at the address the user actually typed.
func (s *Server) resolveStoreBase(ctx context.Context, base, channelQuery string, out interface{}) (string, error) {
	// Accept a pasted catalog URL too, not just a base: drop a trailing
	// /products so "<host>/api/v1/store/products" and "<host>/products" collapse
	// to their base before the candidates are formed.
	base = strings.TrimSuffix(base, "/products")
	candidates := []string{base}
	if !strings.HasSuffix(base, "/api/v1/store") {
		candidates = append(candidates, base+"/api/v1/store")
	}
	var firstErr error
	for _, candidate := range candidates {
		if err := fetchJSON(ctx, candidate+"/products"+channelQuery, out, s.cfg.AllowLoopbackStore); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return candidate, nil
	}
	return base, firstErr
}

// remoteReleaseDownloadURL returns a download endpoint rooted at the catalog
// base that resolveStoreBase already proved reachable. It therefore works for
// both dedicated stores (<domain>/<product>/download/...) and Multidex peers
// (<domain>/api/v1/store/<product>/download/...). Malformed legacy releases keep
// their advertised URL so the caller can still surface a useful server error.
func remoteReleaseDownloadURL(base, product string, release qboxstore.Release) string {
	if base == "" || product == "" || release.Version == "" || release.Filename == "" {
		return release.DownloadURL
	}
	downloadURL := strings.TrimRight(base, "/") + "/" + url.PathEscape(product) +
		"/download/" + url.PathEscape(release.Version) + "/" + url.PathEscape(release.Filename)
	if qboxstore.ValidChannel(release.Channel) {
		downloadURL += "?channel=" + url.QueryEscape(release.Channel)
	}
	return downloadURL
}

func (s *Server) handleInstallRemote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
		URL    string `json:"url"`
		// Sha256 is the digest the catalog advertised for this release; the
		// downloaded package must match it. Digest-less installs are refused so
		// this path is not the weaker one next to the p2p install, which has
		// always required a digest.
		Sha256 string `json:"sha256"`
		sourceDecision
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	downloaded, ok := s.downloadVerifiedRemotePackage(w, r, body.URL, body.Sha256, body.sourceDecision, true)
	if !ok {
		return
	}
	defer os.Remove(downloaded.Path)

	s.bus.Publish("sharing_install", map[string]interface{}{
		"url": body.URL, "phase": "installing", "pct": 100,
	})
	out, err := s.installDexPackageFromApprovedSourceWithExpectationContext(r.Context(), downloaded.Path, downloaded.Digest, downloaded.Signature, moduleInstallExpectation{requireNewerVersion: true, executionTarget: body.Target, expectedPackageDigest: downloaded.Digest})
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		if writeExecutionChoiceError(w, err) {
			return
		}
		log.Printf("Remote install of %q failed: %v", downloaded.URL, err)
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.publishInstall(out)
	resp := installResponse(out)
	resp["source_url"] = downloaded.URL
	resp["source"] = downloaded.Source
	jsonOK(w, resp)
}

type verifiedRemotePackage struct {
	URL       string
	Path      string
	Digest    string
	Channel   string
	Signature installer.SigResult
	Source    sourceIdentity
}

func (s *Server) downloadVerifiedRemotePackage(w http.ResponseWriter, r *http.Request, rawURL, expectedSha256 string, decision sourceDecision, keepTargetFilter bool) (verifiedRemotePackage, bool) {
	if strings.TrimSpace(expectedSha256) == "" {
		jsonErr(w, "the catalog did not advertise a sha256 digest for this release; refusing to proceed without an integrity check", http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	downloadURL, err := normalizeDownloadURL(rawURL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	sourceBase, err := sourceP2PBaseFromDownload(downloadURL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	sourceIdentity, err := s.fetchSourceIdentity(r.Context(), sourceBase)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return verifiedRemotePackage{}, false
	}
	channel := ""
	if parsed, parseErr := url.Parse(downloadURL); parseErr == nil {
		if ch := parsed.Query().Get("channel"); qboxstore.ValidChannel(ch) {
			channel = ch
		}
	}
	attestQuery := downloadCapabilityQuery(downloadURL)
	if !keepTargetFilter {
		if attestQuery == nil {
			attestQuery = storeCapabilityQuery(channel, false)
		} else {
			attestQuery.Del("target")
		}
	}
	attested, err := s.fetchSourceAttestationForSelection(r.Context(), sourceIdentity, attestQuery)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return verifiedRemotePackage{}, false
	}
	product, version, err := storeDownloadTarget(downloadURL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	if err := attested.checkRelease(product, version, expectedSha256); err != nil {
		jsonErr(w, "verify signed source snapshot: "+err.Error(), http.StatusBadGateway)
		return verifiedRemotePackage{}, false
	}
	s.bus.Publish("sharing_install", map[string]interface{}{
		"url": rawURL, "phase": "downloading", "received": int64(0), "total": int64(0), "pct": 0,
	})
	tmp, err := s.downloadDexProgress(r.Context(), downloadURL, func(received, total int64) {
		payload := map[string]interface{}{"url": rawURL, "phase": "downloading", "received": received, "total": total}
		if total > 0 {
			payload["pct"] = int(received * 100 / total)
		}
		s.bus.Publish("sharing_install", payload)
	})
	if err != nil {
		jsonErr(w, "download .qbox: "+err.Error(), http.StatusBadGateway)
		return verifiedRemotePackage{}, false
	}
	keepTemp := false
	defer func() {
		if !keepTemp {
			_ = os.Remove(tmp)
		}
	}()
	s.bus.Publish("sharing_install", map[string]interface{}{
		"url": rawURL, "phase": "verifying", "pct": 100,
	})
	if err := verifyFileSHA256(tmp, expectedSha256); err != nil {
		jsonErr(w, "package integrity check failed: "+err.Error(), http.StatusBadGateway)
		return verifiedRemotePackage{}, false
	}
	sigResult, err := inspectRemotePackageSignature(tmp)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	digest := strings.ToLower(strings.TrimSpace(expectedSha256))
	account, revErr := s.checkPublisherKeyNotRevoked(tmp, sigResult)
	if revErr != nil {
		jsonErr(w, revErr.Error(), http.StatusBadRequest)
		return verifiedRemotePackage{}, false
	}
	candidate := sourceCandidateFromSignature(digest, sigResult)
	if manifest, err := qboxstore.ReadManifest(tmp); err == nil {
		candidate.Name = manifest.Name
		candidate.Version = manifest.Version
	}
	candidate.AuthorAccount = accountView(account)
	source, ok := s.authorizeResolvedSourceInstall(w, sourceIdentity, candidate, decision)
	if !ok {
		return verifiedRemotePackage{}, false
	}
	keepTemp = true
	return verifiedRemotePackage{URL: downloadURL, Path: tmp, Digest: digest, Channel: channel, Signature: sigResult, Source: source}, true
}

// handlePullRemoteSource downloads and verifies a signed QBOX 2 package with
// included sources from an approved store into the local archive WITHOUT
// activating it, so the user can open it in editing to add support for this OS.
func (s *Server) handlePullRemoteSource(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		jsonErr(w, "application archive storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		URL    string `json:"url"`
		Sha256 string `json:"sha256"`
		sourceDecision
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	downloaded, ok := s.downloadVerifiedRemotePackage(w, r, body.URL, body.Sha256, body.sourceDecision, false)
	if !ok {
		return
	}
	defer os.Remove(downloaded.Path)

	manifest, err := installer.VerifyPackageContract(r.Context(), downloaded.Path)
	if err != nil {
		jsonErr(w, "verify package contract: "+err.Error(), http.StatusBadRequest)
		return
	}
	if manifest.FormatVersion != qdex.Version2 || manifest.Package == nil || manifest.Package.Source.Policy != "include" || len(manifest.Package.Source.Artifacts) == 0 {
		jsonErr(w, "This package does not include editable QBOX 2 sources needed to add OS support.", http.StatusBadRequest)
		return
	}
	if err := RequireStorageDir(s.multistorAppsDir()); err != nil {
		jsonErr(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	_, releaseOp, err := s.moduleOps.acquire(r.Context(), manifest.Name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOp()

	// The configuration mirrors the store's sharing flags (the share switch and
	// startup keep them equal, as installs rely on), so reading it keeps the
	// full store scan off this request path.
	s.cfgMu.Lock()
	wasShared := s.cfg.SharedApps[manifest.Name]
	s.cfgMu.Unlock()
	archiveArgs := []string{}
	if downloaded.Channel != "" {
		archiveArgs = append(archiveArgs, downloaded.Channel)
	}
	_, err = s.store.Archive(downloaded.Path, archiveArgs...)
	if err != nil {
		jsonErr(w, "archive source package: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !wasShared {
		_ = s.store.SetShared(manifest.Name, false)
	}
	s.invalidateProductCache(manifest.Name)
	if err := s.recordPulledSourceReceipt(downloaded.Digest, downloaded.Signature.AuthorKey, downloaded.Signature.Fingerprint, manifest.Name, manifest.Version); err != nil {
		jsonErr(w, "record pulled source receipt: "+err.Error(), http.StatusInternalServerError)
		return
	}
	targets := []string{}
	if manifest.Compatibility != nil {
		targets = append(targets, manifest.Compatibility.Targets...)
	}
	channel := downloaded.Channel
	if channel == "" {
		channel = "stable"
	}
	jsonOK(w, map[string]interface{}{
		"archived":     true,
		"app":          manifest.Name,
		"display_name": manifest.DisplayName,
		"version":      manifest.Version,
		"channel":      channel,
		"sha256":       downloaded.Digest,
		"targets":      targets,
		"source_url":   downloaded.URL,
		"source":       downloaded.Source,
	})
}

// Remote admission shares the mandatory package-signature boundary used by
// local installation. Source identity and publisher identity remain
// independent checks: approving a source never makes its package authors
// globally trusted.
func sourceCandidateFromSignature(sha256 string, result installer.SigResult) sourceCandidate {
	return sourceCandidate{
		SHA256:            strings.ToLower(strings.TrimSpace(sha256)),
		AuthorName:        result.AuthorName,
		AuthorPubkey:      result.AuthorKey,
		AuthorFingerprint: result.Fingerprint,
	}
}

func inspectRemotePackageSignature(path string) (installer.SigResult, error) {
	result, err := verifyRequiredPackageSignature(path)
	if err != nil {
		return result, fmt.Errorf("remote package signature check failed: %w", err)
	}
	return result, nil
}
