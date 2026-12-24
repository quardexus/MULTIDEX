// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// publisher_continuity.go applies the publisher's Quardexus ID account to the
// install decisions. An alias whose installed
// package carries a valid attestation is pinned to that account (deployment
// and user id, never the username). An update signed by another key with a
// valid, unrevoked attestation of the same account is not a takeover: the app
// keeps its permissions, its data and its lineage. Aliases pinned to a key
// stay so, and move to the account pin with the first attested update by the
// same key. The privileges of this installation's own key (trust without the
// registry, taking over any alias, writing into its apps' pages) stay with
// that key alone and never extend to the account.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
)

// packageAccount is the account a package's attestation names for its author
// key, or nil. The revocation list is refreshed first when it is stale.
func (s *Server) packageAccount(path string, sig installer.SigResult) *publisherAccount {
	account, _ := s.packageAccountWithToken(path, sig)
	return account
}

// packageAccountWithToken returns the verified publisher account and raw compact
// JWS attestation carried by the package (if any).
func (s *Server) packageAccountWithToken(path string, sig installer.SigResult) (*publisherAccount, string) {
	if s == nil || s.publisherAttestation == nil || !sig.Valid || sig.AuthorKey == "" || s.publisherAttestation.keyring.empty() {
		return nil, ""
	}
	token, err := installer.ReadPackageAttestation(path, sig.AuthorKey)
	if err != nil || token == "" {
		if err != nil {
			log.Printf("Publisher attestation: ignoring the attestation of %s: %v", filepath.Base(path), err)
		}
		return nil, ""
	}
	s.publisherAttestation.refreshRevocations(context.Background(), revocationRefreshAge)
	account, err := s.publisherAttestation.verifyForKey(token, sig.AuthorKey)
	if err != nil {
		log.Printf("Publisher attestation: the package %s carries an attestation that does not verify: %v", filepath.Base(path), err)
		return nil, ""
	}
	return account, token
}

// checkPublisherKeyNotRevoked verifies the package's signing key against IAM's
// revocation lists across all trusted issuers, even when the attestation was
// stripped or the key was previously stored in trusted_authors.json.
func (s *Server) checkPublisherKeyNotRevoked(path string, sig installer.SigResult) (*publisherAccount, error) {
	account, _, err := s.checkPublisherKeyNotRevokedWithToken(path, sig)
	return account, err
}

func (s *Server) checkPublisherKeyNotRevokedWithToken(path string, sig installer.SigResult) (*publisherAccount, string, error) {
	account, token := s.packageAccountWithToken(path, sig)
	if account != nil && account.Revoked {
		return account, "", fmt.Errorf("package signing key %s was revoked by %s in Quardexus ID", sig.Fingerprint, publisherAccountLabel(account))
	}
	if s != nil && s.publisherAttestation != nil {
		if _, revoked := s.publisherAttestation.keyRevokedAcrossKnownIssuers(sig.AuthorKey); revoked || s.ownKeyRevoked(sig.AuthorKey) {
			return account, "", fmt.Errorf("package signing key %s was revoked in Quardexus ID", sig.Fingerprint)
		}
	}
	return account, token, nil
}

// installedAccount is the account an installed alias is pinned to: the
// attestation its installed package carries, read under the protected
// activation receipt and verified for the receipt's author key. A revoked key
// still names the account: the account owned the app.
func (s *Server) installedAccount(alias string) (*publisherAccount, string) {
	if s == nil || s.publisherAttestation == nil || s.moduleLineages == nil || s.publisherAttestation.keyring.empty() {
		return nil, ""
	}
	receipt, ok := s.moduleLineages.entry(alias)
	if !ok || receipt.Tombstoned || receipt.AuthorKey == "" {
		return nil, ""
	}
	decoded, err := base64.RawURLEncoding.DecodeString(receipt.Revision)
	if err != nil || len(decoded) != sha256.Size {
		return nil, receipt.AuthorKey
	}
	var revision [sha256.Size]byte
	copy(revision[:], decoded)
	token, err := installer.ReadInstalledAttestation(filepath.Join(s.installedAppsDir(), alias), revision, receipt.AuthorKey)
	if err != nil || token == "" {
		return nil, receipt.AuthorKey
	}
	account, err := s.publisherAttestation.verifyForKey(token, receipt.AuthorKey)
	if err != nil {
		return nil, receipt.AuthorKey
	}
	return account, receipt.AuthorKey
}

// publisherEvidence is what the attestations say about one install, decided
// once while the per-alias operation is held.
type publisherEvidence struct {
	incoming     *publisherAccount
	installed    *publisherAccount
	installedKey string
}

func (s *Server) publisherEvidence(path, alias string, sig installer.SigResult) publisherEvidence {
	evidence := publisherEvidence{incoming: s.packageAccount(path, sig)}
	evidence.installed, evidence.installedKey = s.installedAccount(alias)
	if evidence.installed != nil && evidence.incoming == nil {
		// The package carries no attestation: its key may still be revoked by
		// the account the alias belongs to (accountRevokedKey).
		s.publisherAttestation.refreshRevocations(context.Background(), revocationRefreshAge)
	}
	return evidence
}

// continuity: the alias is pinned to an account, and this package is signed
// by another key that the same account holds unrevoked.
func (e publisherEvidence) continuity(incomingKey string) bool {
	return e.installed != nil && e.incoming != nil && !e.incoming.Revoked && e.installedKey != "" && incomingKey != "" &&
		e.installedKey != incomingKey && e.installed.sameAccount(&e.incoming.verifiedAttestation)
}

// accountRevokedKey: the alias is pinned to an account that revoked the key
// signing this package (a lost or stolen device), checked against the
// account's deployment revocation list whether or not the package carries an
// attestation.
func (s *Server) accountRevokedKey(e publisherEvidence, incomingKey string) bool {
	if e.installed == nil || incomingKey == "" || s.publisherAttestation == nil {
		return false
	}
	if e.incoming != nil && e.incoming.Pubkey == incomingKey && e.incoming.Revoked {
		return true
	}
	_, revoked := s.publisherAttestation.revokedAt(e.installed.Issuer, incomingKey)
	return revoked
}

// accountUpdateAdmitted admits, without the trusted-author registry, an update
// of an installed alias pinned to the same account the package's unrevoked
// attestation names. The alias ownership check repeats this decision under the
// per-alias lock.
func (s *Server) accountUpdateAdmitted(path string, sig installer.SigResult, account *publisherAccount) bool {
	if account == nil || account.Revoked {
		return false
	}
	manifest, err := installer.ReadManifestFromDex(path)
	if err != nil {
		return false
	}
	installed, installedKey := s.installedAccount(manifest.Name)
	return installed != nil && installedKey != sig.AuthorKey && installed.sameAccount(&account.verifiedAttestation)
}

// publisherAccountView is a verified, unrevoked account as the windows show
// it: "@username". Identity stays (issuer, sub).
type publisherAccountView struct {
	Username string `json:"username"`
	Issuer   string `json:"issuer"`
	Sub      string `json:"sub"`
	Label    string `json:"label"`
}

func accountView(account *publisherAccount) *publisherAccountView {
	if account == nil || account.Revoked {
		return nil
	}
	return &publisherAccountView{Username: account.Username, Issuer: account.Issuer, Sub: account.Sub, Label: publisherAccountLabel(account)}
}

// authorTrustDetails is the "author" of an author_trust_required answer: the
// signature's name and key, and the account when the package carries a valid
// attestation of an unrevoked key.
func authorTrustDetails(sig installer.SigResult, account *publisherAccount) map[string]interface{} {
	return authorTrustDetailsWithToken(sig, account, "")
}

func authorTrustDetailsWithToken(sig installer.SigResult, account *publisherAccount, token string) map[string]interface{} {
	details := map[string]interface{}{"name": sig.AuthorName, "pubkey": sig.AuthorKey, "fingerprint": sig.Fingerprint}
	if view := accountView(account); view != nil {
		details["account"] = view
		if token != "" {
			details["attestation"] = token
		}
	}
	return details
}

// admittedByAccountOnly: a package the trust gate admitted although its key is
// neither trusted nor this installation's own can only have been admitted as
// an update by another key of the account the alias is pinned to.
func (s *Server) admittedByAccountOnly(sig installer.SigResult) bool {
	return s != nil && s.authors != nil && !s.authors.trusted(sig.Fingerprint, sig.AuthorKey) && !s.isInstanceAuthor(sig)
}
