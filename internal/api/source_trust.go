// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// source_trust.go keeps device-local trust decisions for distribution-source
// signing keys. A source URL is metadata only: every decision is made against
// the complete Ed25519 public key and its derived fingerprint.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qsign"
)

const (
	sourceActionInstallOnce     = "install_once"
	sourceActionTrustAndInstall = "trust_and_install"
)

// trustedSource is deliberately distinct from trustedAuthor: this key signs
// store responses, while the package publisher independently signs the .qbox.
// Mixing the identities would make trusting a transport silently trust every
// author it happens to distribute.
type trustedSource struct {
	Name        string    `json:"name,omitempty"`
	Pubkey      string    `json:"pubkey"`
	Fingerprint string    `json:"fingerprint"`
	URLs        []string  `json:"urls,omitempty"`
	AddedAt     time.Time `json:"added_at"`
}

type sourceFile struct {
	Sources []trustedSource `json:"sources"`
}

// sourceRegistry lives next to identity.json in the device's local data dir.
// It is not part of package/store metadata and is never shared by the P2P API.
type sourceRegistry struct {
	path string
	mu   sync.Mutex
}

func newSourceRegistry(path string) *sourceRegistry { return &sourceRegistry{path: path} }

func validTrustedSource(source trustedSource) bool {
	pk, err := qsign.ParsePublic(source.Pubkey)
	return err == nil && source.Fingerprint == qsign.Fingerprint(pk)
}

// load returns the registry for reading; one that cannot be read trusts no
// source.
func (r *sourceRegistry) load() []trustedSource {
	sources, _ := r.loadForChange()
	return sources
}

// loadForChange returns the registry for a change. A registry file that
// cannot be read, or holds an invalid record, is never rewritten with a
// fresh list: the change refuses.
func (r *sourceRegistry) loadForChange() ([]trustedSource, error) {
	if r == nil {
		return nil, nil
	}
	var file sourceFile
	if err := readTrustRegistry(r.path, &file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, trustRegistryUnreadable(r.path, err)
	}
	if err := validateTrustedSources(file.Sources); err != nil {
		return nil, trustRegistryUnreadable(r.path, err)
	}
	return append(make([]trustedSource, 0, len(file.Sources)), file.Sources...), nil
}

// validateTrustedSources is the record contract shared by load and add. One
// invalid record makes load distrust every source, so add must never persist
// a record that load would reject: the next save would rewrite the file
// without the other trusted sources. A store controls its advertised name.
func validateTrustedSources(sources []trustedSource) error {
	if len(sources) > 4096 {
		return errors.New("too many trusted sources")
	}
	for _, source := range sources {
		if !validTrustedSource(source) {
			return errors.New("source key and fingerprint do not match")
		}
		if len(source.Name) > 256 || len(source.URLs) > 32 {
			return errors.New("trusted source name or address list is too long")
		}
		for _, rawURL := range source.URLs {
			if len(rawURL) > 4096 {
				return errors.New("trusted source address is too long")
			}
		}
	}
	return nil
}

func (r *sourceRegistry) save(sources []trustedSource) error {
	if r == nil {
		return errors.New("source trust registry is unavailable")
	}
	data, err := json.MarshalIndent(sourceFile{Sources: sources}, "", "  ")
	if err != nil {
		return err
	}
	return writeTrustRegistryAtomically(r.path, data)
}

func (r *sourceRegistry) list() []trustedSource {
	if r == nil {
		return []trustedSource{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sources := r.load()
	if sources == nil {
		return []trustedSource{}
	}
	return sources
}

// trusted requires both the complete key and its fingerprint. URLs never
// participate in this decision; they are retained only to explain a later key
// change to the user.
func (r *sourceRegistry) trusted(fingerprint, pubkey string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, source := range r.load() {
		if source.Fingerprint == fingerprint && source.Pubkey == pubkey {
			return true
		}
	}
	return false
}

func (r *sourceRegistry) keyChangedAt(sourceURL, pubkey string) bool {
	if r == nil || sourceURL == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, source := range r.load() {
		if source.Pubkey == pubkey {
			continue
		}
		for _, knownURL := range source.URLs {
			if knownURL == sourceURL {
				return true
			}
		}
	}
	return false
}

func (r *sourceRegistry) add(source trustedSource) error {
	if r == nil {
		return errors.New("source trust registry is unavailable")
	}
	if !validTrustedSource(source) {
		return errors.New("source key and fingerprint do not match")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sources, err := r.loadForChange()
	if err != nil {
		return err
	}
	for i, known := range sources {
		if known.Pubkey == source.Pubkey && known.Fingerprint == source.Fingerprint {
			if source.Name != "" {
				sources[i].Name = source.Name
			}
			for _, candidate := range source.URLs {
				seen := false
				for _, existing := range sources[i].URLs {
					if candidate == existing {
						seen = true
						break
					}
				}
				if !seen {
					sources[i].URLs = append(sources[i].URLs, candidate)
				}
			}
			if err := validateTrustedSources(sources); err != nil {
				return err
			}
			return r.save(sources)
		}
	}
	sources = append(sources, source)
	if err := validateTrustedSources(sources); err != nil {
		return err
	}
	return r.save(sources)
}

func (r *sourceRegistry) remove(fingerprint string) error {
	if r == nil {
		return errors.New("source trust registry is unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sources, err := r.loadForChange()
	if err != nil {
		return err
	}
	out := sources[:0]
	for _, source := range sources {
		if source.Fingerprint != fingerprint {
			out = append(out, source)
		}
	}
	return r.save(out)
}

type sourceIdentity struct {
	Name        string `json:"name,omitempty"`
	Pubkey      string `json:"pubkey"`
	Fingerprint string `json:"fingerprint"`
	BaseURL     string `json:"base_url"`
	Signed      bool   `json:"signed"`
	Trusted     bool   `json:"trusted"`
	Official    bool   `json:"official,omitempty"`
	LocalDevice bool   `json:"local_device,omitempty"`
	KeyChanged  bool   `json:"key_changed,omitempty"`
}

type sourceDecision struct {
	Action          string `json:"source_action"`
	Pubkey          string `json:"source_pubkey"`
	Fingerprint     string `json:"source_fingerprint"`
	CandidateSHA256 string `json:"source_candidate_sha256"`
}

// sourceCandidate is the package identity shown to the user after the
// candidate bytes and publisher signature have already passed verification.
// It deliberately carries both the source-attested artifact digest and the
// stable publisher key identity; neither a source label nor an author name is
// an authority-bearing value.
type sourceCandidate struct {
	SHA256            string `json:"sha256"`
	AuthorName        string `json:"author_name"`
	AuthorPubkey      string `json:"author_pubkey"`
	AuthorFingerprint string `json:"author_fingerprint"`
	// AuthorAccount names the publisher's Quardexus ID account when the
	// package carries a valid attestation of its key (display only).
	AuthorAccount *publisherAccountView `json:"author_account,omitempty"`
}

func validSourceCandidate(candidate sourceCandidate) bool {
	digest := strings.ToLower(strings.TrimSpace(candidate.SHA256))
	if len(digest) != 64 {
		return false
	}
	for _, char := range digest {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	pubkey, err := qsign.ParsePublic(candidate.AuthorPubkey)
	return err == nil && candidate.AuthorFingerprint == qsign.Fingerprint(pubkey)
}

// sourceP2PBaseFromDownload derives the signing-identity endpoint from the
// already-normalized catalog download URL. It supports root stores, stores
// under a path prefix, and Multidex's /api/v1/store mount.
func sourceP2PBaseFromDownload(downloadURL string) (string, error) {
	parsed, err := parseHTTPURL(downloadURL)
	if err != nil {
		return "", err
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(segments) < 4 || segments[len(segments)-3] != "download" {
		return "", errors.New("download URL is not a store release path")
	}
	prefix := segments[:len(segments)-4]
	p2pPath := qboxstore.P2PBasePath
	if len(prefix) >= 3 && prefix[len(prefix)-3] == "api" && (prefix[len(prefix)-2] == "v1" || prefix[len(prefix)-2] == "v1.0") && prefix[len(prefix)-1] == "store" {
		prefix = prefix[:len(prefix)-3]
		p2pPath = apiV1 + "/p2p/sharing"
	}
	if len(prefix) >= 2 && prefix[len(prefix)-2] == "api" && prefix[len(prefix)-1] == "store" {
		prefix = prefix[:len(prefix)-2]
	}
	mount := ""
	if len(prefix) > 0 {
		mount = "/" + strings.Join(prefix, "/")
	}
	parsed.Path = strings.TrimRight(mount, "/") + p2pPath
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

// fetchSourceIdentity proves possession of the source signing key by verifying
// a self-signed identity document. The advertised key, signature header and
// derived fingerprint must all agree.
func (s *Server) fetchSourceIdentity(ctx context.Context, base string) (sourceIdentity, error) {
	base, err := normalizeP2PBaseURL(base)
	if err != nil {
		return sourceIdentity{}, err
	}
	raw, hdr, err := fetchSigned(ctx, base+"/identity", s.cfg.AllowLoopbackStore)
	if err != nil {
		return sourceIdentity{}, fmt.Errorf("fetch source identity: %w", err)
	}
	var advertised struct {
		Protocol    string `json:"protocol"`
		Name        string `json:"name"`
		Pubkey      string `json:"pubkey"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(raw, &advertised); err != nil {
		return sourceIdentity{}, fmt.Errorf("decode source identity: %w", err)
	}
	if advertised.Protocol != "dexus.p2p.store" {
		return sourceIdentity{}, fmt.Errorf("unexpected source protocol %q", advertised.Protocol)
	}
	pub := hdr.Get(qsign.HeaderPubkey)
	sig := hdr.Get(qsign.HeaderSignature)
	if pub == "" || sig == "" {
		return sourceIdentity{}, errors.New("source identity is not signed")
	}
	if pub != advertised.Pubkey {
		return sourceIdentity{}, errors.New("source identity signer does not match its advertised key")
	}
	signedPath, err := urlPath(base + "/identity")
	if err != nil {
		return sourceIdentity{}, err
	}
	if _, err := qsign.VerifyBody(pub, signedPath, hdr.Get(qsign.HeaderTimestamp), sig, raw, time.Now()); err != nil {
		return sourceIdentity{}, fmt.Errorf("verify source identity: %w", err)
	}
	if err := enforceStorePin(base, pub); err != nil {
		return sourceIdentity{}, err
	}
	pk, err := qsign.ParsePublic(pub)
	if err != nil {
		return sourceIdentity{}, fmt.Errorf("bad source key: %w", err)
	}
	fingerprint := qsign.Fingerprint(pk)
	if advertised.Fingerprint != fingerprint {
		return sourceIdentity{}, errors.New("source identity fingerprint does not match its public key")
	}
	official := isPinnedStoreSigner(base, pub)
	localDevice := s.identity != nil && pub == s.identity.PublicString() && fingerprint == s.identity.Fingerprint()
	trusted := official || localDevice || s.sources.trusted(fingerprint, pub)
	if !trusted && s.peers != nil {
		trusted = s.peers.trusted(fingerprint, pub)
	}
	return sourceIdentity{
		Name:        advertised.Name,
		Pubkey:      pub,
		Fingerprint: fingerprint,
		BaseURL:     base,
		Signed:      true,
		Trusted:     trusted,
		Official:    official,
		LocalDevice: localDevice,
		KeyChanged:  !trusted && s.sources.keyChangedAt(base, pub),
	}, nil
}

// fetchSourceAttestation binds the package metadata to the same full key that
// signed the identity. A self-signed identity alone would be insufficient: an
// intermediary could forward that small response, then rewrite the unsigned
// catalog digest and package download that follow.
func (s *Server) fetchSourceAttestation(ctx context.Context, identity sourceIdentity) (*storeAttestation, error) {
	return s.fetchSourceAttestationForSelection(ctx, identity, nil)
}

func (s *Server) fetchSourceAttestationForSelection(ctx context.Context, identity sourceIdentity, selection url.Values) (*storeAttestation, error) {
	endpoint := identity.BaseURL + "/snapshot"
	if len(selection) > 0 {
		endpoint += "?" + selection.Encode()
	}
	raw, hdr, err := fetchSigned(ctx, endpoint, s.cfg.AllowLoopbackStore)
	if err != nil {
		return nil, fmt.Errorf("fetch signed source snapshot: %w", err)
	}
	if hdr.Get(qsign.HeaderPubkey) != identity.Pubkey {
		return nil, errors.New("source snapshot signer does not match its verified identity key")
	}
	signedPath, err := urlPath(identity.BaseURL + "/snapshot")
	if err != nil {
		return nil, err
	}
	if _, err := qsign.VerifyBody(
		identity.Pubkey, signedPath, hdr.Get(qsign.HeaderTimestamp),
		hdr.Get(qsign.HeaderSignature), raw, time.Now(),
	); err != nil {
		return nil, fmt.Errorf("verify source snapshot: %w", err)
	}
	if err := enforceStorePin(identity.BaseURL, identity.Pubkey); err != nil {
		return nil, err
	}
	var snapshot qboxstore.Snapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("decode source snapshot: %w", err)
	}
	if err := checkStoreSelection(selection, snapshot.Selection); err != nil {
		return nil, err
	}
	if snapshot.ExpiresAt.IsZero() || time.Now().After(snapshot.ExpiresAt) {
		return nil, errors.New("source snapshot is missing or past its expiry")
	}
	attestation := &storeAttestation{products: make(map[string]map[string]string, len(snapshot.Products))}
	for name, product := range snapshot.Products {
		versions := make(map[string]string, len(product.Releases))
		for version, digest := range product.Releases {
			versions[version] = strings.ToLower(strings.TrimSpace(digest))
		}
		attestation.products[name] = versions
	}
	return attestation, nil
}

// authorizeResolvedSourceInstall is the user-decision half of candidate
// admission. Callers first verify a fresh source identity, a snapshot signed
// by that same key, the downloaded digest, and the package publisher
// signature. A retry is bound to the exact source key and candidate digest
// shown in the dialog; source rotation or different candidate bytes produce a
// fresh prompt instead of inheriting the earlier choice.
func (s *Server) authorizeResolvedSourceInstall(w http.ResponseWriter, identity sourceIdentity, candidate sourceCandidate, decision sourceDecision) (sourceIdentity, bool) {
	if !validSourceCandidate(candidate) {
		jsonErr(w, "verified candidate identity is incomplete", http.StatusBadRequest)
		return sourceIdentity{}, false
	}
	if identity.Trusted {
		return identity, true
	}

	decisionMatches := decision.Pubkey == identity.Pubkey &&
		decision.Fingerprint == identity.Fingerprint &&
		strings.EqualFold(strings.TrimSpace(decision.CandidateSHA256), candidate.SHA256)
	switch decision.Action {
	case sourceActionInstallOnce:
		if decisionMatches {
			return identity, true
		}
	case sourceActionTrustAndInstall:
		if decisionMatches {
			if err := s.sources.add(trustedSource{
				Name:        identity.Name,
				Pubkey:      identity.Pubkey,
				Fingerprint: identity.Fingerprint,
				URLs:        []string{identity.BaseURL},
				AddedAt:     time.Now().UTC(),
			}); err != nil {
				jsonErr(w, "save source trust: "+err.Error(), http.StatusInternalServerError)
				return sourceIdentity{}, false
			}
			identity.Trusted = true
			return identity, true
		}
	case "":
		// First request: fall through to the structured prompt response.
	default:
		jsonErr(w, "source_action must be install_once or trust_and_install", http.StatusBadRequest)
		return sourceIdentity{}, false
	}

	jsonStatus(w, http.StatusPreconditionRequired, map[string]interface{}{
		"error":      "this source is not allowed on this device",
		"code":       "source_trust_required",
		"source":     identity,
		"candidate":  candidate,
		"disclaimer": "This package will have the full rights of your user account. A signature proves source identity and package integrity, not that the software is safe.",
		"actions":    []string{"cancel", sourceActionInstallOnce, sourceActionTrustAndInstall},
	})
	return sourceIdentity{}, false
}

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	sources := make([]map[string]interface{}, 0)
	if pin := builtinStorePin(); pin != nil {
		sources = append(sources, map[string]interface{}{
			"name": "Quardexus official store", "pubkey": pin.Pubkey,
			"fingerprint": pin.Fingerprint, "official": true, "removable": false,
		})
	}
	if s.identity != nil {
		sources = append(sources, map[string]interface{}{
			"name": s.peerName(), "pubkey": s.identity.PublicString(),
			"fingerprint": s.identity.Fingerprint(), "local_device": true, "removable": false,
		})
	}
	for _, source := range s.sources.list() {
		sources = append(sources, map[string]interface{}{
			"name": source.Name, "pubkey": source.Pubkey, "fingerprint": source.Fingerprint,
			"urls": source.URLs, "added_at": source.AddedAt, "removable": true,
		})
	}
	jsonOK(w, map[string]interface{}{"sources": sources, "device_local": true})
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	fingerprint, err := url.PathUnescape(r.PathValue("fingerprint"))
	if err != nil || strings.TrimSpace(fingerprint) == "" {
		jsonErr(w, "source fingerprint is required", http.StatusBadRequest)
		return
	}
	if pin := builtinStorePin(); pin != nil && fingerprint == pin.Fingerprint {
		jsonErr(w, "the built-in official source cannot be removed", http.StatusForbidden)
		return
	}
	if s.identity != nil && fingerprint == s.identity.Fingerprint() {
		jsonErr(w, "this device's local source identity cannot be removed", http.StatusForbidden)
		return
	}
	if err := s.sources.remove(fingerprint); err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Installed generations are intentionally untouched. The decision controls
	// only later install/update admission.
	jsonOK(w, map[string]string{"status": "removed"})
}
