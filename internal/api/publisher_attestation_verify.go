// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// publisher_attestation_verify.go verifies what Quardexus ID (IAM) says about
// publisher keys: the attestation "key K belongs to user S of deployment I
// (@name)" and the signed list of revoked keys. Both are compact EdDSA JWS
// checked with the attestation public keys built into this build
// (attestationPins), never with keys fetched at run time. Only the Go standard
// library is involved, and the received bytes are verified before any JSON is read.
package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/qsign"
)

const (
	attestationAlg            = "EdDSA"
	attestationTyp            = "qdx-publisher-attestation+jwt"
	revocationListTyp         = "qdx-publisher-revocations+jwt"
	attestationVersion        = 1
	maxAttestationTokenBytes  = 8 << 10
	maxRevocationListBytes    = 1 << 20
	maxAttestationUsernameLen = 64

	// Deployments a pin can belong to. Production keys are trusted always;
	// test keys only in --auth-test mode.
	attestationDeploymentProduction = "production"
	attestationDeploymentTest       = "test"
)

// attestationPin is one IAM attestation public key built into Multidex. A pin
// is a single line: the deployment it belongs to, the deployment id (the
// attestation's iss), the RFC 7638 thumbprint and the raw Ed25519 key, both
// unpadded base64url.
type attestationPin struct {
	Deployment string
	Issuer     string
	Kid        string
	X          string
}

// attestationPins is every attestation key this build trusts, one line per key.
//
// Production pins are always trusted once configured. Test-deployment pins
// (used only when the host is explicitly started with --auth-test) are not
// checked into the public repository; local/CI builds supply them via an
// untracked or internal overlay file (see .gitignore).
var attestationPins = []attestationPin{
	{Deployment: attestationDeploymentProduction, Issuer: "iam:c5eecd4c-41c4-4567-8aa6-f839b4103764",
		Kid: "l7BtcNbTGOztAZTTbhXdx6flSHXpIMSEoc_41_0hV3k", X: "mR71HMJWD8sr2AoCVlWJava0cW-iYnc8bjCuxPIOgpA"},
}

var (
	attestationIssuerRe    = regexp.MustCompile(`^iam:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	attestationSubRe       = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	attestationChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	attestationB64         = base64.RawURLEncoding.Strict()
)

// attestationPinsFor returns the pins a process trusts: production always,
// the test deployment's only in --auth-test mode.
func attestationPinsFor(pins []attestationPin, testMode bool) []attestationPin {
	out := make([]attestationPin, 0, len(pins))
	for _, pin := range pins {
		if pin.Deployment == attestationDeploymentProduction || testMode && pin.Deployment == attestationDeploymentTest {
			out = append(out, pin)
		}
	}
	return out
}

// attestationThumbprint is the RFC 7638 thumbprint IAM uses as kid.
func attestationThumbprint(x string) string {
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type attestationKey struct {
	issuer string
	public ed25519.PublicKey
}

// attestationKeyring is the set of attestation keys one process trusts.
type attestationKeyring struct {
	keys    map[string]attestationKey
	issuers map[string]bool
}

func newAttestationKeyring(pins []attestationPin) (*attestationKeyring, error) {
	ring := &attestationKeyring{keys: map[string]attestationKey{}, issuers: map[string]bool{}}
	for _, pin := range pins {
		if err := validateAttestationPin(pin); err != nil {
			return nil, err
		}
		if previous, exists := ring.keys[pin.Kid]; exists {
			if previous.issuer != pin.Issuer {
				return nil, fmt.Errorf("attestation key %s is pinned for two deployments", pin.Kid)
			}
			continue
		}
		raw, _ := attestationB64.DecodeString(pin.X)
		ring.keys[pin.Kid] = attestationKey{issuer: pin.Issuer, public: ed25519.PublicKey(raw)}
		ring.issuers[pin.Issuer] = true
	}
	return ring, nil
}

func validateAttestationPin(pin attestationPin) error {
	if pin.Deployment != attestationDeploymentProduction && pin.Deployment != attestationDeploymentTest {
		return fmt.Errorf("attestation pin %q has an unknown deployment %q", pin.Kid, pin.Deployment)
	}
	if !attestationIssuerRe.MatchString(pin.Issuer) {
		return fmt.Errorf("attestation pin %q has an invalid issuer %q", pin.Kid, pin.Issuer)
	}
	raw, err := attestationB64.DecodeString(pin.X)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return fmt.Errorf("attestation pin %q is not a raw Ed25519 key", pin.Kid)
	}
	if pin.Kid != attestationThumbprint(pin.X) {
		return fmt.Errorf("attestation pin %q does not match the thumbprint of its key", pin.Kid)
	}
	return nil
}

func (ring *attestationKeyring) empty() bool { return ring == nil || len(ring.keys) == 0 }

func (ring *attestationKeyring) trustsIssuer(issuer string) bool {
	return ring != nil && ring.issuers[issuer]
}

// verifiedAttestation is an attestation whose signature and payload checked
// out. Identity is (Issuer, Sub); Username is for display only.
type verifiedAttestation struct {
	Issuer      string `json:"issuer"`
	Sub         string `json:"sub"`
	Username    string `json:"username"`
	Pubkey      string `json:"pubkey"`
	Fingerprint string `json:"fingerprint"`
	Kid         string `json:"kid"`
	IssuedAt    int64  `json:"iat"`
}

func (a *verifiedAttestation) sameAccount(other *verifiedAttestation) bool {
	return a != nil && other != nil && a.Issuer == other.Issuer && a.Sub == other.Sub
}

// jwsParts splits and strictly decodes a compact JWS and checks its header
// and signature with the keyring. It returns the decoded payload and the key.
func (ring *attestationKeyring) verifyJWS(token, typ string, maxBytes int) ([]byte, string, attestationKey, error) {
	if ring.empty() {
		return nil, "", attestationKey{}, errors.New("this build trusts no attestation key")
	}
	if token == "" || len(token) > maxBytes {
		return nil, "", attestationKey{}, errors.New("not a compact JWS of a bounded size")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, "", attestationKey{}, errors.New("not a compact JWS")
	}
	headerRaw, err := attestationB64.DecodeString(parts[0])
	if err != nil {
		return nil, "", attestationKey{}, errors.New("JWS header is not strict base64url")
	}
	var header struct {
		Alg *string `json:"alg"`
		Typ *string `json:"typ"`
		Kid *string `json:"kid"`
	}
	if err := decodeExactJSON(headerRaw, &header); err != nil || header.Alg == nil || header.Typ == nil || header.Kid == nil {
		return nil, "", attestationKey{}, errors.New("JWS header must hold exactly alg, typ and kid")
	}
	if *header.Alg != attestationAlg || *header.Typ != typ {
		return nil, "", attestationKey{}, fmt.Errorf("JWS is not a %s signed with %s", typ, attestationAlg)
	}
	key, ok := ring.keys[*header.Kid]
	if !ok {
		return nil, "", attestationKey{}, fmt.Errorf("attestation key %q is not built into this Multidex", *header.Kid)
	}
	signature, err := attestationB64.DecodeString(parts[2])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, "", attestationKey{}, errors.New("JWS signature is not a strict base64url Ed25519 signature")
	}
	if !ed25519.Verify(key.public, []byte(parts[0]+"."+parts[1]), signature) {
		return nil, "", attestationKey{}, errors.New("attestation signature does not verify")
	}
	payload, err := attestationB64.DecodeString(parts[1])
	if err != nil {
		return nil, "", attestationKey{}, errors.New("JWS payload is not strict base64url")
	}
	return payload, *header.Kid, key, nil
}

// verifyAttestation checks one compact EdDSA JWS attestation token (header,
// signature, pinned key, issuer, subject and key fields). Binding to a
// package's author key and the revocation check are performed by the caller.
func (ring *attestationKeyring) verifyAttestation(token string) (*verifiedAttestation, error) {
	payloadRaw, kid, key, err := ring.verifyJWS(token, attestationTyp, maxAttestationTokenBytes)
	if err != nil {
		return nil, err
	}
	var payload struct {
		V           *int64  `json:"v"`
		Iss         *string `json:"iss"`
		Sub         *string `json:"sub"`
		Username    *string `json:"username"`
		Pubkey      *string `json:"pubkey"`
		Fingerprint *string `json:"fingerprint"`
		Iat         *int64  `json:"iat"`
		Kid         *string `json:"kid"`
	}
	if err := decodeExactJSON(payloadRaw, &payload); err != nil || payload.V == nil || payload.Iss == nil || payload.Sub == nil ||
		payload.Username == nil || payload.Pubkey == nil || payload.Fingerprint == nil || payload.Iat == nil || payload.Kid == nil {
		return nil, errors.New("attestation payload must hold exactly v, iss, sub, username, pubkey, fingerprint, iat and kid")
	}
	if *payload.V != attestationVersion {
		return nil, fmt.Errorf("unsupported attestation version %d", *payload.V)
	}
	if *payload.Iss != key.issuer {
		return nil, errors.New("attestation of another deployment")
	}
	if *payload.Kid != kid {
		return nil, errors.New("attestation kid differs from its header")
	}
	if !attestationSubRe.MatchString(*payload.Sub) {
		return nil, errors.New("attestation sub is not a decimal user id")
	}
	if err := checkAttestationUsername(*payload.Username); err != nil {
		return nil, err
	}
	public, err := parseCanonicalPublisherKey(*payload.Pubkey)
	if err != nil {
		return nil, errors.New("attestation pubkey is not a raw Ed25519 key")
	}
	if *payload.Fingerprint != qsign.Fingerprint(public) {
		return nil, errors.New("attestation fingerprint does not match its key")
	}
	if *payload.Iat <= 0 {
		return nil, errors.New("attestation iat is not a time")
	}
	return &verifiedAttestation{Issuer: *payload.Iss, Sub: *payload.Sub, Username: *payload.Username, Pubkey: *payload.Pubkey,
		Fingerprint: *payload.Fingerprint, Kid: kid, IssuedAt: *payload.Iat}, nil
}

func checkAttestationUsername(username string) error {
	if username == "" || len(username) > maxAttestationUsernameLen || !utf8.ValidString(username) {
		return errors.New("attestation username is empty or not displayable")
	}
	for _, r := range username {
		if r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0 || r == 0x2028 || r == 0x2029 || r >= 0x200b && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
			return errors.New("attestation username is empty or not displayable")
		}
	}
	return nil
}

// parseCanonicalPublisherKey accepts exactly the base64url (no padding)
// encoding of a raw 32-byte Ed25519 key, as signature.json and IAM write it.
func parseCanonicalPublisherKey(value string) (ed25519.PublicKey, error) {
	raw, err := attestationB64.DecodeString(value)
	if err != nil || len(raw) != ed25519.PublicKeySize || base64.RawURLEncoding.EncodeToString(raw) != value {
		return nil, errors.New("not a raw Ed25519 public key")
	}
	return ed25519.PublicKey(raw), nil
}

// revocationList is IAM's signed list of revoked publisher keys.
type revocationList struct {
	Issuer   string       `json:"issuer"`
	IssuedAt int64        `json:"issued_at"`
	Kid      string       `json:"kid"`
	Revoked  []revokedKey `json:"revoked"`
	byKey    map[string]int64
}

type revokedKey struct {
	Fingerprint string `json:"fingerprint"`
	Pubkey      string `json:"pubkey"`
	RevokedAt   int64  `json:"revoked_at"`
}

func (list *revocationList) revokedAt(pubkey string) (int64, bool) {
	if list == nil {
		return 0, false
	}
	at, revoked := list.byKey[pubkey]
	return at, revoked
}

func (ring *attestationKeyring) verifyRevocationList(token string) (*revocationList, error) {
	payloadRaw, kid, key, err := ring.verifyJWS(token, revocationListTyp, maxRevocationListBytes)
	if err != nil {
		return nil, err
	}
	var payload struct {
		V        *int64            `json:"v"`
		Iss      *string           `json:"iss"`
		IssuedAt *int64            `json:"issued_at"`
		Kid      *string           `json:"kid"`
		Revoked  []json.RawMessage `json:"revoked"`
	}
	if err := decodeExactJSON(payloadRaw, &payload); err != nil || payload.V == nil || payload.Iss == nil || payload.IssuedAt == nil || payload.Kid == nil || payload.Revoked == nil {
		return nil, errors.New("revocation list must hold exactly v, iss, issued_at, kid and revoked")
	}
	if *payload.V != attestationVersion || *payload.Iss != key.issuer || *payload.Kid != kid || *payload.IssuedAt <= 0 {
		return nil, errors.New("revocation list of another deployment, version or key")
	}
	list := &revocationList{Issuer: *payload.Iss, IssuedAt: *payload.IssuedAt, Kid: kid, Revoked: make([]revokedKey, 0, len(payload.Revoked)), byKey: map[string]int64{}}
	for _, raw := range payload.Revoked {
		var item struct {
			Fingerprint *string `json:"fingerprint"`
			Pubkey      *string `json:"pubkey"`
			RevokedAt   *int64  `json:"revoked_at"`
		}
		if err := decodeExactJSON(raw, &item); err != nil || item.Fingerprint == nil || item.Pubkey == nil || item.RevokedAt == nil {
			return nil, errors.New("revoked key must hold exactly fingerprint, pubkey and revoked_at")
		}
		public, err := parseCanonicalPublisherKey(*item.Pubkey)
		if err != nil {
			return nil, errors.New("revoked key is not a raw Ed25519 key")
		}
		if *item.Fingerprint != qsign.Fingerprint(public) {
			return nil, errors.New("revocation fingerprint does not match its key")
		}
		list.Revoked = append(list.Revoked, revokedKey{Fingerprint: *item.Fingerprint, Pubkey: *item.Pubkey, RevokedAt: *item.RevokedAt})
		list.byKey[*item.Pubkey] = *item.RevokedAt
	}
	return list, nil
}

// decodeExactJSON decodes one JSON object without unknown members or
// trailing data.
func decodeExactJSON(raw []byte, target interface{}) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

// publisherProofMessage builds the canonical challenge payload a device signs
// to prove possession of the key it asks IAM to attest. The fields are checked
// first so the device never signs arbitrary server-controlled text.
func publisherProofMessage(issuer, sub, pubkey, challenge string) ([]byte, error) {
	if !attestationIssuerRe.MatchString(issuer) || !attestationSubRe.MatchString(sub) || !attestationChallengeRe.MatchString(challenge) {
		return nil, errors.New("attestation challenge fields are not well-formed")
	}
	if _, err := parseCanonicalPublisherKey(pubkey); err != nil {
		return nil, err
	}
	return []byte("quardexus.publisher-key.proof.v1\niss=" + issuer + "\nsub=" + sub + "\npubkey=" + pubkey + "\nchallenge=" + challenge), nil
}
