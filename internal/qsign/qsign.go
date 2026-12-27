// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package qsign is the cryptographic foundation of Multidex packages, store
// catalogs and peers: a persistent Ed25519 node/author identity, detached
// signatures, short fingerprints and pairing codes, and helpers to sign and
// verify HTTP response bodies. It deliberately uses only the standard library.
package qsign

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// b64 is URL-safe base64 without padding — compact and safe in headers and JSON.
var b64 = base64.RawURLEncoding

// Identity is a persistent Ed25519 keypair identifying a node or a package author.
type Identity struct {
	pub       ed25519.PublicKey
	priv      ed25519.PrivateKey
	createdAt time.Time
}

// identityFile is the on-disk representation. The private key never leaves the
// machine and is never emitted by any API.
type identityFile struct {
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
	CreatedAt  string `json:"created_at"`
}

// LoadOrCreate reads the identity at path, or generates and persists a new one
// (0600) if none exists. path is a JSON file, e.g. <dataDir>/identity.json.
func LoadOrCreate(path string) (*Identity, error) {
	if data, err := os.ReadFile(path); err == nil {
		var f identityFile
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("parse identity %s: %w", path, err)
		}
		pub, err := b64.DecodeString(f.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("identity %s: bad public key", path)
		}
		priv, err := b64.DecodeString(f.PrivateKey)
		if err != nil || len(priv) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("identity %s: bad private key", path)
		}
		created, _ := time.Parse(time.RFC3339, f.CreatedAt)
		return &Identity{pub: pub, priv: priv, createdAt: created}, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	id := &Identity{pub: pub, priv: priv, createdAt: time.Now().UTC()}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f := identityFile{
		PublicKey:  b64.EncodeToString(pub),
		PrivateKey: b64.EncodeToString(priv),
		CreatedAt:  id.createdAt.Format(time.RFC3339),
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".identity-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	return id, nil
}

// Public returns the Ed25519 public key.
func (id *Identity) Public() ed25519.PublicKey { return id.pub }

// PublicString returns the base64url public key (the value put on the wire).
func (id *Identity) PublicString() string { return b64.EncodeToString(id.pub) }

// Fingerprint returns the short, human-comparable fingerprint of the public key.
func (id *Identity) Fingerprint() string { return Fingerprint(id.pub) }

// Sign returns a base64url detached signature over msg.
func (id *Identity) Sign(msg []byte) string {
	return b64.EncodeToString(ed25519.Sign(id.priv, msg))
}

// Fingerprint is hex(SHA-256(pub)) truncated to 16 chars, grouped for reading:
// "a1b2c3d4-e5f6a7b8". Two humans can compare it out loud.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	h := hex.EncodeToString(sum[:])[:16]
	return h[:8] + "-" + h[8:16]
}

// ParsePublic decodes a base64url public key. Other spellings of the same bytes
// are refused: keys are compared, trusted and revoked by their text.
func ParsePublic(s string) (ed25519.PublicKey, error) {
	raw, err := b64.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("invalid public key length")
	}
	if b64.EncodeToString(raw) != s {
		return nil, errors.New("public key is not in its canonical spelling")
	}
	return ed25519.PublicKey(raw), nil
}

// Verify checks a base64url detached signature made by pubB64 over msg.
func Verify(pubB64 string, msg []byte, sigB64 string) bool {
	pub, err := ParsePublic(pubB64)
	if err != nil {
		return false
	}
	sig, err := b64.DecodeString(strings.TrimSpace(sigB64))
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, msg, sig)
}

// SAS derives the pairing code of two public keys. It is symmetric (the inputs
// are sorted) so both peers compute the same code and can read it to each other
// to detect a man-in-the-middle during pairing.
//
// Its 30 digits carry almost 100 bits: whoever sits in the middle can try own
// keys against both sides, so a short code could be matched by search.
func SAS(a, b ed25519.PublicKey) string {
	first, second := a, b
	if subtle.ConstantTimeCompare(a, b) != 1 && lexLess(b, a) {
		first, second = b, a
	}
	h := sha256.New()
	h.Write([]byte("qsign.sas.v2"))
	h.Write(first)
	h.Write(second)
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	digits := fmt.Sprintf("%030d", new(big.Int).Mod(new(big.Int).SetBytes(h.Sum(nil)), limit))
	groups := make([]string, 0, 6)
	for group := range slices.Chunk([]byte(digits), 5) {
		groups = append(groups, string(group))
	}
	return strings.Join(groups, "-")
}

func lexLess(a, b []byte) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// ── Key rotation ─────────────────────────────────────────────────────────────

// RotationProof attests that a new key supersedes an old one. It is signed by
// the OLD key, so a verifier who already trusts the old key can follow the
// chain to the new key without a fresh out-of-band pairing.
type RotationProof struct {
	OldPubkey string `json:"old_pubkey"`
	NewPubkey string `json:"new_pubkey"`
	CreatedAt string `json:"created_at"`
	Signature string `json:"signature"`
}

func rotationInput(oldPub, newPub, createdAt string) []byte {
	return []byte("qsign.rotate.v1\nold=" + oldPub + "\nnew=" + newPub + "\ncreated_at=" + createdAt)
}

// Rotate signs a proof that newPub supersedes this identity's key.
func (id *Identity) Rotate(newPub ed25519.PublicKey, now time.Time) RotationProof {
	oldB64 := id.PublicString()
	newB64 := b64.EncodeToString(newPub)
	created := now.UTC().Format(time.RFC3339)
	return RotationProof{
		OldPubkey: oldB64,
		NewPubkey: newB64,
		CreatedAt: created,
		Signature: id.Sign(rotationInput(oldB64, newB64, created)),
	}
}

// VerifyRotation confirms the old key signed the transition to the new key.
func VerifyRotation(p RotationProof) error {
	if p.OldPubkey == "" || p.NewPubkey == "" {
		return errors.New("rotation proof missing keys")
	}
	if !Verify(p.OldPubkey, rotationInput(p.OldPubkey, p.NewPubkey, p.CreatedAt), p.Signature) {
		return errors.New("rotation proof not signed by the old key")
	}
	return nil
}

// ── HTTP body signing ────────────────────────────────────────────────────────

// Signature header names carried on signed store responses. These established
// wire names stay unchanged when package filenames move to .qbox, so existing
// peers can still authenticate the exact same response bytes.
const (
	HeaderPubkey    = "X-Qdex-Pubkey"
	HeaderTimestamp = "X-Qdex-Timestamp"
	HeaderSignature = "X-Qdex-Signature"
	HeaderRequest   = "X-Qdex-Request"

	// MaxClockSkew bounds how stale a signed response may be, blocking replay.
	MaxClockSkew = 5 * time.Minute
)

// bodyDigestInput builds the canonical bytes signed for an HTTP body: the body
// digest, the timestamp, and the request path, each on its own line. Binding
// the path stops a signed catalog from being replayed as a blob and vice versa.
func bodyDigestInput(path, timestamp string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(hex.EncodeToString(sum[:]) + "\n" + timestamp + "\n" + path)
}

// CallPath is what a request to one device is signed over instead of the bare
// path: with the receiver and an id in it nobody can pass the request on to
// another device or send it twice.
func CallPath(path, receiver, request string) string {
	return path + "\nto=" + receiver + "\nrequest=" + request
}

// AnswerPath is what the answer to that very request is signed over.
func AnswerPath(path, request string) string { return path + "\nanswer=" + request }

// SignBody signs an HTTP response body and returns the header values to attach.
func (id *Identity) SignBody(path string, body []byte, now time.Time) (pub, timestamp, sig string) {
	timestamp = now.UTC().Format(time.RFC3339)
	sig = id.Sign(bodyDigestInput(path, timestamp, body))
	return id.PublicString(), timestamp, sig
}

// VerifyBody checks a signed HTTP body against the advertised public key,
// rejecting stale timestamps. It returns the verified public key on success so
// the caller can pin or compare it to a trusted peer.
func VerifyBody(pubB64, path, timestamp, sigB64 string, body []byte, now time.Time) (ed25519.PublicKey, error) {
	pub, err := ParsePublic(pubB64)
	if err != nil {
		return nil, fmt.Errorf("bad signer key: %w", err)
	}
	ts, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return nil, fmt.Errorf("bad timestamp: %w", err)
	}
	if d := now.Sub(ts); d > MaxClockSkew || d < -MaxClockSkew {
		return nil, fmt.Errorf("signature timestamp outside %s window", MaxClockSkew)
	}
	if !Verify(pubB64, bodyDigestInput(path, timestamp, body), sigB64) {
		return nil, errors.New("signature does not verify")
	}
	return pub, nil
}
