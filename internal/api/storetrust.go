// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// storetrust.go authenticates what the official store mirror serves. The mirror
// signs only its P2P endpoints (identity, catalog, snapshot); its
// /products and /{product}/releases routes carry no signature at all, so on
// their own they leave both the package list and the advertised sha256 digests
// in the hands of whoever controls the mirror — and that digest is the only
// integrity check a .qbox download gets. Unsigned metadata from the pinned host
// is therefore accepted only when the host's signed snapshot attests to it.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qsign"
)

// pinnedStoreHost is the host whose catalog must be attested, mirroring
// selfupdate.TrustedHost for the update channel. It is a var rather than a
// const only so a test can retarget it at a loopback stub; nothing at runtime
// writes it.
var pinnedStoreHost = "multidex.quardexus.com"

// builtinStoreKey is the mirror's response-signing public key, injected into
// release builds via -ldflags exactly like builtinAuthorKey and
// selfupdate.trustedPublicKey (see release.js). Raw Ed25519 in unpadded
// base64url — the encoding the X-Qdex-Pubkey header carries.
var builtinStoreKey string

var builtinStoreNoticeOnce sync.Once

// storePin is the compiled-in mirror key. Both halves are compared against a
// response's signer, so a fingerprint collision alone cannot pass.
type storePin struct {
	Pubkey      string
	Fingerprint string
}

// builtinStorePin returns the compiled-in mirror key, or nil when this build
// carries none (a plain `go build`; release.js exits without it).
//
// A missing pin does NOT waive attestation: the snapshot must still verify
// against the key it advertises, which already defeats a proxy that strips the
// signature headers or rewrites the body. Only the stronger guarantee — that
// the signer is the vendor and not a substituted key — is unavailable, and
// making that fatal would stop every developer build from reaching the public
// store rather than closing a hole.
func builtinStorePin() *storePin {
	key := strings.TrimSpace(builtinStoreKey)
	if key == "" {
		builtinStoreNoticeOnce.Do(func() {
			log.Printf("Notice: this build carries no built-in store key — the official catalog is still required to carry a valid self-signature, but its signer is not pinned")
		})
		return nil
	}
	pk, err := qsign.ParsePublic(key)
	if err != nil {
		builtinStoreNoticeOnce.Do(func() {
			log.Printf("Warning: built-in store key is unusable (%v) — ignoring it", err)
		})
		return nil
	}
	return &storePin{Pubkey: key, Fingerprint: qsign.Fingerprint(pk)}
}

// isPinnedStoreURL reports whether raw addresses the official mirror.
func isPinnedStoreURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), pinnedStoreHost)
}

// enforceStorePin rejects a response from the official mirror that is signed by
// anything other than the compiled-in key. Every other host — a self-hosted
// store, a LAN peer, the local dev stand — signs with a key this build cannot
// know, so their trust stays with the paired-peer registry.
func enforceStorePin(baseURL, pubkey string) error {
	if !isPinnedStoreURL(baseURL) {
		return nil
	}
	pin := builtinStorePin()
	if pin == nil {
		return nil
	}
	pk, err := qsign.ParsePublic(pubkey)
	if err != nil {
		return fmt.Errorf("bad store signer key: %w", err)
	}
	if pubkey != pin.Pubkey || qsign.Fingerprint(pk) != pin.Fingerprint {
		return fmt.Errorf("%s is signed by %s, not by the pinned store key %s", pinnedStoreHost, qsign.Fingerprint(pk), pin.Fingerprint)
	}
	return nil
}

// isPinnedStoreSigner reports whether pubkey is the pinned key of the official
// mirror. The mirror is not a paired peer, so without this it would count as
// untrusted the moment RequireTrustedPeer is turned on.
func isPinnedStoreSigner(baseURL, pubkey string) bool {
	if !isPinnedStoreURL(baseURL) {
		return false
	}
	pin := builtinStorePin()
	return pin != nil && pubkey == pin.Pubkey
}

// requireStoreAttestation reports whether catalog browsing itself must be
// backed by a signed snapshot. It is scoped to the pinned host so legacy custom
// catalogs remain browsable. Installation is stricter and independently
// requires a snapshot signed by the verified source key for every source (see
// fetchSourceAttestation).
func requireStoreAttestation(raw string) bool {
	return isPinnedStoreURL(raw)
}

// storeAttestation is a store's signed snapshot reduced to what the unsigned
// catalog has to agree with: which products exist and each release's digest.
type storeAttestation struct {
	products map[string]map[string]string // product -> version -> sha256
}

func (a *storeAttestation) hasProduct(name string) bool {
	_, ok := a.products[name]
	return ok
}

func (a *storeAttestation) hasDigest(digest string) bool {
	want := strings.ToLower(strings.TrimSpace(digest))
	if want == "" {
		return false
	}
	for _, versions := range a.products {
		for _, candidate := range versions {
			if candidate == want {
				return true
			}
		}
	}
	return false
}

// checkRelease confirms the snapshot attests exactly this digest for
// product@version. An unlisted version or a differing digest means the unsigned
// catalog was rewritten between the mirror and here.
func (a *storeAttestation) checkRelease(product, version, digest string) error {
	versions, ok := a.products[product]
	if !ok {
		return fmt.Errorf("the signed snapshot does not list %s", product)
	}
	attested, ok := versions[version]
	if !ok {
		return fmt.Errorf("the signed snapshot does not list %s %s", product, version)
	}
	got := strings.ToLower(strings.TrimSpace(digest))
	if got == "" {
		return fmt.Errorf("no sha256 was advertised for %s %s", product, version)
	}
	if attested == "" || attested != got {
		return fmt.Errorf("the sha256 advertised for %s %s does not match the signed snapshot", product, version)
	}
	return nil
}

// fetchStoreAttestation pulls and verifies the store's signed catalog snapshot.
// It is fetched from the host's P2P namespace at the origin rather than relative
// to the catalog base, so a catalog served under some mount cannot point the
// attestation at an endpoint of its choosing.
func (s *Server) fetchStoreAttestation(ctx context.Context, storeURL string) (*storeAttestation, error) {
	return s.fetchStoreAttestationForSelection(ctx, storeURL, nil)
}

func (s *Server) fetchStoreAttestationForSelection(ctx context.Context, storeURL string, selection url.Values) (*storeAttestation, error) {
	parsed, err := parseHTTPURL(storeURL)
	if err != nil {
		return nil, err
	}
	base := parsed.Scheme + "://" + parsed.Host + qboxstore.P2PBasePath
	endpoint := base + "/snapshot"
	if len(selection) > 0 {
		endpoint += "?" + selection.Encode()
	}
	raw, hdr, err := fetchSigned(ctx, endpoint, s.cfg.AllowLoopbackStore)
	if err != nil {
		return nil, fmt.Errorf("fetch signed snapshot: %w", err)
	}
	pub := hdr.Get(qsign.HeaderPubkey)
	sig := hdr.Get(qsign.HeaderSignature)
	// A stripped signature is the cheapest downgrade there is, so an unsigned
	// answer is a failure and never a waiver.
	if pub == "" || sig == "" {
		return nil, errors.New("the store did not sign its catalog snapshot")
	}
	signedPath, err := urlPath(base + "/snapshot")
	if err != nil {
		return nil, err
	}
	if _, err := qsign.VerifyBody(pub, signedPath, hdr.Get(qsign.HeaderTimestamp), sig, raw, time.Now()); err != nil {
		return nil, err
	}
	if err := enforceStorePin(storeURL, pub); err != nil {
		return nil, err
	}
	var snap qboxstore.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if err := checkStoreSelection(selection, snap.Selection); err != nil {
		return nil, err
	}
	// A snapshot without a future expiry is a frozen one — the same check the
	// peer snapshot path applies.
	if snap.ExpiresAt.IsZero() || time.Now().After(snap.ExpiresAt) {
		return nil, errors.New("snapshot is missing or past its expiry (possible freeze attack)")
	}
	attestation := &storeAttestation{products: make(map[string]map[string]string, len(snap.Products))}
	for name, product := range snap.Products {
		versions := make(map[string]string, len(product.Releases))
		for version, digest := range product.Releases {
			versions[version] = strings.ToLower(strings.TrimSpace(digest))
		}
		attestation.products[name] = versions
	}
	return attestation, nil
}

// storeDownloadTarget reads the product and version out of a store download
// URL. The segments are taken from the end so both a root-mounted qbox-store and
// a /api/v1/store mount parse the same way.
func storeDownloadTarget(raw string) (product, version string, err error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", "", err
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(segments) < 4 || segments[len(segments)-3] != "download" {
		return "", "", errors.New("download URL is not a /{product}/download/{version}/{filename} path")
	}
	return segments[len(segments)-4], segments[len(segments)-2], nil
}
