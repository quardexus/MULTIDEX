// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// authors.go is the trusted-author registry used when signature_policy is
// "enforce": a package installs only if its author key is pinned here. It
// mirrors the trusted-peer registry but keys on the package author identity.
package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/qsign"
)

// trustedAuthorAccount pins trust to a verified Quardexus ID account identity
// (issuer, sub) so all unrevoked keys of that account are trusted together.
type trustedAuthorAccount struct {
	Issuer   string `json:"issuer"`
	Sub      string `json:"sub"`
	Username string `json:"username,omitempty"`
}

// trustedAuthor is one publisher whose signing key we accept.
type trustedAuthor struct {
	Name        string                `json:"name,omitempty"`
	Pubkey      string                `json:"pubkey"`
	Fingerprint string                `json:"fingerprint"`
	Account     *trustedAuthorAccount `json:"account,omitempty"`
	AddedAt     time.Time             `json:"added_at"`
	// Builtin marks the publisher compiled into this binary. It is reported to
	// the UI but never written to trusted_authors.json.
	Builtin bool `json:"builtin,omitempty"`
}

// builtinAuthorKey is the vendor's package-signing public key, injected into
// release builds via -ldflags the same way selfupdate.trustedPublicKey is.
// The encoding is raw Ed25519 in unpadded base64url — exactly what
// a package's signature.json carries in author_pubkey.
//
// The pin exists because trusted_authors.json is filled only through the HTTP
// API and is therefore empty on a fresh install: without it, enforcing
// signatures would reject every package including the vendor's own.
var builtinAuthorKey string

// builtinAuthorName labels the pinned key in the UI. Trust binds to the key
// itself, never to this string.
const builtinAuthorName = "quardexus"

var builtinAuthorNoticeOnce sync.Once

// builtinAuthor returns the compiled-in publisher, or nil when this binary was
// built without the pin (a plain `go build`). A missing pin grants no trust:
// like an unconfigured selfupdate key it leaves the channel closed rather than
// open, so a developer build still installs its own locally signed packages but
// never silently accepts a stranger's.
func builtinAuthor() *trustedAuthor {
	key := strings.TrimSpace(builtinAuthorKey)
	if key == "" {
		builtinAuthorNoticeOnce.Do(func() {
			log.Printf("Notice: this build carries no built-in author key — package trust rests on trusted_authors.json and this instance's own signing key")
		})
		return nil
	}
	pk, err := qsign.ParsePublic(key)
	if err != nil {
		builtinAuthorNoticeOnce.Do(func() {
			log.Printf("Warning: built-in author key is unusable (%v) — ignoring it", err)
		})
		return nil
	}
	return &trustedAuthor{
		Name:        builtinAuthorName,
		Pubkey:      key,
		Fingerprint: qsign.Fingerprint(pk),
		Builtin:     true,
	}
}

type authorRegistry struct {
	path string
	mu   sync.Mutex
}

func newAuthorRegistry(path string) *authorRegistry { return &authorRegistry{path: path} }

type authorFile struct {
	Authors []trustedAuthor `json:"authors"`
}

// load returns the registry for reading; one that cannot be read trusts no
// one.
func (r *authorRegistry) load() []trustedAuthor {
	authors, _ := r.loadForChange()
	return authors
}

// loadForChange returns the registry for a change. A registry file that
// cannot be read, or holds an invalid record, is never rewritten with a
// fresh list: the change refuses.
func (r *authorRegistry) loadForChange() ([]trustedAuthor, error) {
	var f authorFile
	if err := readTrustRegistry(r.path, &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, trustRegistryUnreadable(r.path, err)
	}
	if err := validateTrustedAuthors(f.Authors); err != nil {
		return nil, trustRegistryUnreadable(r.path, err)
	}
	return append(make([]trustedAuthor, 0, len(f.Authors)), f.Authors...), nil
}

// validateTrustedAuthors is the record contract shared by load and add. One
// invalid record makes load distrust every author, so add must never persist
// a record that load would reject: the next save would rewrite the file
// without the other authors. Names come from API callers, the local publisher
// setting and package signatures, none of which bound their length.
func validateTrustedAuthors(authors []trustedAuthor) error {
	if len(authors) > 4096 {
		return errors.New("too many trusted authors")
	}
	for _, author := range authors {
		// Older versions stored a pasted key with the spaces around it.
		pk, err := qsign.ParsePublic(strings.TrimSpace(author.Pubkey))
		if err != nil || author.Fingerprint != qsign.Fingerprint(pk) {
			return errors.New("author key and fingerprint do not match")
		}
		if len(author.Name) > 256 {
			return errors.New("author name is longer than 256 bytes")
		}
		if author.Builtin {
			return errors.New("the built-in author is never stored")
		}
		if author.Account != nil {
			if !attestationIssuerRe.MatchString(author.Account.Issuer) || !attestationSubRe.MatchString(author.Account.Sub) {
				return errors.New("trusted author account identity is invalid")
			}
			if len(author.Account.Username) > 256 {
				return errors.New("trusted author account username is longer than 256 bytes")
			}
			if author.Account.Username != "" && checkAttestationUsername(author.Account.Username) != nil {
				return errors.New("trusted author account username is invalid")
			}
		}
	}
	return nil
}

func (r *authorRegistry) save(authors []trustedAuthor) error {
	data, err := json.MarshalIndent(authorFile{Authors: authors}, "", "  ")
	if err != nil {
		return err
	}
	return writeTrustRegistryAtomically(r.path, data)
}

// list reports the pinned publisher first, then the on-disk registry. A
// registry entry duplicating the pin is folded into it so the UI shows one row.
func (r *authorRegistry) list() []trustedAuthor {
	r.mu.Lock()
	defer r.mu.Unlock()
	builtin := builtinAuthor()
	authors := []trustedAuthor{}
	if builtin != nil {
		authors = append(authors, *builtin)
	}
	for _, a := range r.load() {
		if builtin != nil && a.Fingerprint == builtin.Fingerprint {
			continue
		}
		authors = append(authors, a)
	}
	return authors
}

// trusted requires both the fingerprint and the full key to match. The pinned
// publisher counts alongside the on-disk registry and, unlike a registry entry,
// cannot be dropped through the API.
func (r *authorRegistry) trusted(fingerprint, pubkey string) bool {
	if b := builtinAuthor(); b != nil && b.Fingerprint == fingerprint && b.Pubkey == pubkey {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.load() {
		if a.Fingerprint == fingerprint && a.Pubkey == pubkey {
			return true
		}
	}
	return false
}

func (r *authorRegistry) trustedAccount(issuer, sub string) bool {
	if issuer == "" || sub == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.load() {
		if a.Account != nil && a.Account.Issuer == issuer && a.Account.Sub == sub {
			return true
		}
	}
	return false
}

func (r *authorRegistry) add(a trustedAuthor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	authors, err := r.loadForChange()
	if err != nil {
		return err
	}
	replaced := false
	for i, existing := range authors {
		if existing.Fingerprint == a.Fingerprint {
			authors[i] = a
			replaced = true
			break
		}
	}
	if !replaced {
		authors = append(authors, a)
	}
	if err := validateTrustedAuthors(authors); err != nil {
		return err
	}
	return r.save(authors)
}

func (r *authorRegistry) remove(fingerprint string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	authors, err := r.loadForChange()
	if err != nil {
		return err
	}
	out := authors[:0]
	for _, a := range authors {
		if a.Fingerprint != fingerprint {
			out = append(out, a)
		}
	}
	return r.save(out)
}

// ── Handlers ─────────────────────────────────────────────────────────────────

func (s *Server) handleListAuthors(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]interface{}{
		"policy":  s.signaturePolicy(),
		"authors": s.authors.list(),
	})
}

func (s *Server) handleAddAuthor(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Pubkey      string `json:"pubkey"`
		Attestation string `json:"attestation,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	body.Pubkey = strings.TrimSpace(body.Pubkey)
	pk, err := qsign.ParsePublic(body.Pubkey)
	if err != nil {
		jsonErr(w, "bad pubkey: "+err.Error(), http.StatusBadRequest)
		return
	}
	author := trustedAuthor{
		Name:        body.Name,
		Pubkey:      body.Pubkey,
		Fingerprint: qsign.Fingerprint(pk),
		AddedAt:     time.Now().UTC(),
	}
	if s.publisherAttestation != nil {
		if _, revoked := s.publisherAttestation.keyRevokedAcrossKnownIssuers(body.Pubkey); revoked {
			jsonErr(w, "publisher key was revoked in Quardexus ID", http.StatusBadRequest)
			return
		}
		if token := strings.TrimSpace(body.Attestation); token != "" {
			s.publisherAttestation.refreshRevocations(r.Context(), revocationRefreshAge)
			verified, verifyErr := s.publisherAttestation.verifyForKey(token, body.Pubkey)
			if verifyErr != nil {
				jsonErr(w, "invalid publisher attestation: "+verifyErr.Error(), http.StatusBadRequest)
				return
			}
			if verified.Revoked {
				jsonErr(w, "publisher key was revoked in Quardexus ID", http.StatusBadRequest)
				return
			}
			author.Account = &trustedAuthorAccount{
				Issuer:   verified.Issuer,
				Sub:      verified.Sub,
				Username: verified.Username,
			}
		}
	}
	if err := s.authors.add(author); err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]interface{}{"status": "added", "fingerprint": author.Fingerprint})
}

func (s *Server) handleDeleteAuthor(w http.ResponseWriter, r *http.Request) {
	fingerprint := r.PathValue("fingerprint")
	if b := builtinAuthor(); b != nil && b.Fingerprint == fingerprint {
		jsonErr(w, "this author key is built into Multidex and cannot be removed", http.StatusForbidden)
		return
	}
	if err := s.authors.remove(fingerprint); err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "removed"})
}

// signaturePolicy returns the only effective policy. Older config files may
// still contain "off" or "warn", but accepting them as relaxations would make
// local upload the weak installation path next to the signed store flows.
func (s *Server) signaturePolicy() string {
	return "enforce"
}
