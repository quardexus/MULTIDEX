// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// publisher_attestation.go makes this installation's publisher key known to
// the user's Quardexus ID account. After a sign-in,
// or when the user asks, it asks IAM for a challenge, signs the proof with the
// author key and stores IAM's attestation with the corresponding local account
// signer. The older public author-attestation.json remains readable for upgrades.
// Packages carry the verified token (installer.AttestationName), allowing other
// installations to display the publisher as "@name".
package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qsign"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	authorAttestationFileName    = "author-attestation.json"
	publisherRevocationsFileName = "publisher-revocations.json"
	authorAttestationFileVersion = 1
	maxAuthorAttestationBytes    = 64 << 10
	maxPublisherRevocationsBytes = 4 << 20
	// A revocation list older than this is fetched again before a decision
	// that depends on an attestation; without a network the cached one holds.
	revocationRefreshAge   = 10 * time.Minute
	revocationFetchTimeout = 5 * time.Second
	attestationFlowTimeout = profileRequestBudget
	// publisherAttestationEvent tells the windows the publisher state changed.
	publisherAttestationEvent = "publisher_attestation"
)

// Publisher states shown to the user.
const (
	publisherStateLocal            = "local"
	publisherStateAttested         = "attested"
	publisherStateReauthRequired   = "reauth_required"
	publisherStateUsernameRequired = "username_required"
	publisherStateTaken            = "taken"
	publisherStateRevoked          = "revoked"
	publisherStateUnavailable      = "unavailable"
	publisherStateUntrusted        = "untrusted"
	publisherStateUnreachable      = "unreachable"
	publisherStateFailed           = "failed"
	publisherStateKeyUnavailable   = "key_unavailable"
)

type storedAuthorAttestation struct {
	Version     int    `json:"version"`
	Attestation string `json:"attestation"`
	Issuer      string `json:"issuer"`
	IAMURL      string `json:"iam_url"`
	FetchedAt   string `json:"fetched_at"`
}

// publisherAttestationView is the publisher state the windows show.
type publisherAttestationView struct {
	accountSub      string // session that requested this outcome; never sent to clients
	State           string `json:"state"`
	Username        string `json:"username,omitempty"`
	Issuer          string `json:"issuer,omitempty"`
	Sub             string `json:"sub,omitempty"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	LocalAuthorName string `json:"local_author_name,omitempty"`
	AccountMatches  *bool  `json:"account_matches,omitempty"`
	ConnectionState string `json:"connection_state,omitempty"`
	IAMURL          string `json:"iam_url,omitempty"`
	FetchedAt       string `json:"fetched_at,omitempty"`
	// ErrorCode is IAM's stable code (or iam_unreachable, untrusted_issuer…)
	// of the last attempt; with an attested publisher it reports an attempt
	// that did not change the attestation, such as another account.
	ErrorCode  string `json:"error_code,omitempty"`
	Error      string `json:"error,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
	Busy       bool   `json:"busy,omitempty"`
	TestMode   bool   `json:"test_mode,omitempty"`
	// Supported: this build holds attestation keys for this mode. Without
	// them nothing can be verified, so nothing is asked of IAM.
	Supported bool `json:"supported"`
}

type cachedRevocationList struct {
	Token     string `json:"token"`
	IssuedAt  int64  `json:"issued_at"`
	FetchedAt string `json:"fetched_at"`
}

type storedRevocationLists struct {
	Version int                             `json:"version"`
	Lists   map[string]cachedRevocationList `json:"lists"`
}

type publisherAttestationManager struct {
	dir         string
	testMode    bool
	keyring     *attestationKeyring
	authorKey   func() ed25519.PrivateKey
	deviceLabel func() string
	localName   func() string
	profile     *profileAuthManager
	signers     *publisherSignerStore
	publish     func(string, interface{})
	now         func() time.Time

	flow sync.Mutex // one attestation at a time

	mu      sync.Mutex
	last    *publisherAttestationView // outcome of the last attempt in this run
	running bool

	revMu        sync.Mutex
	revLoaded    bool
	revocations  map[string]*revocationList
	revTokens    map[string]cachedRevocationList
	revCheckedAt map[string]time.Time
}

func newPublisherAttestationManager(dir string, testMode bool, pins []attestationPin, authorKey func() ed25519.PrivateKey, profile *profileAuthManager, publish func(string, interface{})) *publisherAttestationManager {
	keyring, err := newAttestationKeyring(attestationPinsFor(pins, testMode))
	if err != nil {
		// A malformed pin is a build defect; TestAttestationPinsAreWellFormed
		// keeps it out of releases. Trust nothing rather than part of it.
		log.Printf("Warning: publisher attestation keys are invalid (%v); attestations are not recognised", err)
		keyring, _ = newAttestationKeyring(nil)
	}
	return &publisherAttestationManager{
		dir: dir, testMode: testMode, keyring: keyring, authorKey: authorKey, profile: profile, publish: publish,
		now: time.Now, deviceLabel: defaultPublisherDeviceLabel,
		revocations: map[string]*revocationList{}, revTokens: map[string]cachedRevocationList{}, revCheckedAt: map[string]time.Time{},
	}
}

func (m *publisherAttestationManager) attestationPath() string {
	return filepath.Join(m.dir, authorAttestationFileName)
}

func (m *publisherAttestationManager) revocationsPath() string {
	return filepath.Join(m.dir, publisherRevocationsFileName)
}

func (m *publisherAttestationManager) currentAuthorKey() ed25519.PrivateKey {
	if m == nil || m.authorKey == nil {
		return nil
	}
	if m.signers != nil {
		key, _, err := m.signers.active()
		if err != nil {
			return nil
		}
		return key
	}
	key := m.authorKey()
	if len(key) != ed25519.PrivateKeySize {
		return nil
	}
	return key
}

func (m *publisherAttestationManager) currentPublicKey() string {
	key := m.currentAuthorKey()
	if key == nil {
		return ""
	}
	return installer.AuthorPublicBase64(key)
}

// ── Stored attestation ──────────────────────────────────────────────────────

func (m *publisherAttestationManager) readStored() (*storedAuthorAttestation, error) {
	raw, err := securematerial.ReadBounded(m.attestationPath(), maxAuthorAttestationBytes)
	if err != nil {
		return nil, err
	}
	var stored storedAuthorAttestation
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("parse %s: %w", authorAttestationFileName, err)
	}
	if stored.Version != authorAttestationFileVersion || stored.Attestation == "" {
		return nil, fmt.Errorf("%s is not a version %d attestation", authorAttestationFileName, authorAttestationFileVersion)
	}
	return &stored, nil
}

func (m *publisherAttestationManager) writeStored(token, issuer string) error {
	stored := storedAuthorAttestation{Version: authorAttestationFileVersion, Attestation: token, Issuer: issuer,
		IAMURL: m.profileBaseURL(), FetchedAt: m.now().UTC().Format(time.RFC3339)}
	raw, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(m.attestationPath(), append(raw, '\n'), maxAuthorAttestationBytes)
}

func (m *publisherAttestationManager) removeStored(reason string) {
	if err := os.Remove(m.attestationPath()); err == nil {
		log.Printf("Publisher attestation: removed %s (%s)", authorAttestationFileName, reason)
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("Publisher attestation: could not remove %s (%s): %v", authorAttestationFileName, reason, err)
	}
}

// validStored returns the stored attestation when it is genuine for this
// build's mode, describes the current author key and is not revoked.
func (m *publisherAttestationManager) validStored() (*verifiedAttestation, *storedAuthorAttestation) {
	key, stored, err := m.snapshotMaterial()
	if err != nil || stored == nil {
		return nil, nil
	}
	verified, err := m.keyring.verifyAttestation(stored.Attestation)
	if err != nil || len(key) != ed25519.PrivateKeySize || verified.Pubkey != installer.AuthorPublicBase64(key) {
		return nil, stored
	}
	if _, revoked := m.revokedAt(verified.Issuer, verified.Pubkey); revoked {
		return nil, stored
	}
	return verified, stored
}

// reconcile removes a stored attestation that can no longer describe this
// publisher: one for another key (the key was replaced), or one whose key IAM
// revoked. An attestation this mode does not recognise (another deployment,
// or no key built in) is kept: it may be valid in the other mode.
func (m *publisherAttestationManager) reconcile() {
	if m == nil {
		return
	}
	if m.signers != nil {
		// The legacy file belongs to the preserved base key, not necessarily
		// this instance's active account. Vault records retain their history;
		// validStored/capture enforce the cached revocations independently.
		return
	}
	stored, err := m.readStored()
	if err != nil {
		return
	}
	current := m.currentPublicKey()
	if current == "" {
		return // a locked key decides nothing
	}
	verified, err := m.keyring.verifyAttestation(stored.Attestation)
	if err != nil {
		if pubkey := unverifiedAttestationPubkey(stored.Attestation); pubkey != "" && pubkey != current {
			m.removeStored("it attests another key")
		}
		return
	}
	if verified.Pubkey != current {
		m.removeStored("it attests another key")
		return
	}
	if _, revoked := m.revokedAt(verified.Issuer, verified.Pubkey); revoked {
		m.removeStored("IAM revoked this key")
	}
}

// unverifiedAttestationPubkey reads the pubkey member without trusting it;
// only used to tell a file about another key from one of another deployment.
func unverifiedAttestationPubkey(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := attestationB64.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var payload struct {
		Pubkey string `json:"pubkey"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.Pubkey
}

// signingAttestation is the token packages signed now carry: the stored
// attestation when it is valid for the current key, or "".
func (m *publisherAttestationManager) signingAttestation() string {
	if m == nil {
		return ""
	}
	verified, stored := m.validStored()
	if verified == nil {
		return ""
	}
	return stored.Attestation
}

// ── State ───────────────────────────────────────────────────────────────────

func (m *publisherAttestationManager) view() publisherAttestationView {
	if m == nil {
		return publisherAttestationView{State: publisherStateLocal}
	}
	m.mu.Lock()
	var last *publisherAttestationView
	if m.last != nil {
		copied := *m.last
		last = &copied
	}
	running := m.running
	m.mu.Unlock()
	view := publisherAttestationView{State: publisherStateLocal, TestMode: m.testMode, Supported: !m.keyring.empty()}
	if m.localName != nil {
		view.LocalAuthorName = m.localName()
	}
	key := m.currentAuthorKey()
	if len(key) != ed25519.PrivateKeySize {
		view.State = publisherStateKeyUnavailable
		view.Busy = running
		return view
	}
	view.Fingerprint = qsign.Fingerprint(key.Public().(ed25519.PublicKey))
	if m.signers != nil {
		_, record, _ := m.signers.active()
		if record != nil && record.Revoked {
			view.State, view.ErrorCode = publisherStateRevoked, "publisher_key_revoked"
			view.Sub, view.Issuer, view.IAMURL = record.Sub, record.Issuer, record.IAMURL
			view.Busy = running
			return m.withAccountConnection(view, last)
		}
	}
	if verified, stored := m.validStored(); verified != nil {
		view.State, view.Username, view.Issuer, view.Sub, view.Fingerprint = publisherStateAttested, verified.Username, verified.Issuer, verified.Sub, verified.Fingerprint
		view.IAMURL, view.FetchedAt = stored.IAMURL, stored.FetchedAt
		if last != nil && last.State != publisherStateAttested {
			view.ErrorCode, view.Error, view.RetryAfter = last.ErrorCode, last.Error, last.RetryAfter
		}
	} else if last != nil {
		view.State, view.ErrorCode, view.Error, view.RetryAfter = last.State, last.ErrorCode, last.Error, last.RetryAfter
		if view.State == publisherStateAttested {
			view.State = publisherStateLocal
		}
	}
	view.Busy = running
	return m.withAccountConnection(view, last)
}

// Preserve the real active publisher while a different account connects.
// Connection state belongs to the requested account, not to the old key.
func (m *publisherAttestationManager) withAccountConnection(view publisherAttestationView, last *publisherAttestationView) publisherAttestationView {
	if m.signers == nil {
		return view
	}
	user := m.signedInUser()
	if user == nil {
		return view
	}
	matches := view.State == publisherStateAttested && view.Sub == user.ID && view.IAMURL == m.profileBaseURL()
	view.AccountMatches = &matches
	if !matches {
		view.ConnectionState = publisherStateLocal
		if view.Sub != user.ID {
			view.ErrorCode, view.Error, view.RetryAfter = "", "", 0
		}
		if last != nil && last.accountSub == user.ID && last.State != publisherStateAttested {
			view.ConnectionState = last.State
			view.ErrorCode, view.Error, view.RetryAfter = last.ErrorCode, last.Error, last.RetryAfter
		}
		if view.State == publisherStateRevoked && view.Sub == user.ID {
			view.ConnectionState = publisherStateRevoked
		}
	}
	return view
}

func (m *publisherAttestationManager) setOutcome(outcome *publisherAttestationView) {
	m.mu.Lock()
	m.last = outcome
	m.mu.Unlock()
	m.notify()
}

func (m *publisherAttestationManager) setRunning(running bool) {
	m.mu.Lock()
	m.running = running
	m.mu.Unlock()
	m.notify()
}

func (m *publisherAttestationManager) notify() {
	if m.publish != nil {
		m.publish(publisherAttestationEvent, m.view())
	}
}

// ── Profile hooks ───────────────────────────────────────────────────────────

// onSignedIn runs after an interactive sign-in committed a session: attest
// once, idempotently, in the background.
func (m *publisherAttestationManager) onSignedIn() {
	if m == nil || m.keyring.empty() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), attestationFlowTimeout)
		defer cancel()
		m.attest(ctx, false)
	}()
}

// ensureStartupAttestation triggers background attestation on startup when a
// session is already signed in, this build trusts keys for its deployment, and
// no valid stored attestation for that account & deployment exists yet.
func (m *publisherAttestationManager) ensureStartupAttestation() {
	if m == nil || m.keyring.empty() {
		return
	}
	user := m.signedInUser()
	if user == nil || user.Username == "" {
		return
	}
	if verified, stored := m.validStored(); verified != nil && stored != nil &&
		verified.Sub == user.ID && stored.IAMURL == m.profileBaseURL() &&
		verified.Username == user.Username {
		return
	}
	m.onSignedIn()
}

// onSessionRefreshed re-attests when the account's username changed since the
// attestation, arrived after IAM asked for one, or no prior attempt ran in this
// run without a valid stored attestation; the key is already held, so no fresh
// sign-in is needed.
func (m *publisherAttestationManager) onSessionRefreshed(user *profileUserInfo) {
	if m == nil || user == nil || user.Username == "" {
		return
	}
	verified, _ := m.validStored()
	m.mu.Lock()
	waitingForUsername := m.last != nil && m.last.State == publisherStateUsernameRequired
	noPriorAttempt := m.last == nil
	running := m.running
	m.mu.Unlock()
	if running {
		return
	}
	if verified != nil && verified.Sub == user.ID && verified.Username != user.Username ||
		verified == nil && (waitingForUsername || (noPriorAttempt && !m.keyring.empty())) ||
		m.signers != nil && verified != nil && verified.Sub != user.ID {
		m.onSignedIn()
	}
}

// onSignedOut forgets the last attempt; an attestation stays: it holds until
// IAM revokes the key, signed in or not.
func (m *publisherAttestationManager) onSignedOut() {
	if m == nil {
		return
	}
	m.setOutcome(nil)
}

func (m *publisherAttestationManager) profileBaseURL() string {
	if m.profile == nil {
		return ""
	}
	return m.profile.baseURL
}

// ── Attestation flow ────────────────────────────────────────────────────────

// attest runs challenge → proof → attestation. force re-attests a key the
// account already holds (refreshing the username); otherwise a valid
// attestation of the signed-in account with its current username is kept
// without asking IAM.
func (m *publisherAttestationManager) attest(ctx context.Context, force bool) publisherAttestationView {
	if m == nil {
		return publisherAttestationView{State: publisherStateLocal}
	}
	key := m.currentAuthorKey()
	if key == nil {
		m.setOutcome(&publisherAttestationView{State: publisherStateKeyUnavailable})
		return m.view()
	}
	if m.keyring.empty() {
		// No attestation key is built in for this mode: an attestation could
		// not be verified anywhere this build trusts, so IAM is not asked.
		return m.withCode(publisherAttestationView{State: publisherStateLocal, ErrorCode: "no_attestation_keys", Error: "This Multidex build has no attestation keys for this mode."}, false)
	}
	user := m.signedInUser()
	if user == nil {
		return m.withCode(publisherAttestationView{State: publisherStateLocal, ErrorCode: "not_signed_in", Error: "Sign in to Quardexus ID first."}, false)
	}
	if !force {
		if verified, stored := m.validStored(); verified != nil && verified.Sub == user.ID && stored.IAMURL == m.profileBaseURL() && (user.Username == "" || verified.Username == user.Username) {
			// Current already; an earlier refusal (another account) is over.
			m.setOutcome(&publisherAttestationView{State: publisherStateAttested})
			return m.view()
		}
	}
	select {
	case <-ctx.Done():
		return m.view()
	default:
	}
	m.flow.Lock()
	m.setRunning(true)
	outcome := m.runAttestation(ctx, key, user)
	outcome.accountSub = user.ID
	m.mu.Lock()
	m.last, m.running = outcome, false
	m.mu.Unlock()
	m.flow.Unlock()
	m.notify()
	return m.view()
}

func (m *publisherAttestationManager) withCode(view publisherAttestationView, keep bool) publisherAttestationView {
	if keep {
		m.setOutcome(&view)
	}
	current := m.view()
	if current.State != publisherStateAttested {
		current.ErrorCode, current.Error = view.ErrorCode, view.Error
	}
	return current
}

func (m *publisherAttestationManager) signedInUser() *profileUserInfo {
	if m.profile == nil {
		return nil
	}
	return m.profile.signedInUser()
}

type attestationChallenge struct {
	Success   bool   `json:"success"`
	Challenge string `json:"challenge"`
	Issuer    string `json:"issuer"`
	Sub       string `json:"sub"`
}

type attestationAnswer struct {
	Success     bool   `json:"success"`
	Created     bool   `json:"created"`
	Attestation string `json:"attestation"`
}

func (m *publisherAttestationManager) runAttestation(ctx context.Context, key ed25519.PrivateKey, user *profileUserInfo) *publisherAttestationView {
	status, raw, err := m.profile.authorizedIAMJSON(ctx, "/v1/account/publisher-keys/challenge", nil)
	if outcome := attestationFailure(status, raw, err); outcome != nil {
		return outcome
	}
	var challenge attestationChallenge
	if err := json.Unmarshal(raw, &challenge); err != nil || !challenge.Success {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "iam_invalid_response", Error: "Quardexus ID answered the challenge request with something else."}
	}
	if !attestationIssuerRe.MatchString(challenge.Issuer) || !attestationSubRe.MatchString(challenge.Sub) || !attestationChallengeRe.MatchString(challenge.Challenge) {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "iam_invalid_response", Error: "The challenge from Quardexus ID is not well-formed."}
	}
	if challenge.Sub != user.ID {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "account_mismatch", Error: "The challenge names another account than the one signed in."}
	}
	if !m.keyring.trustsIssuer(challenge.Issuer) {
		return &publisherAttestationView{State: publisherStateUntrusted, ErrorCode: "untrusted_issuer", Issuer: challenge.Issuer,
			Error: "This Multidex build has no attestation key for this Quardexus ID deployment."}
	}
	if m.signers != nil {
		key, err = m.signers.prepare(challenge.Issuer, challenge.Sub, m.profileBaseURL())
		if err != nil {
			return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "storage_failed", Error: "The local publisher key could not be saved; no new key was sent to IAM."}
		}
	}
	pubkey := installer.AuthorPublicBase64(key)
	message, err := publisherProofMessage(challenge.Issuer, challenge.Sub, pubkey, challenge.Challenge)
	if err != nil {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "iam_invalid_response", Error: err.Error()}
	}
	body := map[string]string{
		"pubkey":       pubkey,
		"device_label": sanitizePublisherDeviceLabel(m.deviceLabel()),
		"challenge":    challenge.Challenge,
		"signature":    attestationB64.EncodeToString(ed25519.Sign(key, message)),
	}
	status, raw, err = m.profile.authorizedIAMJSON(ctx, "/v1/account/publisher-keys", body)
	if outcome := attestationFailure(status, raw, err); outcome != nil {
		if outcome.State == publisherStateRevoked {
			if m.signers != nil {
				if saveErr := m.signers.quarantine(pubkey); saveErr != nil {
					outcome.Error = "Publisher was revoked; the local key store could not record it."
				}
			} else if verified, _ := m.storedFor(pubkey); verified != nil {
				m.removeStored("IAM refused it as revoked")
			}
		}
		return outcome
	}
	var answer attestationAnswer
	if err := json.Unmarshal(raw, &answer); err != nil || !answer.Success || answer.Attestation == "" {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "iam_invalid_response", Error: "Quardexus ID did not return an attestation."}
	}
	verified, err := m.keyring.verifyAttestation(answer.Attestation)
	if err != nil || verified.Issuer != challenge.Issuer || verified.Sub != challenge.Sub || verified.Pubkey != pubkey {
		reason := "it is for another key, account or deployment"
		if err != nil {
			reason = err.Error()
		}
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "attestation_invalid", Error: "The attestation from Quardexus ID does not verify: " + reason}
	}
	var saveErr error
	if m.signers != nil {
		saveErr = m.commitAccountSigner(user, verified, answer.Attestation)
	} else {
		saveErr = m.writeStored(answer.Attestation, verified.Issuer)
	}
	if saveErr != nil {
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "storage_failed", Error: "Could not activate the publisher: " + oneLineError(saveErr)}
	}
	log.Printf("Publisher attestation: this device's key %s is attested to @%s (%s)", verified.Fingerprint, verified.Username, verified.Issuer)
	return &publisherAttestationView{State: publisherStateAttested}
}

func (m *publisherAttestationManager) storedFor(pubkey string) (*verifiedAttestation, *storedAuthorAttestation) {
	stored, err := m.readStored()
	if err != nil {
		return nil, nil
	}
	verified, err := m.keyring.verifyAttestation(stored.Attestation)
	if err != nil || verified.Pubkey != pubkey {
		return nil, stored
	}
	return verified, stored
}

// attestationFailure maps a refused or failed IAM call to a state; nil means
// the call succeeded.
func attestationFailure(status int, raw []byte, err error) *publisherAttestationView {
	if err != nil {
		var iamErr *iamError
		if errors.As(err, &iamErr) {
			if iamErr.NetworkErr || iamErr.Code == "iam_unreachable" {
				return &publisherAttestationView{State: publisherStateUnreachable, ErrorCode: "iam_unreachable", Error: iamErr.Error()}
			}
			if iamErr.Code == "not_signed_in" {
				return &publisherAttestationView{State: publisherStateLocal, ErrorCode: "not_signed_in", Error: iamErr.Error()}
			}
			return &publisherAttestationView{State: publisherStateFailed, ErrorCode: iamErr.Code, Error: iamErr.Error()}
		}
		return &publisherAttestationView{State: publisherStateFailed, ErrorCode: "iam_error", Error: oneLineError(err)}
	}
	if status >= 200 && status < 300 {
		return nil
	}
	parsed := parseIAMError(status, raw)
	view := &publisherAttestationView{ErrorCode: parsed.Code, Error: parsed.Message, RetryAfter: parsed.RetryAfter}
	switch {
	case parsed.Code == "reauth_required":
		view.State = publisherStateReauthRequired
	case parsed.Code == "username_required":
		view.State = publisherStateUsernameRequired
	case parsed.Code == "publisher_key_taken":
		view.State = publisherStateTaken
	case parsed.Code == "publisher_key_revoked":
		view.State = publisherStateRevoked
	case parsed.Code == "attestation_unavailable":
		view.State = publisherStateUnavailable
	case status >= 500:
		view.State = publisherStateUnreachable
	default:
		view.State = publisherStateFailed
	}
	return view
}

// defaultPublisherDeviceLabel names this device in the account's key list.
func defaultPublisherDeviceLabel() string {
	if name, err := os.Hostname(); err == nil {
		return name
	}
	return ""
}

// sanitizePublisherDeviceLabel keeps IAM's label rule: 1-64 characters,
// valid UTF-8, no control, format, private-use or unassigned characters and
// no line or paragraph separators.
func sanitizePublisherDeviceLabel(label string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(label) {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Co, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs) {
			continue
		}
		if count == 64 {
			break
		}
		b.WriteRune(r)
		count++
	}
	if out := strings.TrimSpace(b.String()); out != "" {
		return out
	}
	return "Multidex"
}

// ── Revocation list ─────────────────────────────────────────────────────────

func (m *publisherAttestationManager) loadRevocationsLocked() {
	if m.revLoaded {
		return
	}
	m.revLoaded = true
	raw, err := securematerial.ReadBounded(m.revocationsPath(), maxPublisherRevocationsBytes)
	if err != nil {
		return
	}
	var stored storedRevocationLists
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Version != 1 {
		log.Printf("Publisher attestation: ignoring an unreadable %s", publisherRevocationsFileName)
		return
	}
	for issuer, cached := range stored.Lists {
		list, err := m.keyring.verifyRevocationList(cached.Token)
		if err != nil || list.Issuer != issuer || list.IssuedAt != cached.IssuedAt {
			continue
		}
		m.revocations[issuer] = list
		m.revTokens[issuer] = cached
	}
}

func (m *publisherAttestationManager) revokedAt(issuer, pubkey string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	m.revMu.Lock()
	defer m.revMu.Unlock()
	m.loadRevocationsLocked()
	return m.revocations[issuer].revokedAt(pubkey)
}

func (m *publisherAttestationManager) keyRevokedAcrossKnownIssuers(pubkey string) (string, bool) {
	if m == nil || pubkey == "" || m.keyring.empty() {
		return "", false
	}
	m.refreshRevocations(context.Background(), revocationRefreshAge)
	m.revMu.Lock()
	defer m.revMu.Unlock()
	m.loadRevocationsLocked()
	for issuer := range m.keyring.issuers {
		if _, revoked := m.revocations[issuer].revokedAt(pubkey); revoked {
			return issuer, true
		}
	}
	return "", false
}

// acceptRevocationList keeps the newest list per deployment: a verified list
// older than the one kept is refused, so an old list cannot be replayed to
// hide a revocation.
func (m *publisherAttestationManager) acceptRevocationList(token string) (*revocationList, error) {
	list, err := m.keyring.verifyRevocationList(token)
	if err != nil {
		return nil, err
	}
	m.revMu.Lock()
	m.loadRevocationsLocked()
	if kept := m.revocations[list.Issuer]; kept != nil {
		if list.IssuedAt < kept.IssuedAt {
			m.revMu.Unlock()
			return nil, fmt.Errorf("refused a revocation list issued at %d, older than the kept one (%d)", list.IssuedAt, kept.IssuedAt)
		}
		if list.IssuedAt == kept.IssuedAt {
			m.revMu.Unlock()
			return kept, nil
		}
	}
	next := make(map[string]cachedRevocationList, len(m.revTokens)+1)
	for issuer, cached := range m.revTokens {
		next[issuer] = cached
	}
	next[list.Issuer] = cachedRevocationList{Token: token, IssuedAt: list.IssuedAt, FetchedAt: m.now().UTC().Format(time.RFC3339)}
	raw, err := json.MarshalIndent(storedRevocationLists{Version: 1, Lists: next}, "", "  ")
	if err == nil {
		err = securematerial.AtomicWrite(m.revocationsPath(), append(raw, '\n'), maxPublisherRevocationsBytes)
	}
	if err != nil {
		// The list still protects this run; the next run fetches it again.
		log.Printf("Publisher attestation: could not save the revocation list: %v", err)
	}
	m.revocations[list.Issuer] = list
	m.revTokens = next
	m.revMu.Unlock()
	m.reconcile()
	return list, nil
}

// refreshRevocations fetches IAM's revocation list when the one held for its
// address is older than maxAge. Offline, the list kept on disk holds.
func (m *publisherAttestationManager) refreshRevocations(ctx context.Context, maxAge time.Duration) {
	if m == nil || m.profile == nil || m.keyring.empty() {
		return
	}
	base := m.profile.baseURL
	m.revMu.Lock()
	if checked, ok := m.revCheckedAt[base]; ok && m.now().Sub(checked) < maxAge {
		m.revMu.Unlock()
		return
	}
	m.revCheckedAt[base] = m.now()
	m.revMu.Unlock()
	rollbackCheck := func() {
		m.revMu.Lock()
		if maxAge > 15*time.Second {
			m.revCheckedAt[base] = m.now().Add(-maxAge + 15*time.Second)
		} else {
			delete(m.revCheckedAt, base)
		}
		m.revMu.Unlock()
	}
	ctx, cancel := context.WithTimeout(ctx, revocationFetchTimeout)
	defer cancel()
	status, raw, err := m.profile.doIAMJSON(ctx, http.MethodGet, "/v1/publisher-keys/revoked", nil, nil)
	if err != nil || status != http.StatusOK {
		rollbackCheck()
		return
	}
	var answer struct {
		Success        bool   `json:"success"`
		RevocationList string `json:"revocation_list"`
	}
	if json.Unmarshal(raw, &answer) != nil || !answer.Success {
		rollbackCheck()
		return
	}
	if _, err := m.acceptRevocationList(answer.RevocationList); err != nil {
		rollbackCheck()
		log.Printf("Publisher attestation: %v", err)
	}
}

// ── Verification for packages ───────────────────────────────────────────────

// publisherAccount is a package's publisher as an account: its attestation
// verified for the package's author key.
type publisherAccount struct {
	verifiedAttestation
	Revoked   bool  `json:"revoked,omitempty"`
	RevokedAt int64 `json:"revoked_at,omitempty"`
}

// verifyForKey verifies token as the attestation of authorKey (steps 1-7).
// A revoked key still names its account (Revoked set): the account owned the
// app; whether the key may still act is the caller's decision.
func (m *publisherAttestationManager) verifyForKey(token, authorKey string) (*publisherAccount, error) {
	if m == nil {
		return nil, errors.New("publisher attestations are not available")
	}
	if token == "" {
		return nil, nil
	}
	verified, err := m.keyring.verifyAttestation(token)
	if err != nil {
		return nil, err
	}
	if verified.Pubkey != authorKey {
		return nil, errors.New("the attestation is for another key than the package's author key")
	}
	account := &publisherAccount{verifiedAttestation: *verified}
	account.RevokedAt, account.Revoked = m.revokedAt(verified.Issuer, verified.Pubkey)
	return account, nil
}

// publisherAccountLabel is how a verified account is named in text that has
// no translation engine (logs, the console).
func publisherAccountLabel(account *publisherAccount) string {
	if account == nil {
		return ""
	}
	return "@" + account.Username
}
