// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Secrets are sealed one value at a time with a random 256-bit data key:
//
//	"keystore-v1:" + base64(keyID[8] || nonce[12] || AES-256-GCM(plain))
//
// with "keystore-v1:" || keyID as associated data. The data key belongs to
// the OS user and lives in the OS key store: Windows Credential Manager, the
// macOS Keychain or the Secret Service on Linux. A system without any key
// store (a server without a desktop session, a daemon without a D-Bus
// session) keeps the key in an owner-only file next to the data instead; that
// is an explicit mode, logged once and shown in the status, never a silent
// fallback. Plaintext is never written. A key store that exists but cannot be
// used right now (a locked keychain after automatic login) leaves secrets
// locked; no new key is created then.
//
// Values of the earlier formats stay readable: "dpapi-v1:" (Windows DPAPI of
// the current user) and "user-file-v1:" (base64 in owner-only files on Linux
// and macOS).

const (
	keystorePrefix = "keystore-v1:"
	userFilePrefix = "user-file-v1:"
	dpapiPrefix    = "dpapi-v1:"

	dataKeyBytes  = 32
	keyIDBytes    = 8
	gcmNonceBytes = 12
	gcmTagBytes   = 16

	// storedKeyPrefix versions the text kept in a key store or key file. The
	// key is stored as ASCII so that every store and tool hands it back
	// byte-exact.
	storedKeyPrefix = "multidex-data-key-v1:"

	// keyStoreTimeout bounds one key lookup or creation, including a slow or
	// hanging key store; past it the store counts as unavailable.
	keyStoreTimeout = 15 * time.Second
	// keyStoreRetryInterval spaces out the queries to a store that failed, and
	// the reloads for a key id that the store did not hold.
	keyStoreRetryInterval = 5 * time.Minute
)

// Key locations reported by the status.
const (
	LocationCredentialManager = "windows-credential-manager"
	LocationKeychain          = "keychain"
	LocationSecretService     = "secret-service"
	LocationFile              = "file"
	LocationTestFile          = "test-file"
	LocationTestMemory        = "test-memory"
)

var (
	// errDataKeyNotFound is a key store's answer that it holds no data key.
	errDataKeyNotFound = errors.New("the key store holds no Multidex data key")
	// errNoKeyStore is a key store's answer that this system has none at all:
	// no desktop session, no D-Bus session bus, no Secret Service, no default
	// keychain, no logon session for Credential Manager. Only then is the
	// data key kept in a file.
	errNoKeyStore = errors.New("this system has no key store")

	// The finer reasons of a LockedError, matched with errors.Is.
	errKeyStoreUnavailable = errors.New("the key store is unavailable")
	errDataKeyMissing      = errors.New("the data key that sealed this value is not on this computer or for this user")

	errProtectedValueCorrupt = &corruptError{text: "the protected value is corrupt or was altered"}
)

// keyStore keeps the per-user data key. A store never interprets the values:
// they are the ASCII text made by encodeStoredKey.
type keyStore interface {
	// describe names the store in log lines and errors.
	describe() string
	// load returns every stored data-key value (normally exactly one),
	// errDataKeyNotFound when there is none, errNoKeyStore when this system
	// has no such store, or another error when the store cannot be used now.
	load(ctx context.Context) ([][]byte, error)
	// create stores value only if no data key exists yet. It never replaces
	// or deletes a stored key. Success does not mean that this value won a
	// race with another process: the caller reads the store again.
	create(ctx context.Context, value []byte) error
}

type dataKeyID [keyIDBytes]byte

// keystoreProtector seals and opens values for one process. It loads the
// data keys once and keeps them in memory; the store is asked again only to
// create the key, after a failure (at most once per retry interval) or for a
// value sealed with a key it has not seen.
type keystoreProtector struct {
	store     keyStore // the OS (or test) key store; nil when there is none
	storeKind string   // location of store
	noStore   string   // why there is no key store (store nil or absent)
	// fileKey is the explicit key file used when there is no key store; nil
	// when the process has none configured (unit tests).
	fileKey *fileKeyStore
	logf    func(format string, args ...any)
	now     func() time.Time
	random  io.Reader
	timeout time.Duration

	mu           sync.Mutex
	keys         map[dataKeyID]cipher.AEAD
	storeKeys    map[dataKeyID]bool
	fileKeys     map[dataKeyID]bool
	sealID       dataKeyID
	sealReady    bool
	sealFromFile bool
	storeAbsent  bool      // the store said this system has none
	storeProbed  bool      // the store answered at least once
	pausedUntil  time.Time // no store query before this after a failure
	failure      string    // why the store could not be used
	lookupAfter  time.Time // next reload for an unknown key id
	fileChecked  bool      // the key file was read for opening
	fileFailure  string    // why the key file could not be used
	fileLogged   bool
}

// newKeystoreProtector uses store (labelled kind), or the explicit key file
// when store is nil (noStore says why). logf receives at most one line about
// the key file and one line when this process creates a data key.
func newKeystoreProtector(store keyStore, kind, noStore string, fileKey *fileKeyStore, logf func(string, ...any)) *keystoreProtector {
	return &keystoreProtector{
		store: store, storeKind: kind, noStore: noStore, fileKey: fileKey, logf: logf,
		now: time.Now, random: rand.Reader, timeout: keyStoreTimeout,
		keys: make(map[dataKeyID]cipher.AEAD), storeKeys: make(map[dataKeyID]bool), fileKeys: make(map[dataKeyID]bool),
	}
}

func (p *keystoreProtector) seal(plain []byte) (string, error) {
	aead, id, err := p.sealingKey()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcmNonceBytes)
	if _, err := io.ReadFull(p.random, nonce); err != nil {
		return "", fmt.Errorf("protect user secret: read a random nonce: %v", err)
	}
	blob := make([]byte, 0, keyIDBytes+gcmNonceBytes+len(plain)+gcmTagBytes)
	blob = append(append(blob, id[:]...), nonce...)
	blob = aead.Seal(blob, nonce, plain, associatedData(id))
	return keystorePrefix + base64.RawStdEncoding.EncodeToString(blob), nil
}

func (p *keystoreProtector) open(encoded string) ([]byte, error) {
	switch {
	case strings.HasPrefix(encoded, keystorePrefix):
		return p.openSealed(strings.TrimPrefix(encoded, keystorePrefix))
	case strings.HasPrefix(encoded, userFilePrefix):
		plain, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encoded, userFilePrefix))
		if err != nil || len(plain) == 0 {
			return nil, corrupt("decode protected user secret")
		}
		return plain, nil
	case strings.HasPrefix(encoded, dpapiPrefix):
		return openDPAPI(encoded)
	default:
		return nil, corrupt("unsupported user-secret protection scheme")
	}
}

func (p *keystoreProtector) openSealed(payload string) ([]byte, error) {
	blob, err := base64.RawStdEncoding.DecodeString(payload)
	if err != nil || len(blob) < keyIDBytes+gcmNonceBytes+gcmTagBytes {
		return nil, corrupt("decode protected user secret")
	}
	var id dataKeyID
	copy(id[:], blob)
	aead, err := p.openingKey(id)
	if err != nil {
		return nil, fmt.Errorf("open protected user secret: %w", err)
	}
	nonce, sealed := blob[keyIDBytes:keyIDBytes+gcmNonceBytes], blob[keyIDBytes+gcmNonceBytes:]
	plain, err := aead.Open(nil, nonce, sealed, associatedData(id))
	if err != nil {
		return nil, fmt.Errorf("open protected user secret: %w", errProtectedValueCorrupt)
	}
	return plain, nil
}

// sealingKey returns the key new values are sealed with, creating it on
// first use in the key store, or in the key file when there is no store.
func (p *keystoreProtector) sealingKey() (cipher.AEAD, dataKeyID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealReady {
		return p.keys[p.sealID], p.sealID, nil
	}
	if p.store != nil && !p.storeAbsent {
		if !p.queryAllowedLocked() {
			return nil, dataKeyID{}, p.unavailableLocked()
		}
		err := p.loadStoreLocked(true)
		switch {
		case err == nil:
			return p.keys[p.sealID], p.sealID, nil
		case errors.Is(err, errNoKeyStore):
			p.markAbsentLocked(err)
		default:
			// A store that exists but cannot be used now: secrets stay locked
			// and no key is created anywhere else.
			p.pauseLocked(err)
			return nil, dataKeyID{}, p.unavailableLocked()
		}
	}
	if p.fileKey == nil {
		return nil, dataKeyID{}, lockedUnavailable("there is no key store (" + p.noStore + ") and no key file")
	}
	values, created, err := p.fileKey.load(true, p.random)
	if err != nil {
		p.fileFailure = oneLine(err.Error())
		return nil, dataKeyID{}, lockedUnavailable("the key file cannot be used: " + p.fileFailure)
	}
	ids, err := p.installLocked(values, p.fileKeys)
	if err != nil {
		p.fileFailure = oneLine(err.Error())
		return nil, dataKeyID{}, lockedUnavailable("the key file cannot be used: " + p.fileFailure)
	}
	p.fileChecked = true
	p.chooseSealLocked(ids, true)
	if !p.fileLogged {
		p.fileLogged = true
		verb := "is kept"
		if created {
			verb = "was created"
		}
		p.logf("Protected material: this system has no key store (%s); the Multidex data key %s in the owner-only file %s", p.noStore, verb, p.fileKey.path)
	}
	return p.keys[p.sealID], p.sealID, nil
}

// openingKey returns the key a value names. Opening never creates a key and
// never changes a store or the key file.
func (p *keystoreProtector) openingKey(id dataKeyID) (cipher.AEAD, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if aead, ok := p.keys[id]; ok {
		return aead, nil
	}
	if p.fileKey != nil && !p.fileChecked {
		p.fileChecked = true
		if values, _, err := p.fileKey.load(false, nil); err == nil {
			_, _ = p.installLocked(values, p.fileKeys)
		} else if !errors.Is(err, errDataKeyNotFound) {
			p.fileFailure = oneLine(err.Error())
		}
		if aead, ok := p.keys[id]; ok {
			return aead, nil
		}
	}
	if p.store == nil || p.storeAbsent {
		reason := "no key store holds it (" + p.noStore + ")"
		if p.fileKey != nil {
			reason += " and the key file does not"
		}
		if p.fileFailure != "" {
			reason += " (key file: " + p.fileFailure + ")"
		}
		return nil, lockedKeyMissingWithoutStore(reason)
	}
	if !p.queryAllowedLocked() {
		return nil, p.unavailableLocked()
	}
	if p.now().Before(p.lookupAfter) {
		return nil, lockedKeyMissing(p.store.describe() + " does not hold it")
	}
	err := p.loadStoreLocked(false)
	switch {
	case err == nil, errors.Is(err, errDataKeyNotFound):
	case errors.Is(err, errNoKeyStore):
		p.markAbsentLocked(err)
		return nil, lockedKeyMissingWithoutStore("no key store holds it (" + p.noStore + ")")
	default:
		p.pauseLocked(err)
		return nil, p.unavailableLocked()
	}
	if aead, ok := p.keys[id]; ok {
		return aead, nil
	}
	p.lookupAfter = p.now().Add(keyStoreRetryInterval)
	return nil, lockedKeyMissing(p.store.describe() + " does not hold it")
}

func (p *keystoreProtector) queryAllowedLocked() bool {
	return p.store != nil && !p.storeAbsent && !p.now().Before(p.pausedUntil)
}

func (p *keystoreProtector) pauseLocked(err error) {
	p.pausedUntil = p.now().Add(keyStoreRetryInterval)
	p.failure = p.store.describe() + ": " + oneLine(err.Error())
}

func (p *keystoreProtector) markAbsentLocked(err error) {
	p.storeAbsent = true
	p.noStore = p.store.describe() + ": " + oneLine(err.Error())
}

func (p *keystoreProtector) unavailableLocked() error {
	return lockedUnavailable(p.failure)
}

// loadStoreLocked caches every valid data key the store holds. With create it
// first creates a key when the store holds none. A successful load makes a
// store key the sealing key.
func (p *keystoreProtector) loadStoreLocked(create bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	values, err := p.store.load(ctx)
	if create && errors.Is(err, errDataKeyNotFound) {
		values, err = p.createLocked(ctx)
	}
	if err != nil {
		if errors.Is(err, errDataKeyNotFound) {
			p.storeProbed = true
		}
		return err
	}
	p.storeProbed = true
	ids, err := p.installLocked(values, p.storeKeys)
	if err != nil {
		return err
	}
	p.chooseSealLocked(ids, false)
	return nil
}

func (p *keystoreProtector) createLocked(ctx context.Context) ([][]byte, error) {
	key := make([]byte, dataKeyBytes)
	if _, err := io.ReadFull(p.random, key); err != nil {
		return nil, fmt.Errorf("generate a data key: %v", err)
	}
	createErr := p.store.create(ctx, encodeStoredKey(key))
	// Create only if absent, then read again: when another process stored
	// its key first, every process continues with the stored one.
	values, err := p.store.load(ctx)
	switch {
	case err == nil:
	case createErr != nil:
		return nil, createErr
	case errors.Is(err, errDataKeyNotFound):
		return nil, errors.New("it did not keep the new data key")
	default:
		return nil, err
	}
	for _, value := range values {
		if stored, ok := decodeStoredKey(value); ok && bytes.Equal(stored, key) {
			p.logf("Protected material: created the Multidex data key (%s)", p.store.describe())
			break
		}
	}
	return values, nil
}

// installLocked caches every valid key of values for opening and records
// their source; it returns their ids.
func (p *keystoreProtector) installLocked(values [][]byte, source map[dataKeyID]bool) ([]dataKeyID, error) {
	var ids []dataKeyID
	for _, value := range values {
		key, ok := decodeStoredKey(value)
		if !ok {
			continue
		}
		aead, err := newDataKeyAEAD(key)
		if err != nil {
			continue
		}
		id := keyIDOf(key)
		p.keys[id] = aead
		source[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, errors.New("it holds a Multidex data key in an unknown format, which is left untouched")
	}
	return ids, nil
}

// chooseSealLocked makes the lowest id of ids the sealing key. Should a store
// ever hold two keys, every process seals with the same one and values sealed
// with the other stay readable: each value names its key. A key of the store
// is preferred to one of the key file.
func (p *keystoreProtector) chooseSealLocked(ids []dataKeyID, fromFile bool) {
	if p.sealReady && p.sealFromFile == fromFile {
		ids = append(ids, p.sealID)
	} else if p.sealReady && fromFile {
		return
	}
	lowest := ids[0]
	for _, id := range ids[1:] {
		if bytes.Compare(id[:], lowest[:]) < 0 {
			lowest = id
		}
	}
	p.sealID, p.sealReady, p.sealFromFile = lowest, true, fromFile
}

// KeyStoreState is what the status reports about the data key.
type KeyStoreState struct {
	// Location is where the data key lives: one of the Location* constants.
	Location string `json:"location"`
	// Available: new secrets can be sealed and secrets sealed with this
	// key store's key open. False while the key store is locked or does not
	// answer.
	Available bool `json:"available"`
	// Reason says why the key store is unavailable.
	Reason string `json:"reason,omitempty"`
	// KeyFile: the explicit key file exists (an installation that ran or runs
	// without a key store).
	KeyFile bool `json:"key_file,omitempty"`
}

// state reports the key location and availability. It may ask the key store
// once (without creating a key) when it has not been asked yet.
func (p *keystoreProtector) state() KeyStoreState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.store != nil && !p.storeAbsent && !p.storeProbed && !p.sealReady && p.queryAllowedLocked() {
		switch err := p.loadStoreLocked(false); {
		case err == nil, errors.Is(err, errDataKeyNotFound):
		case errors.Is(err, errNoKeyStore):
			p.markAbsentLocked(err)
		default:
			p.pauseLocked(err)
		}
	}
	state := KeyStoreState{}
	if p.fileKey != nil {
		state.KeyFile = p.fileKey.exists()
	}
	if p.store != nil && !p.storeAbsent {
		state.Location = p.storeKind
		if p.now().Before(p.pausedUntil) && !p.sealReady {
			state.Reason = p.failure
		} else {
			state.Available = true
		}
		return state
	}
	state.Location = LocationFile
	switch {
	case p.fileKey == nil:
		state.Reason = "there is no key store (" + p.noStore + ") and no key file"
	case p.fileFailure != "" && !p.sealReady:
		state.Reason = "the key file cannot be used: " + p.fileFailure
	default:
		state.Available = true
	}
	return state
}

func encodeStoredKey(key []byte) []byte {
	return []byte(storedKeyPrefix + base64.RawURLEncoding.EncodeToString(key))
}

func decodeStoredKey(value []byte) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(string(value), storedKeyPrefix)
	if !ok {
		return nil, false
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != dataKeyBytes {
		return nil, false
	}
	return key, true
}

func keyIDOf(key []byte) dataKeyID {
	sum := sha256.Sum256(append([]byte("quardexus-multidex-data-key-id-v1\x00"), key...))
	var id dataKeyID
	copy(id[:], sum[:])
	return id
}

// associatedData binds the format version and the key id to the ciphertext.
func associatedData(id dataKeyID) []byte {
	return append([]byte(keystorePrefix), id[:]...)
}

func newDataKeyAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// oneLine keeps a store's error text to one bounded log line.
func oneLine(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > 300 {
		text = strings.ToValidUTF8(text[:300], "") + "..."
	}
	return text
}
