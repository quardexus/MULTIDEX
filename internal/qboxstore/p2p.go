// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// p2p.go implements the uniform peer-to-peer store protocol served identically
// by the standalone qbox-store binary and by Multidex itself. It is
// intentionally content-addressed: a peer fetches the shared
// catalog once, then pulls each package by its SHA-256 digest, so the same
// bytes verify the same way regardless of which peer served them.
package qboxstore

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/qsign"
)

// P2PBasePath is the URL namespace under which the peer-to-peer store protocol
// is mounted. Both the standalone qbox-store and Multidex expose it verbatim.
// It is deliberately separate from Dexus's internal /v1/p2p/* node endpoints.
const P2PBasePath = "/api/p2p/sharing"

// SnapshotTTL is how long a signed catalog snapshot stays valid. A peer that
// keeps serving an expired snapshot is rejected, which bounds freeze attacks.
const SnapshotTTL = time.Hour

// Snapshot is a signed, expiring summary of the whole shared catalog. It lets a
// peer detect a frozen or partially-stripped catalog: the signature covers
// every product and digest at once, and the expiry bounds staleness.
type Snapshot struct {
	Protocol    string                     `json:"protocol"`
	Version     int                        `json:"version"`
	GeneratedAt time.Time                  `json:"generated_at"`
	ExpiresAt   time.Time                  `json:"expires_at"`
	Products    map[string]SnapshotProduct `json:"products"`
	Selection   *ClientCapabilities        `json:"selection,omitempty"`
}

// SnapshotProduct summarizes one product: its latest version and the digest of
// every archived release, keyed by version.
type SnapshotProduct struct {
	Latest   string            `json:"latest"`
	Releases map[string]string `json:"releases"` // version -> sha256
}

// CatalogProduct is a product together with its releases, returned in one shot
// by the catalog endpoint so a peer needs a single round-trip. Each release's
// DownloadURL points at the content-addressed blob endpoint.
type CatalogProduct struct {
	Product
	Releases []Release `json:"releases"`
}

// Catalog returns shared products with their releases. baseURL is the external
// P2P base (…/v1/p2p); release download URLs are rewritten to its blob endpoint.
func (s *Store) Catalog(publicOnly bool, baseURL, channel string) ([]CatalogProduct, error) {
	products, err := s.ListProducts(publicOnly, channel)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(baseURL, "/")
	out := make([]CatalogProduct, 0, len(products))
	for _, product := range products {
		releases, err := s.ListReleases(product.Name, publicOnly, base, channel)
		if err != nil {
			return nil, err
		}
		for i := range releases {
			if releases[i].Sha256 != "" {
				releases[i].DownloadURL = base + "/blob/" + releases[i].Sha256
			}
		}
		out = append(out, CatalogProduct{Product: product, Releases: releases})
	}
	return out, nil
}

// FindBlobBySHA256 locates the archived .qbox whose digest matches sha. When
// publicOnly is set, only shared products are searched.
func (s *Store) FindBlobBySHA256(sha string, publicOnly bool) (string, error) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if _, err := hex.DecodeString(sha); len(sha) != 64 || err != nil {
		return "", errors.New("invalid sha256")
	}
	metadata, err := s.loadMetadata()
	if err != nil {
		return "", err
	}
	var found string
	err = s.walkCatalogArchives(func(path, name, version, channel string) error {
		if publicOnly && !metadata.Apps[name].Shared {
			return nil
		}
		if strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) != name+"-"+version {
			return nil
		}
		// Content-addressed reads are exact bytes, not a compatibility claim.
		// This also permits fetching an unknown envelope for manual inspection.
		_, _, digest, err := inspectStableArchive(path, false)
		if err != nil {
			return nil
		}
		if digest == sha {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found != "" {
		return found, nil
	}
	return "", errors.New("blob not found")
}

// ServeP2PCatalog writes the shared catalog (products with releases). When
// signer is non-nil the response body is signed so a peer can authenticate it.
func (s *Store) ServeP2PCatalog(w http.ResponseWriter, r *http.Request, publicOnly bool, channel string, signer *qsign.Identity) {
	if channel != "" && !ValidChannel(channel) {
		writeJSONError(w, fmt.Sprintf("invalid channel %q", channel), http.StatusBadRequest)
		return
	}
	base := requestBaseURL(r, P2PBasePath)
	c, err := requestCapabilities(r)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if c.Channel != "" && c.Channel != channel {
		writeJSONError(w, "conflicting channel", http.StatusBadRequest)
		return
	}
	c.Channel = channel
	catalog, err := s.CompatibleCatalog(publicOnly, base, c)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	response := map[string]interface{}{
		"protocol": "dexus.p2p.store",
		"version":  1,
		"products": catalog,
	}
	if c.Negotiated {
		response["selection"] = c
	}
	writeSignedJSON(w, r, signer, response)
}

func (s *Store) CompatibleCatalog(publicOnly bool, baseURL string, c ClientCapabilities) ([]CatalogProduct, error) {
	scan := s.listReleasesInternal
	if publicOnly {
		scan = s.listPublicReleasesInternal
	}
	result, err := s.compatibleInventory(publicOnly, c, scan)
	if err != nil {
		return nil, err
	}
	for _, product := range result {
		releases := product.Releases
		for i := range releases {
			if releases[i].Sha256 != "" {
				releases[i].DownloadURL = strings.TrimRight(baseURL, "/") + "/blob/" + releases[i].Sha256
			}
		}
	}
	return result, nil
}

// BuildSnapshot assembles a signed-catalog snapshot valid for SnapshotTTL.
func (s *Store) BuildSnapshot(publicOnly bool, now time.Time) (Snapshot, error) {
	products, err := s.ListProducts(publicOnly)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{
		Protocol:    "dexus.p2p.store",
		Version:     1,
		GeneratedAt: now.UTC(),
		ExpiresAt:   now.UTC().Add(SnapshotTTL),
		Products:    make(map[string]SnapshotProduct, len(products)),
	}
	for _, product := range products {
		releases, err := s.ListReleases(product.Name, publicOnly, "")
		if err != nil {
			return Snapshot{}, err
		}
		versions := make(map[string]string, len(releases))
		for _, rel := range releases {
			if _, exists := versions[rel.Version]; !exists {
				versions[rel.Version] = rel.Sha256
			}
		}
		snap.Products[product.Name] = SnapshotProduct{Latest: product.Version, Releases: versions}
	}
	return snap, nil
}

// ServeP2PSnapshot writes the signed catalog snapshot.
func (s *Store) ServeP2PSnapshot(w http.ResponseWriter, r *http.Request, publicOnly bool, signer *qsign.Identity) {
	c, err := requestCapabilities(r)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	snap, err := s.BuildCompatibleSnapshot(publicOnly, time.Now(), c)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeSignedJSON(w, r, signer, snap)
}

func (s *Store) BuildCompatibleSnapshot(publicOnly bool, now time.Time, c ClientCapabilities) (Snapshot, error) {
	catalog, err := s.CompatibleCatalog(publicOnly, "", c)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Protocol: "dexus.p2p.store", Version: 1, GeneratedAt: now.UTC(),
		ExpiresAt: now.UTC().Add(SnapshotTTL), Products: make(map[string]SnapshotProduct, len(catalog))}
	if c.Negotiated {
		snapshot.Selection = &c
	}
	for _, product := range catalog {
		versions := make(map[string]string, len(product.Releases))
		for _, release := range product.Releases {
			if _, exists := versions[release.Version]; !exists {
				versions[release.Version] = release.Sha256
			}
		}
		snapshot.Products[product.Name] = SnapshotProduct{Latest: product.Version, Releases: versions}
	}
	return snapshot, nil
}

// ServeP2PBlob streams the archived .qbox identified by its SHA-256 digest. The
// blob itself is not signed: it is content-addressed, so the digest advertised
// in the signed catalog is already its integrity proof.
func (s *Store) ServeP2PBlob(w http.ResponseWriter, r *http.Request, sha string, publicOnly bool) {
	path, err := s.FindBlobBySHA256(sha, publicOnly)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusNotFound)
		return
	}
	downloadName := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) + qdex.Extension
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadName}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.serveArchive(w, r, path)
}

// ServeIdentity advertises the signer's public identity, signed by that same
// key so a peer can confirm the responder actually holds the private key.
func ServeIdentity(w http.ResponseWriter, r *http.Request, signer *qsign.Identity, name string) {
	if signer == nil {
		writeJSONError(w, "this store has no signing identity", http.StatusNotImplemented)
		return
	}
	writeSignedJSON(w, r, signer, map[string]interface{}{
		"protocol":    "dexus.p2p.store",
		"name":        name,
		"pubkey":      signer.PublicString(),
		"fingerprint": signer.Fingerprint(),
	})
}

// writeSignedJSON marshals v and, when signer is set, attaches detached
// signature headers over the exact bytes written.
func writeSignedJSON(w http.ResponseWriter, r *http.Request, signer *qsign.Identity, v interface{}) {
	body, err := json.Marshal(v)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if signer != nil {
		pub, ts, sig := signer.SignBody(r.URL.Path, body, time.Now())
		w.Header().Set(qsign.HeaderPubkey, pub)
		w.Header().Set(qsign.HeaderTimestamp, ts)
		w.Header().Set(qsign.HeaderSignature, sig)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
