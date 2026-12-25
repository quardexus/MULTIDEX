// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// peers.go implements the trusted-peer registry and the pairing flow. Two
// instances pair by comparing a short authentication string (SAS) derived from
// both public keys; once paired, a peer's signed responses are pinned to its
// key, so a man-in-the-middle can no longer impersonate a known instance.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/qsign"
)

// trustedPeer is one paired instance whose signing key we pin.
type trustedPeer struct {
	Name        string    `json:"name,omitempty"`
	Pubkey      string    `json:"pubkey"`
	Fingerprint string    `json:"fingerprint"`
	URLs        []string  `json:"urls,omitempty"`
	AddedAt     time.Time `json:"added_at"`
}

// peerRegistry is the file-backed set of trusted peers (trusted_peers.json).
type peerRegistry struct {
	path string
	mu   sync.Mutex
}

func newPeerRegistry(path string) *peerRegistry { return &peerRegistry{path: path} }

type peerFile struct {
	Peers []trustedPeer `json:"peers"`
}

// load returns the registry for reading; one that cannot be read trusts no
// one.
func (r *peerRegistry) load() []trustedPeer {
	peers, _ := r.loadForChange()
	return peers
}

// loadForChange returns the registry for a change. A registry file that
// cannot be read, or holds an invalid record, is never rewritten with a
// fresh list: the change refuses.
func (r *peerRegistry) loadForChange() ([]trustedPeer, error) {
	var f peerFile
	if err := readTrustRegistry(r.path, &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, trustRegistryUnreadable(r.path, err)
	}
	if err := validateTrustedPeers(f.Peers); err != nil {
		return nil, trustRegistryUnreadable(r.path, err)
	}
	return f.Peers, nil
}

// validateTrustedPeers is the record contract shared by load and add. One
// invalid record makes load distrust the whole registry, so add must never
// persist a record that load would reject: the next save would rewrite the
// file without every other paired peer.
func validateTrustedPeers(peers []trustedPeer) error {
	if len(peers) > 4096 {
		return errors.New("too many trusted peers")
	}
	for _, peer := range peers {
		pk, err := qsign.ParsePublic(peer.Pubkey)
		if err != nil || peer.Fingerprint != qsign.Fingerprint(pk) {
			return errors.New("trusted peer key does not match its fingerprint")
		}
		if len(peer.Name) > 256 || len(peer.URLs) > 32 {
			return errors.New("trusted peer name or address list is too long")
		}
		for _, rawURL := range peer.URLs {
			if len(rawURL) > 4096 {
				return errors.New("trusted peer address is too long")
			}
		}
	}
	return nil
}

func (r *peerRegistry) save(peers []trustedPeer) error {
	data, err := json.MarshalIndent(peerFile{Peers: peers}, "", "  ")
	if err != nil {
		return err
	}
	return writeTrustRegistryAtomically(r.path, data)
}

func (r *peerRegistry) list() []trustedPeer {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers := r.load()
	if peers == nil {
		peers = []trustedPeer{}
	}
	return peers
}

// trusted reports whether pubkey is pinned. Both the fingerprint and the full
// key must match, so a fingerprint collision alone cannot grant trust.
func (r *peerRegistry) trusted(fingerprint, pubkey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.load() {
		if p.Fingerprint == fingerprint && p.Pubkey == pubkey {
			return true
		}
	}
	return false
}

func (r *peerRegistry) add(peer trustedPeer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers, err := r.loadForChange()
	if err != nil {
		return err
	}
	replaced := false
	for i, p := range peers {
		if p.Fingerprint == peer.Fingerprint {
			peers[i] = peer // re-pair updates the record
			replaced = true
			break
		}
	}
	if !replaced {
		peers = append(peers, peer)
	}
	if err := validateTrustedPeers(peers); err != nil {
		return err
	}
	return r.save(peers)
}

// withPaired serializes a peer-scoped mutation with peer deletion. Callers
// acquire any grant lock only from inside action, establishing peer -> grant
// lock order for both export updates and revoke-before-remove.
func (r *peerRegistry) withPaired(fingerprint string, action func() error) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	paired := false
	for _, peer := range r.load() {
		if peer.Fingerprint == fingerprint {
			paired = true
			break
		}
	}
	if !paired {
		return false, nil
	}
	if action != nil {
		if err := action(); err != nil {
			return true, err
		}
	}
	return true, nil
}

// removeWith holds the peer registry lock while beforeRemove durably revokes
// the peer's grants, so a concurrent peer export PUT cannot recreate an orphan
// grant between revocation and removal.
func (r *peerRegistry) removeWith(fingerprint string, beforeRemove func() error) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers, err := r.loadForChange()
	if err != nil {
		return false, err
	}
	out := make([]trustedPeer, 0, len(peers))
	removed := false
	for _, p := range peers {
		if p.Fingerprint != fingerprint {
			out = append(out, p)
		} else {
			removed = true
		}
	}
	if beforeRemove != nil {
		if err := beforeRemove(); err != nil {
			return false, err
		}
	}
	return removed, r.save(out)
}

// peerSigner is the verified-signer summary returned to the UI for a catalog.
type peerSigner struct {
	Pubkey      string `json:"pubkey,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Name        string `json:"name,omitempty"`
	Signed      bool   `json:"signed"`
	Trusted     bool   `json:"trusted"`
}

// verifyPeerSignature validates the signature headers on a signed response and
// reports the signer. An unsigned or invalidly signed response is an error;
// whether a valid but unpaired signer is acceptable is the caller's policy
// decision via RequireTrustedPeer.
func (s *Server) verifyPeerSignature(base, subPath string, body []byte, hdr http.Header) (*peerSigner, error) {
	pub := hdr.Get(qsign.HeaderPubkey)
	ts := hdr.Get(qsign.HeaderTimestamp)
	sig := hdr.Get(qsign.HeaderSignature)
	// Reject unsigned responses outright. Every legitimate peer signs, so a
	// missing signature means a stripped/forged response — accepting it would
	// let a MITM serve an unsigned catalog or snapshot
	// regardless of the RequireTrustedPeer policy.
	if pub == "" || sig == "" {
		return nil, errors.New("peer response is not signed")
	}
	signedPath, err := urlPath(base + subPath)
	if err != nil {
		return nil, err
	}
	if _, err := qsign.VerifyBody(pub, signedPath, ts, sig, body, time.Now()); err != nil {
		return nil, err
	}
	// The official mirror is self-signed and paired with nobody, so a valid
	// signature alone says only "somebody signed this". Pinning its key here
	// covers every endpoint that funnels through this function — catalog and
	// snapshot alike.
	if err := enforceStorePin(base, pub); err != nil {
		return nil, err
	}
	pk, err := qsign.ParsePublic(pub)
	if err != nil {
		return nil, err
	}
	fp := qsign.Fingerprint(pk)
	info := &peerSigner{
		Pubkey:      pub,
		Fingerprint: fp,
		Signed:      true,
		Trusted:     s.peers.trusted(fp, pub) || isPinnedStoreSigner(base, pub),
	}
	for _, p := range s.peers.list() {
		if p.Fingerprint == fp {
			info.Name = p.Name
		}
	}
	return info, nil
}

// ── Pairing handlers ─────────────────────────────────────────────────────────

func (s *Server) handleListPeers(w http.ResponseWriter, r *http.Request) {
	self := map[string]string{"name": s.peerName()}
	if s.identity != nil {
		self["pubkey"], self["fingerprint"] = s.identity.PublicString(), s.identity.Fingerprint()
	} else {
		self["unavailable"] = nodeKeyUnavailableMessage
	}
	jsonOK(w, map[string]interface{}{
		"self":  self,
		"peers": s.peers.list(),
	})
}

// handlePairPeer fetches a peer's self-signed identity and returns the SAS both
// sides can read aloud. It does not persist anything — the human confirms first.
func (s *Server) handlePairPeer(w http.ResponseWriter, r *http.Request) {
	if s.nodeKeyUnavailable(w) {
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	base, err := normalizeP2PBaseURL(body.URL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, hdr, err := fetchSigned(r.Context(), base+"/identity", s.cfg.AllowLoopbackStore)
	if err != nil {
		jsonErr(w, "fetch peer identity: "+err.Error(), http.StatusBadGateway)
		return
	}
	var ident struct {
		Name        string `json:"name"`
		Pubkey      string `json:"pubkey"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(raw, &ident); err != nil {
		jsonErr(w, "decode identity: "+err.Error(), http.StatusBadGateway)
		return
	}
	// The identity must be signed by the very key it advertises.
	signedPath, _ := urlPath(base + "/identity")
	if hdr.Get(qsign.HeaderPubkey) != ident.Pubkey {
		jsonErr(w, "identity signer does not match advertised key", http.StatusBadGateway)
		return
	}
	if _, err := qsign.VerifyBody(ident.Pubkey, signedPath, hdr.Get(qsign.HeaderTimestamp), hdr.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		jsonErr(w, "identity signature invalid: "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := enforceStorePin(base, ident.Pubkey); err != nil {
		jsonErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	peerPub, err := qsign.ParsePublic(ident.Pubkey)
	if err != nil {
		jsonErr(w, "bad peer key: "+err.Error(), http.StatusBadGateway)
		return
	}
	jsonOK(w, map[string]interface{}{
		"url":         base,
		"name":        ident.Name,
		"pubkey":      ident.Pubkey,
		"fingerprint": qsign.Fingerprint(peerPub),
		"sas":         qsign.SAS(s.identity.Public(), peerPub),
	})
}

// handleConfirmPeer persists a peer after the human has compared the SAS.
func (s *Server) handleConfirmPeer(w http.ResponseWriter, r *http.Request) {
	if s.nodeKeyUnavailable(w) {
		return
	}
	var body struct {
		URL    string `json:"url"`
		Name   string `json:"name"`
		Pubkey string `json:"pubkey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	pk, err := qsign.ParsePublic(body.Pubkey)
	if err != nil {
		jsonErr(w, "bad pubkey: "+err.Error(), http.StatusBadRequest)
		return
	}
	base, err := normalizeP2PBaseURL(body.URL)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Re-fetch and re-verify the peer's identity so the key we pin is provably
	// the one the peer actually serves — not a value injected into this request.
	raw, hdr, err := fetchSigned(r.Context(), base+"/identity", s.cfg.AllowLoopbackStore)
	if err != nil {
		jsonErr(w, "confirm: fetch peer identity: "+err.Error(), http.StatusBadGateway)
		return
	}
	if hdr.Get(qsign.HeaderPubkey) != body.Pubkey {
		jsonErr(w, "confirm: peer now serves a different key than the one being confirmed", http.StatusBadGateway)
		return
	}
	signedPath, _ := urlPath(base + "/identity")
	if _, err := qsign.VerifyBody(body.Pubkey, signedPath, hdr.Get(qsign.HeaderTimestamp), hdr.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		jsonErr(w, "confirm: peer identity signature invalid: "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := enforceStorePin(base, body.Pubkey); err != nil {
		jsonErr(w, "confirm: "+err.Error(), http.StatusBadGateway)
		return
	}
	peer := trustedPeer{
		Name:        body.Name,
		Pubkey:      body.Pubkey,
		Fingerprint: qsign.Fingerprint(pk),
		AddedAt:     time.Now().UTC(),
	}
	if base != "" {
		peer.URLs = []string{base}
	}
	// Calls find a device by its name, so two devices cannot share one.
	if other, taken := s.resolveTrustedPeer(peer.Name); taken && other.Fingerprint != peer.Fingerprint {
		jsonErr(w, fmt.Sprintf("another paired device is already called %q; remove it or choose another name", peer.Name), http.StatusConflict)
		return
	}
	if known, paired := s.resolveTrustedPeer(peer.Fingerprint); s.appBus != nil && (!paired || known.Name != peer.Name) {
		// Another device may have had this name: its permissions are not inherited.
		if _, err := s.appBus.Grants().RemoveTargets(peer.Name); err != nil {
			jsonErr(w, "save peer: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := s.peers.add(peer); err != nil {
		jsonErr(w, "save peer: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.bus.Publish("peer_paired", map[string]interface{}{"fingerprint": peer.Fingerprint, "name": peer.Name})
	jsonOK(w, map[string]interface{}{"status": "paired", "fingerprint": peer.Fingerprint})
}

func (s *Server) handleDeletePeer(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	revoked := false
	peer, _ := s.resolveTrustedPeer(fp)
	_, err := s.peers.removeWith(fp, func() error {
		if s.appBus == nil {
			return nil
		}
		var revokeErr error
		if revoked, revokeErr = s.appBus.Grants().RemovePrincipalFamily("peer:" + fp); revokeErr != nil {
			return revokeErr
		}
		_, revokeErr = s.appBus.Grants().RemoveTargets(fp, peer.Name)
		return revokeErr
	})
	if revoked {
		s.publishBusGrantChanged(map[string]interface{}{
			"principal": "peer:" + fp, "fingerprint": fp, "revoked": true,
		})
	}
	if err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.bus.Publish("peer_removed", map[string]interface{}{"fingerprint": fp})
	jsonOK(w, map[string]string{"status": "removed"})
}
