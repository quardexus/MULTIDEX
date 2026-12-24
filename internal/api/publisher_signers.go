// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
)

const publisherSignersKind = "publisher-account-signers"
const maxPublisherSignersBytes int64 = 2 << 20

var (
	errPublisherSignerRevoked  = errors.New("the publisher key was revoked by Quardexus ID")
	errPublisherSignersRestart = errors.New("the publisher key is ready after a restart")
)

type publisherSignerSnapshot struct {
	Name        string
	Key         ed25519.PrivateKey
	Attestation string
}

type publisherSignerRecord struct {
	Issuer      string `json:"issuer"`
	Sub         string `json:"sub"`
	IAMURL      string `json:"iam_url"`
	Key         string `json:"key"`
	Attestation string `json:"attestation,omitempty"`
	Revoked     bool   `json:"revoked,omitempty"`
}

type publisherSignerDocument struct {
	Version      int                              `json:"version"`
	Active       string                           `json:"active,omitempty"`
	BaseReserved bool                             `json:"base_reserved"`
	Records      map[string]publisherSignerRecord `json:"records"`
}

// Private keys and account membership are one sealed, atomically replaced
// document. An unreadable document is never treated as an empty account list.
// The legacy key and its public attestation are preserved for recovery.
type publisherSignerStore struct {
	mu         sync.Mutex
	path       string
	base       ed25519.PrivateKey
	doc        publisherSignerDocument
	err        error
	diskExists bool
	selected   string
	revoked    map[string]bool // in this run, also when it could not be saved
	write      func(string, securematerial.SecretFileInfo, []byte, int64) error
}

func publisherSignerID(issuer, sub string) string {
	digest := sha256.Sum256([]byte(issuer + "\x00" + sub))
	return hex.EncodeToString(digest[:])
}

func openPublisherSignerStore(m *publisherAttestationManager) *publisherSignerStore {
	store := &publisherSignerStore{
		path:  filepath.Join(m.dir, "publisher-account-signers.json"),
		base:  append(ed25519.PrivateKey(nil), m.currentAuthorKey()...),
		doc:   publisherSignerDocument{Version: 1, Records: map[string]publisherSignerRecord{}},
		write: securematerial.WriteSecretFile,
	}
	raw, _, err := securematerial.ReadSecretFile(store.path, publisherSignersKind, maxPublisherSignersBytes)
	if securematerial.IsMissing(err) {
		// A prior attestation reserves the old key even when this build does
		// not trust its deployment. Never silently reassign such a key.
		if _, statErr := os.Lstat(m.attestationPath()); !errors.Is(statErr, os.ErrNotExist) {
			store.doc.BaseReserved = true
		}
		if verified, old := m.validStored(); verified != nil {
			encoded, marshalErr := installer.MarshalAuthorKey(store.base)
			if marshalErr != nil {
				store.err = marshalErr
				return store
			}
			id := publisherSignerID(verified.Issuer, verified.Sub)
			store.doc.Records[id] = publisherSignerRecord{Issuer: verified.Issuer, Sub: verified.Sub, IAMURL: old.IAMURL, Key: string(encoded), Attestation: old.Attestation}
			store.doc.Active = id
			store.selected = id
		}
		return store
	}
	if err != nil {
		store.err = err
		return store
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&store.doc); err == nil {
		if trailing := decoder.Decode(&struct{}{}); !errors.Is(trailing, io.EOF) {
			err = errors.New("unexpected signer document data")
		}
	}
	if err == nil {
		err = validatePublisherSignerDocument(store.doc)
	}
	store.err = err
	store.diskExists = err == nil
	store.selected = store.doc.Active
	return store
}

func validatePublisherSignerDocument(doc publisherSignerDocument) error {
	if doc.Version != 1 || doc.Records == nil || len(doc.Records) > 128 {
		return errors.New("invalid publisher signer document")
	}
	keys := map[string]bool{}
	for id, record := range doc.Records {
		if !attestationIssuerRe.MatchString(record.Issuer) || !attestationSubRe.MatchString(record.Sub) || id != publisherSignerID(record.Issuer, record.Sub) || record.IAMURL == "" {
			return errors.New("invalid publisher account identity")
		}
		key, err := installer.ParseAuthorKey([]byte(record.Key))
		if err != nil {
			return errors.New("unreadable publisher account key")
		}
		public := installer.AuthorPublicBase64(key)
		if keys[public] {
			return errors.New("one publisher key is assigned to multiple accounts")
		}
		keys[public] = true
		if record.Attestation != "" {
			parts := strings.Split(record.Attestation, ".")
			if len(parts) != 3 {
				return errors.New("invalid account attestation")
			}
			raw, err := base64.RawURLEncoding.DecodeString(parts[1])
			var binding struct {
				Iss    string `json:"iss"`
				Sub    string `json:"sub"`
				Pubkey string `json:"pubkey"`
			}
			if err != nil || json.Unmarshal(raw, &binding) != nil || binding.Iss != record.Issuer || binding.Sub != record.Sub || binding.Pubkey != public {
				return errors.New("account attestation does not match its stored identity")
			}
		}
	}
	if doc.Active != "" {
		if record, exists := doc.Records[doc.Active]; !exists || record.Attestation == "" {
			return errors.New("invalid active publisher account")
		}
	}
	return nil
}

func clonePublisherSignerDocument(doc publisherSignerDocument) publisherSignerDocument {
	copy := doc
	copy.Records = make(map[string]publisherSignerRecord, len(doc.Records))
	for id, record := range doc.Records {
		copy.Records[id] = record
	}
	return copy
}

func (s *publisherSignerStore) saveLocked(doc publisherSignerDocument) error {
	if err := validatePublisherSignerDocument(doc); err != nil {
		return err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err = s.write(s.path, securematerial.SecretFileInfo{Kind: publisherSignersKind}, raw, maxPublisherSignersBytes); err != nil {
		return err
	}
	s.doc = doc
	s.diskExists = true
	return nil
}

func (s *publisherSignerStore) reloadLocked() error {
	raw, _, err := securematerial.ReadSecretFile(s.path, publisherSignersKind, maxPublisherSignersBytes)
	if securematerial.IsMissing(err) && !s.diskExists {
		return nil
	}
	if err != nil {
		return err
	}
	var doc publisherSignerDocument
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&doc); err != nil {
		return err
	}
	if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected signer document data")
	}
	if err = validatePublisherSignerDocument(doc); err != nil {
		return err
	}
	s.doc, s.diskExists = s.withRevocations(doc), true
	return nil
}

func (s *publisherSignerStore) withRevocations(doc publisherSignerDocument) publisherSignerDocument {
	doc = clonePublisherSignerDocument(doc)
	for id, record := range doc.Records {
		if key, err := installer.ParseAuthorKey([]byte(record.Key)); err == nil && s.revoked[installer.AuthorPublicBase64(key)] {
			record.Revoked = true
			doc.Records[id] = record
		}
	}
	return doc
}

// usableLocked opens the file again after a failed read: the key store may be
// unlocked since, or another program held the file.
func (s *publisherSignerStore) usableLocked() error {
	if s.err == nil || errors.Is(s.err, errPublisherSignersRestart) {
		return s.err
	}
	s.diskExists = true // what a vanished file means is decided at the next start
	if s.err = s.reloadLocked(); s.err == nil {
		s.selected = s.doc.Active
	}
	return s.err
}

func (s *publisherSignerStore) problemLocked() error {
	if err := s.usableLocked(); err != nil {
		if errors.Is(err, errPublisherSignersRestart) {
			return nil
		}
		return err
	}
	return s.reloadLocked()
}

// problem says why the account keys cannot be opened, nil when they can.
func (s *publisherSignerStore) problem() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.problemLocked()
}

// forget puts aside a file that will not open here again and goes on without
// account keys. Only the person decides that; ownKeyRestored: with a key file.
func (s *publisherSignerStore) forget(ownKeyRestored bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.problemLocked(); err == nil || !inference.Forgettable(err) {
		return "", nil
	}
	unlock, err := lockPublisherSignerFile(s.path + ".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	moved, err := securematerial.MoveAside(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	s.doc = publisherSignerDocument{Version: 1, Records: map[string]publisherSignerRecord{}}
	s.selected, s.diskExists, s.err = "", false, nil
	if ownKeyRestored || len(s.base) != ed25519.PrivateKeySize {
		s.err = errPublisherSignersRestart
		return moved, nil
	}
	// The own key opens here and may have belonged to a forgotten account.
	doc := clonePublisherSignerDocument(s.doc)
	doc.BaseReserved = true
	s.doc = doc
	return moved, s.saveLocked(doc)
}

// prepare persists an unbound candidate before contacting IAM. A lost IAM
// answer can therefore retry the same key, instead of generating another one.
func (s *publisherSignerStore) prepare(issuer, sub, iamURL string) (ed25519.PrivateKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usableLocked(); err != nil {
		return nil, err
	}
	unlock, err := lockPublisherSignerFile(s.path + ".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err = s.reloadLocked(); err != nil {
		return nil, err
	}
	id := publisherSignerID(issuer, sub)
	if record, exists := s.doc.Records[id]; exists {
		if record.Revoked {
			return nil, errPublisherSignerRevoked
		}
		return installer.ParseAuthorKey([]byte(record.Key))
	}
	doc := clonePublisherSignerDocument(s.doc)
	var key ed25519.PrivateKey
	if !doc.BaseReserved && len(s.base) == ed25519.PrivateKeySize {
		key = append(ed25519.PrivateKey(nil), s.base...)
		doc.BaseReserved = true
	} else {
		key, err = installer.GenerateAuthorKey()
		if err != nil {
			return nil, err
		}
	}
	encoded, err := installer.MarshalAuthorKey(key)
	if err != nil {
		return nil, err
	}
	doc.Records[id] = publisherSignerRecord{Issuer: issuer, Sub: sub, IAMURL: iamURL, Key: string(encoded)}
	if err = s.saveLocked(doc); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *publisherSignerStore) commit(verified *verifiedAttestation, token, iamURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usableLocked(); err != nil {
		return err
	}
	unlock, err := lockPublisherSignerFile(s.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.reloadLocked(); err != nil {
		return err
	}
	id := publisherSignerID(verified.Issuer, verified.Sub)
	record, exists := s.doc.Records[id]
	if !exists {
		return errors.New("publisher candidate was not persisted")
	}
	if record.Revoked {
		return errPublisherSignerRevoked
	}
	key, err := installer.ParseAuthorKey([]byte(record.Key))
	if err != nil || installer.AuthorPublicBase64(key) != verified.Pubkey {
		return errors.New("publisher candidate key changed")
	}
	doc := clonePublisherSignerDocument(s.doc)
	record.Attestation, record.IAMURL = token, iamURL
	doc.Records[id], doc.Active = record, id
	if err = s.saveLocked(doc); err != nil {
		return err
	}
	s.selected = id
	return nil
}

func (s *publisherSignerStore) active() (ed25519.PrivateKey, *publisherSignerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked()
}

func (s *publisherSignerStore) activeLocked() (ed25519.PrivateKey, *publisherSignerRecord, error) {
	if s.err != nil {
		return nil, nil, s.err
	}
	if s.selected == "" {
		// Another local process may have linked this same legacy key. Its
		// revocation/account binding applies here too; do not bypass it by
		// continuing to call the key anonymous.
		if len(s.base) == ed25519.PrivateKeySize {
			public := installer.AuthorPublicBase64(s.base)
			for _, record := range s.doc.Records {
				key, err := installer.ParseAuthorKey([]byte(record.Key))
				if err == nil && installer.AuthorPublicBase64(key) == public {
					return key, &record, nil
				}
			}
		}
		return append(ed25519.PrivateKey(nil), s.base...), nil, nil
	}
	record, exists := s.doc.Records[s.selected]
	if !exists {
		return nil, nil, errors.New("selected publisher account disappeared")
	}
	key, err := installer.ParseAuthorKey([]byte(record.Key))
	return key, &record, err
}

func (s *publisherSignerStore) freshActive() (ed25519.PrivateKey, *publisherSignerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usableLocked(); err != nil {
		return nil, nil, err
	}
	unlock, err := lockPublisherSignerFile(s.path + ".lock")
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err = s.reloadLocked(); err != nil {
		return nil, nil, err
	}
	return s.activeLocked()
}

func (s *publisherSignerStore) owns(encoded string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.base) == ed25519.PrivateKeySize && installer.AuthorPublicBase64(s.base) == encoded {
		return true
	}
	if s.err != nil {
		return false
	}
	for _, record := range s.doc.Records {
		key, err := installer.ParseAuthorKey([]byte(record.Key))
		if err == nil && installer.AuthorPublicBase64(key) == encoded {
			return true
		}
	}
	return false
}

// standing tells whether a key of this installation is linked to an account and
// whether IAM revoked it: then somebody else may hold it too.
func (s *publisherSignerStore) standing(encoded string) (linked, revoked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked[encoded] {
		return true, true
	}
	for _, record := range s.doc.Records {
		if key, err := installer.ParseAuthorKey([]byte(record.Key)); err == nil && installer.AuthorPublicBase64(key) == encoded {
			return true, record.Revoked
		}
	}
	return false, false
}

// baseMayBelongToAccount is false only when the own key certainly stayed local.
func (s *publisherSignerStore) baseMayBelongToAccount() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err != nil || s.doc.BaseReserved
}

func (s *publisherSignerStore) unclaimedBase() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err == nil && !s.doc.BaseReserved && s.doc.Active == "" && len(s.doc.Records) == 0
}

func (s *publisherSignerStore) quarantine(encoded string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// First here: a key IAM revoked signs nothing more, whatever the disk does.
	if s.revoked == nil {
		s.revoked = map[string]bool{}
	}
	s.revoked[encoded] = true
	s.doc = s.withRevocations(s.doc)
	if err := s.usableLocked(); err != nil {
		return err
	}
	unlock, err := lockPublisherSignerFile(s.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.reloadLocked(); err != nil {
		return err
	}
	return s.saveLocked(s.doc)
}

// snapshotMaterial reads a matching key/token pair under the store lock.
func (m *publisherAttestationManager) snapshotMaterial(fresh ...bool) (ed25519.PrivateKey, *storedAuthorAttestation, error) {
	if m == nil {
		return nil, nil, errors.New("publisher unavailable")
	}
	if m.signers != nil {
		read := m.signers.active
		if len(fresh) > 0 && fresh[0] {
			read = m.signers.freshActive
		}
		key, record, err := read()
		if err != nil {
			return nil, nil, err
		}
		if record != nil {
			if record.Revoked {
				return key, nil, errPublisherSignerRevoked
			}
			return key, &storedAuthorAttestation{Version: 1, Attestation: record.Attestation, Issuer: record.Issuer, IAMURL: record.IAMURL}, nil
		}
		stored, readErr := m.readStored()
		if os.IsNotExist(readErr) {
			readErr = nil
		}
		return key, stored, readErr
	}
	key := m.currentAuthorKey()
	stored, err := m.readStored()
	if os.IsNotExist(err) {
		err = nil
	}
	return append(ed25519.PrivateKey(nil), key...), stored, err
}

func (s *Server) capturePublisherSigner() (publisherSignerSnapshot, error) {
	m := s.publisherAttestation
	if m == nil {
		if len(s.publisherKey) != ed25519.PrivateKeySize {
			return publisherSignerSnapshot{}, errors.New("publisher key unavailable")
		}
		return publisherSignerSnapshot{Name: s.localPublisherName(), Key: append(ed25519.PrivateKey(nil), s.publisherKey...)}, nil
	}
	// Account changes commit under this lock. Signing admission is one
	// coherent observation; the returned private slice belongs to the build.
	var user *profileUserInfo
	if m.profile != nil {
		m.profile.mu.Lock()
		defer m.profile.mu.Unlock()
		m.profile.loadLocked()
		if m.profile.refreshToken != "" {
			user = m.profile.user
		}
	}
	key, stored, err := m.snapshotMaterial(true)
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return publisherSignerSnapshot{}, errors.New("publisher signing material is unavailable")
	}
	var verified *verifiedAttestation
	if stored != nil {
		verified, err = m.keyring.verifyAttestation(stored.Attestation)
		if err != nil || verified.Pubkey != installer.AuthorPublicBase64(key) {
			verified = nil
		}
		if verified != nil {
			if _, revoked := m.revokedAt(verified.Issuer, verified.Pubkey); revoked {
				verified = nil
			}
		}
	}
	if user != nil && m.signers != nil && !m.signers.unclaimedBase() && (verified == nil || verified.Sub != user.ID || stored.IAMURL != m.profileBaseURL()) {
		return publisherSignerSnapshot{}, errors.New("connect the publisher to the signed-in Quardexus ID account before building")
	}
	name, token := s.localPublisherName(), ""
	if verified != nil {
		name, token = "@"+verified.Username, stored.Attestation
	}
	return publisherSignerSnapshot{Name: name, Key: append(ed25519.PrivateKey(nil), key...), Attestation: token}, nil
}

func (s *Server) ownsPublisherSigningKey(encoded string) bool {
	if encoded == "" {
		return false
	}
	if m := s.publisherAttestation; m != nil && m.signers != nil {
		return m.signers.owns(encoded)
	}
	return len(s.publisherKey) == ed25519.PrivateKeySize && installer.AuthorPublicBase64(s.publisherKey) == encoded
}

// ownKeyRevoked: a stolen key of ours, revoked in Quardexus ID, no longer speaks
// for this installation. A key no account ever held needs no question to IAM.
func (s *Server) ownKeyRevoked(encoded string) bool {
	m := s.publisherAttestation
	if m == nil || m.signers == nil {
		return false
	}
	linked, revoked := m.signers.standing(encoded)
	if linked && !revoked {
		_, revoked = m.keyRevokedAcrossKnownIssuers(encoded)
	}
	return revoked
}

func (m *publisherAttestationManager) enableAccountSigners() {
	if m.signers == nil {
		m.signers = openPublisherSignerStore(m)
	}
}

func (m *publisherAttestationManager) commitAccountSigner(user *profileUserInfo, verified *verifiedAttestation, token string) error {
	if m.profile == nil {
		return errors.New("publisher account session is unavailable")
	}
	m.profile.mu.Lock()
	defer m.profile.mu.Unlock()
	current := m.profile.user
	if m.profile.refreshToken == "" || current == nil || current.ID != user.ID || current.ID != verified.Sub || (current.Username != "" && current.Username != verified.Username) {
		return fmt.Errorf("publisher account changed while connecting")
	}
	return m.signers.commit(verified, token, m.profileBaseURL())
}
