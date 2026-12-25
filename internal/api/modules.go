// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// modules.go contains the module lifecycle HTTP handlers (list/start/stop/
// autostart/logs/config), the .qbox install and uninstall flow, static file
// serving for web modules, and the supporting installer helpers.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/dexus/consolekit"
	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/atomicfs"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/stackmanager"
)

// ── Module management ────────────────────────────────────────────────────────

func (s *Server) handleListModules(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, s.enrichModulesWithStoreMetadata(s.dexus.ListModules()))
}

func (s *Server) handleStartModule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// Preserve the public API's not-found contract before entering the
	// fail-closed integrity boundary. A missing registration has no executable
	// identity to verify; reporting it as an integrity failure obscures the
	// actual caller error and made start differ from stop/config operations.
	if _, err := s.dexus.GetModuleConfig(name); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Claim, verify and start under one alias lifecycle lock. This lets a click
	// jump the background pass without a validate-then-install race; web-only
	// modules receive the same boundary even though Dexus starts no process.
	if _, err := s.startModuleContext(r.Context(), name); err != nil {
		if writePackageDependencyError(w, err) {
			return
		}
		status := http.StatusBadRequest
		if errors.Is(err, errModuleLaunchValidation) {
			status = http.StatusForbidden
		}
		jsonErr(w, err.Error(), status)
		return
	}
	jsonOK(w, map[string]string{"message": "start initiated"})
}

func (s *Server) handleStopModule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.stopModuleContext(r.Context(), name); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]string{"message": "stopped"})
}

func (s *Server) handleModuleAutostart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Autostart bool `json:"autostart"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		jsonErr(w, "autostart update must contain one JSON object", http.StatusBadRequest)
		return
	}
	_, release, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer release()
	managed := false
	if s.moduleLineages != nil {
		if receipt, ok := s.moduleLineages.entry(name); ok && !receipt.Tombstoned {
			managed = true
		}
	}
	previous, err := s.captureModuleRuntime(name)
	if err != nil || previous == nil {
		if err == nil {
			err = fmt.Errorf("module %q not found", name)
		}
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	if !managed && s.standaloneApprovals == nil {
		jsonErr(w, "protected standalone approval store is unavailable", http.StatusInternalServerError)
		return
	}
	if err := s.consumePortableRuntimeMigrationState(name); err != nil {
		jsonErr(w, "clear pending legacy autostart state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.dexus.SetModuleAutostart(name, body.Autostart); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !managed {
		updated, captureErr := s.captureModuleRuntime(name)
		if captureErr == nil && updated == nil {
			captureErr = fmt.Errorf("updated standalone module disappeared")
		}
		if captureErr == nil {
			captureErr = s.standaloneApprovals.approve(name, updated)
		}
		if captureErr != nil {
			restoreErr := s.restoreModuleRuntime(name, previous)
			jsonErr(w, errors.Join(fmt.Errorf("persist standalone approval: %w", captureErr), restoreErr).Error(), http.StatusInternalServerError)
			return
		}
	}
	jsonOK(w, map[string]string{"message": "updated"})
}

func (s *Server) handleModuleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	logs := s.dexus.GetLogs(name)
	jsonOK(w, map[string]interface{}{"logs": logs})
}

func (s *Server) handleListModuleVersions(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) {
		jsonErr(w, "invalid app name", http.StatusBadRequest)
		return
	}
	releases, err := s.store.ListReleases(name, false, "")
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	active := ""
	if cfg, err := s.dexus.GetModuleConfig(name); err == nil {
		active = cfg.Version
	}
	latest := ""
	if len(releases) > 0 {
		latest = releases[0].Version
	}
	items := make([]map[string]interface{}, 0, len(releases))
	activeDigest := s.activeModulePackageDigest(name, active)
	for index, release := range releases {
		items = append(items, map[string]interface{}{
			"version":      release.Version,
			"based_on":     release.BasedOn,
			"channel":      release.Channel,
			"filename":     release.Filename,
			"size":         release.Size,
			"sha256":       release.Sha256,
			"published_at": release.PublishedAt,
			"active":       release.Version == active && activeDigest != "" && strings.EqualFold(release.Sha256, activeDigest),
			"latest":       index == 0,
			"download_url": fmt.Sprintf("/api/v1/modules/%s/versions/%s/download?channel=%s", name, release.Version, url.QueryEscape(release.Channel)),
		})
	}
	jsonOK(w, map[string]interface{}{
		"name": name, "active_version": active, "latest_version": latest, "versions": items,
	})
}

func (s *Server) handleDownloadModuleVersion(w http.ResponseWriter, r *http.Request) {
	name, version := r.PathValue("name"), r.PathValue("version")
	if !moduleNameRe.MatchString(name) || !moduleVersionRe.MatchString(version) {
		jsonErr(w, "invalid app name or version", http.StatusBadRequest)
		return
	}
	channel, err := archivedReleaseChannel(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	snapshot, err := s.prepareArchivedPackageExport(name, version, channel, "")
	if err != nil {
		writePackageExportError(w, err)
		return
	}
	defer snapshot.Close()
	snapshot.ServeHTTP(w, r)
}

func (s *Server) handleActivateModuleVersion(w http.ResponseWriter, r *http.Request) {
	name, version := r.PathValue("name"), r.PathValue("version")
	if !moduleNameRe.MatchString(name) || !moduleVersionRe.MatchString(version) {
		jsonErr(w, "invalid app name or version", http.StatusBadRequest)
		return
	}
	channel, err := archivedReleaseChannel(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	queued, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()
	if queued {
		log.Printf("Version activation for %q resumed from the per-app queue", name)
	}
	// Snapshot only after admission. Otherwise a queued activation could revive
	// an archived version that a preceding delete operation already removed.
	dexPath, release, cleanup, err := s.copyArchivedRelease(name, version, channel)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	defer cleanup()
	manifest, err := installer.ReadManifestFromDex(dexPath)
	if err != nil || manifest.Name != name || manifest.Version != version {
		jsonErr(w, "archived package identity does not match requested version", http.StatusConflict)
		return
	}

	oldCfg, oldCfgErr := s.dexus.GetModuleConfig(name)
	installed := false
	for _, module := range s.dexus.ListModules() {
		if module.Name == name {
			installed = true
			break
		}
	}
	if installed && oldCfgErr != nil {
		jsonErr(w, "cannot preserve current module config: "+oldCfgErr.Error(), http.StatusInternalServerError)
		return
	}
	if oldCfg != nil && oldCfg.Version == version && strings.EqualFold(s.activeModulePackageDigest(name, version), release.Sha256) && s.validateManagedModulePayload(name) == nil {
		jsonOK(w, map[string]interface{}{"name": name, "version": version, "active": true, "unchanged": true})
		return
	}

	out, err := s.installDexPackageUnderOperationContext(r.Context(), dexPath, name, moduleInstallExpectation{archivedActivation: true})
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		jsonErr(w, "activate failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	// The install transaction preserves the saved profile before launch.
	// Rewriting it again here could diverge from an already running process.
	s.observeVersionActivationStart(r.Context(), &out)
	s.publishInstallUnderOperation(out)
	response := installResponse(out)
	response["active"] = true
	response["release"] = release
	response["started"] = out.Restarted
	jsonOK(w, response)
}

func (s *Server) copyArchivedRelease(name, version string, channels ...string) (string, qboxstore.Release, func(), error) {
	return s.copyArchivedReleaseWithReceiptDigest(name, version, "", channels...)
}

func (s *Server) copyArchivedReleaseWithReceiptDigest(name, version, trustedReceiptDigest string, channels ...string) (string, qboxstore.Release, func(), error) {
	src, release, err := s.store.OpenRelease(name, version, channels...)
	if err != nil {
		return "", qboxstore.Release{}, func() {}, err
	}
	archivePath := src.Name()
	defer src.Close()
	tmpRoot := s.securityDir
	if tmpRoot == "" {
		tmpRoot = os.TempDir()
	}
	tmpDir := filepath.Join(tmpRoot, "package-snapshots")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", qboxstore.Release{}, func() {}, err
	}
	tmp, err := os.CreateTemp(tmpDir, ".archived-version-*.qbox")
	if err != nil {
		return "", qboxstore.Release{}, func() {}, err
	}
	cleanup := func() { _ = os.Remove(tmp.Name()) }
	hash := sha256.New()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", qboxstore.Release{}, func() {}, err
	}
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(src, installer.MaxDexArchiveBytes+1))
	if copyErr != nil || written <= 0 || written > installer.MaxDexArchiveBytes {
		_ = tmp.Close()
		cleanup()
		if copyErr != nil {
			return "", qboxstore.Release{}, func() {}, copyErr
		}
		return "", qboxstore.Release{}, func() {}, fmt.Errorf("archived release exceeds %d bytes", installer.MaxDexArchiveBytes)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", qboxstore.Release{}, func() {}, err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", qboxstore.Release{}, func() {}, err
	}
	if release.Sha256 == "" {
		cleanup()
		return "", qboxstore.Release{}, func() {}, fmt.Errorf("archived release has no checksum")
	}
	actualDigest := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(release.Sha256, actualDigest) {
		if trustedReceiptDigest == "" || !strings.EqualFold(trustedReceiptDigest, actualDigest) {
			cleanup()
			return "", qboxstore.Release{}, func() {}, fmt.Errorf("archived release checksum mismatch")
		}
		// The archived bytes cryptographically match the protected installed
		// activation receipt, proving the unsigned sidecar is stale rather than
		// a substituted archive. Best-effort reconcile it and keep the proven digest.
		reconcileArchiveChecksumSidecar(archivePath, actualDigest)
		release.Sha256 = actualDigest
	}
	return tmp.Name(), release, cleanup, nil
}

func reconcileArchiveChecksumSidecar(archivePath, digest string) {
	if archivePath == "" || len(digest) != 64 {
		return
	}
	sidecar := archivePath + ".sha256"
	tmp, err := os.CreateTemp(filepath.Dir(sidecar), ".sha256-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	content := []byte(strings.ToLower(digest) + "  " + filepath.Base(archivePath) + "\n")
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, sidecar); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func cloneAnyMap(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

// installOutcome retains a confirmed activation independently of post-commit
// archive, lease cleanup and restart warnings. A warning must not invite replay.
type installOutcome struct {
	ProviderOperation *stackmanager.Operation
	ProviderID        string
	Committed         bool
	CleanupErr        error
	Result            *installer.Result
	PackageDigest     string
	Archived          bool
	ArchiveErr        error
	Signature         installer.SigResult
	PermissionDiff    []permissionChange
	Restarted         bool
	RestartErr        error
	RestartPending    bool
}

// installMutationError marks failures after installation entered a
// mutation-capable phase. Even a failed pending-uninstall cleanup can have
// durable effects; rollback is not proof that every side effect was undone.
// Pre-admission validation, alias conflicts and queue cancellation are unmarked.
type installMutationError struct {
	cause           error
	MayHaveExecuted bool
}

func (e *installMutationError) Error() string { return e.cause.Error() }
func (e *installMutationError) Unwrap() error { return e.cause }

// Keep the lease close boundary injectable for deterministic cleanup-failure
// tests without replacing the real signed install/activation transaction.
var closeInstallMutationLease = func(lease io.Closer) error { return lease.Close() }

type permissionChange struct {
	Change      string `json:"change"`
	App         string `json:"app"`
	Tool        string `json:"tool"`
	SideEffects string `json:"side_effects,omitempty"`
	Why         string `json:"why,omitempty"`
}

// authorTrustRequiredError is returned only after the package signature has
// been verified. Local-upload handlers use the structured identity to ask the
// user whether this publisher should become trusted; all other callers still
// fail closed with the same human-readable error.
type authorTrustRequiredError struct {
	Signature installer.SigResult
	// Account is the Quardexus ID account the package's attestation names
	// (verified, possibly revoked); nil for a publisher known by key only.
	Account *publisherAccount
	// Attestation is the raw compact JWS verified for Signature.AuthorKey.
	Attestation string
}

func (e *authorTrustRequiredError) Error() string {
	return fmt.Sprintf("author %q (%s) is not trusted", e.Signature.AuthorName, e.Signature.Fingerprint)
}

// enforcePackagePolicy verifies every .qbox before extraction. Legacy
// signature_policy values remain loadable for config compatibility, but none
// of them can relax this admission boundary.
func (s *Server) enforcePackagePolicy(path string) (installer.SigResult, error) {
	return s.enforcePackagePolicyFor(path, "")
}

// enforcePackagePolicyFor also knows the app whose archived version is activated.
func (s *Server) enforcePackagePolicyFor(path, archivedApp string) (installer.SigResult, error) {
	res, err := verifyRequiredPackageSignature(path)
	if err != nil {
		return res, err
	}
	// This instance's own signing key is trusted without a registry entry:
	// only this machine holds its private half, so a package carrying that
	// signature was built here (agent panel or local QBOX packager) and
	// enforcement must not lock a user out of their own work. After a
	// revocation only the versions archived here keep that privilege.
	if s.isInstanceAuthor(res) && (archivedApp != "" || !s.ownKeyRevoked(res.AuthorKey)) {
		return res, nil
	}
	account, token, revErr := s.checkPublisherKeyNotRevokedWithToken(path, res)
	if revErr != nil {
		return res, revErr
	}
	if s.authors.trusted(res.Fingerprint, res.AuthorKey) {
		return res, nil
	}
	if account != nil && !account.Revoked && s.authors.trustedAccount(account.Issuer, account.Sub) {
		return res, nil
	}
	// An update of an app pinned to a Quardexus ID account, signed by
	// another key the account holds unrevoked, needs no registry entry:
	// the user admitted this publisher for this app.
	if s.accountUpdateAdmitted(path, res, account) {
		return res, nil
	}
	if s.installedPublisher(archivedApp, res) {
		return res, nil
	}
	return res, &authorTrustRequiredError{Signature: res, Account: account, Attestation: token}
}

// installedPublisher: the active version of the app came from the key that
// signed this package, so the user has already admitted this publisher for it.
func (s *Server) installedPublisher(app string, sig installer.SigResult) bool {
	if app == "" || s.moduleLineages == nil {
		return false
	}
	receipt, ok := s.moduleLineages.entry(app)
	return ok && !receipt.Tombstoned && receipt.AuthorKey == sig.AuthorKey && receipt.Publisher == sig.Fingerprint
}

func verifyRequiredPackageSignature(path string) (installer.SigResult, error) {
	res, err := installer.VerifySignature(path)
	if err != nil {
		return res, fmt.Errorf("signature check failed: %w", err)
	}
	switch {
	case !res.Present:
		return res, fmt.Errorf("package is unsigned")
	case !res.Valid:
		return res, fmt.Errorf("package signature invalid: %s", res.Reason)
	}
	return res, nil
}

// enforcePackageFromApprovedSource revalidates the exact candidate described
// by the unknown-source decision. Source approval bypasses only global author
// registry membership: digest binding and a complete valid package signature
// remain mandatory, and the signer must be the author shown to the user.
func (s *Server) enforcePackageFromApprovedSource(path, expectedSHA256 string, expected installer.SigResult) (installer.SigResult, error) {
	if err := verifyFileSHA256(path, expectedSHA256); err != nil {
		return installer.SigResult{}, fmt.Errorf("package integrity check failed: %w", err)
	}
	actual, err := verifyRequiredPackageSignature(path)
	if err != nil {
		return actual, err
	}
	if !expected.Present || !expected.Valid ||
		actual.AuthorKey != expected.AuthorKey ||
		actual.Fingerprint != expected.Fingerprint ||
		actual.AuthorName != expected.AuthorName {
		return actual, fmt.Errorf("package author identity changed after source approval")
	}
	if _, revErr := s.checkPublisherKeyNotRevoked(path, actual); revErr != nil {
		return actual, revErr
	}
	return actual, nil
}

func (s *Server) installDexPackage(path string) (installOutcome, error) {
	return s.installDexPackageExpected(context.Background(), path, moduleInstallExpectation{})
}

func (s *Server) installDexPackageContext(ctx context.Context, path string) (installOutcome, error) {
	return s.installDexPackageExpected(ctx, path, moduleInstallExpectation{})
}

func (s *Server) installDexPackageExpected(ctx context.Context, path string, expectation moduleInstallExpectation) (installOutcome, error) {
	// Signature hashing, manifest parsing, and the stop-and-wait for a
	// running instance all happen before s.mu is taken: hashing a 100 MB
	// package and the 500 ms Windows exe-release wait must not stall every
	// other operation behind the server mutex.
	snapshot, err := s.snapshotDexPackage(path)
	if err != nil {
		return installOutcome{}, err
	}
	defer snapshot.Close()
	sigResult, err := s.enforcePackagePolicy(snapshot.Path)
	if err != nil {
		return installOutcome{}, err
	}
	expectation.accountAdmitted = s.admittedByAccountOnly(sigResult)
	return s.installVerifiedDexPackage(ctx, snapshot.Path, hex.EncodeToString(snapshot.SHA256[:]), sigResult, expectation)
}

func (s *Server) installDexPackageFromApprovedSourceContext(ctx context.Context, path, expectedSHA256 string, expected installer.SigResult) (installOutcome, error) {
	return s.installDexPackageFromApprovedSourceWithExpectationContext(ctx, path, expectedSHA256, expected, moduleInstallExpectation{})
}

func (s *Server) installDexPackageFromApprovedSourceWithExpectationContext(ctx context.Context, path, expectedSHA256 string, expected installer.SigResult, expectation moduleInstallExpectation) (installOutcome, error) {
	snapshot, err := s.snapshotDexPackage(path)
	if err != nil {
		return installOutcome{}, err
	}
	defer snapshot.Close()
	sigResult, err := s.enforcePackageFromApprovedSource(snapshot.Path, expectedSHA256, expected)
	if err != nil {
		return installOutcome{}, err
	}
	return s.installVerifiedDexPackage(ctx, snapshot.Path, hex.EncodeToString(snapshot.SHA256[:]), sigResult, expectation)
}

func (s *Server) installVerifiedDexPackage(ctx context.Context, path, expectedSHA256 string, sigResult installer.SigResult, expectation moduleInstallExpectation) (installOutcome, error) {
	actualSHA256, err := hashDexPackage(path)
	if err != nil || actualSHA256 != expectedSHA256 {
		return installOutcome{}, fmt.Errorf("package snapshot digest changed after admission")
	}
	manifest, err := installer.ReadManifestFromDex(path)
	if err != nil {
		return installOutcome{}, err
	}
	if stackmanager.IsProviderPackage(manifest) {
		return s.installProviderPackageOutcome(ctx, path, expectedSHA256, sigResult, manifest)
	}
	if isReservedPlatformModuleName(manifest.Name) {
		return installOutcome{}, fmt.Errorf("app alias %q is reserved by the platform", manifest.Name)
	}
	queued, releaseOperation, err := s.moduleOps.acquire(ctx, manifest.Name)
	if err != nil {
		return installOutcome{}, err
	}
	defer releaseOperation()
	if queued {
		log.Printf("Package operation for %q resumed from the per-app queue", manifest.Name)
	}
	if err := s.checkInstallExpectationLocked(manifest.Name, expectation); err != nil {
		return installOutcome{}, err
	}
	return s.installVerifiedDexPackageLockedContext(ctx, path, expectedSHA256, sigResult, manifest, expectation)
}

// installDexPackageUnderOperation admits a package while the caller already
// owns moduleOps for expectedName. Version activation uses it so its config
// snapshot, file replacement, and config restoration are one alias operation.
func (s *Server) installDexPackageUnderOperation(path, expectedName string, expectation moduleInstallExpectation) (installOutcome, error) {
	return s.installDexPackageUnderOperationContext(context.Background(), path, expectedName, expectation)
}

func (s *Server) installDexPackageUnderOperationContext(ctx context.Context, path, expectedName string, expectation moduleInstallExpectation) (installOutcome, error) {
	snapshot, err := s.snapshotDexPackage(path)
	if err != nil {
		return installOutcome{}, err
	}
	defer snapshot.Close()
	archivedApp := ""
	if expectation.archivedActivation {
		archivedApp = expectedName
	}
	sigResult, err := s.enforcePackagePolicyFor(snapshot.Path, archivedApp)
	if err != nil {
		return installOutcome{}, err
	}
	expectation.accountAdmitted = s.admittedByAccountOnly(sigResult) && !s.installedPublisher(archivedApp, sigResult)
	manifest, err := installer.ReadManifestFromDex(snapshot.Path)
	if err != nil {
		return installOutcome{}, err
	}
	if manifest.Name != expectedName {
		return installOutcome{}, fmt.Errorf("package alias %q does not match reserved alias %q", manifest.Name, expectedName)
	}
	if isReservedPlatformModuleName(manifest.Name) {
		return installOutcome{}, fmt.Errorf("app alias %q is reserved by the platform", manifest.Name)
	}
	if err := s.checkInstallExpectationLocked(manifest.Name, expectation); err != nil {
		return installOutcome{}, err
	}
	return s.installVerifiedDexPackageLockedContext(ctx, snapshot.Path, hex.EncodeToString(snapshot.SHA256[:]), sigResult, manifest, expectation)
}

func (s *Server) installVerifiedDexPackageLocked(path, expectedSHA256 string, sigResult installer.SigResult, manifest *installer.Manifest, expectation moduleInstallExpectation) (out installOutcome, err error) {
	return s.installVerifiedDexPackageLockedContext(context.Background(), path, expectedSHA256, sigResult, manifest, expectation)
}

func (s *Server) installVerifiedDexPackageLockedContext(ctx context.Context, path, expectedSHA256 string, sigResult installer.SigResult, manifest *installer.Manifest, expectation moduleInstallExpectation) (out installOutcome, err error) {
	if stackmanager.IsProviderPackage(manifest) {
		return installOutcome{}, &installer.AdmissionError{Code: "provider_registration_required", Detail: "A stack provider must use its versioned registry installation, not module replacement."}
	}
	if expectation.expectedPackageDigest != "" && !strings.EqualFold(expectation.expectedPackageDigest, expectedSHA256) {
		return installOutcome{}, fmt.Errorf("the package changed after the execution target was selected")
	}
	if err := s.requireExecutionChoice(ctx, manifest, expectedSHA256, expectation.executionTarget); err != nil {
		return installOutcome{}, err
	}
	// A catalog or download may be stale even if the client saw an upgrade.
	// This is before asset draining, frame revocation, process stop and writes.
	if expectation.requireNewerVersion {
		if err := s.checkStoreUpgradeLocked(manifest); err != nil {
			return installOutcome{}, err
		}
	}
	// Recheck under the per-app lock: an archive may have appeared after build
	// admission without changing the active installation's revision. This is a
	// definite rejection before any mutation, not an uncertain install failure.
	if expectation.requireUnusedVersion {
		if s.store == nil {
			return installOutcome{}, errors.New("package archive is unavailable")
		}
		releases, err := s.store.ListReleases(manifest.Name, false, "")
		if err != nil {
			return installOutcome{}, fmt.Errorf("check package version: %w", err)
		}
		for _, release := range releases {
			if strings.EqualFold(release.Version, manifest.Version) {
				return installOutcome{}, fmt.Errorf("version %q is already archived; build with an unused version", manifest.Version)
			}
		}
		if previous, err := s.readInstalledManifest(manifest.Name); err == nil {
			if strings.EqualFold(previous.Version, manifest.Version) {
				return installOutcome{}, fmt.Errorf("version %q is already installed; build with an unused version", manifest.Version)
			}
		} else if !os.IsNotExist(err) {
			return installOutcome{}, fmt.Errorf("read current package version: %w", err)
		}
	}
	// Resolve runtime prerequisites before quiescing frames or stopping the
	// previous process. A missing environment is a definite admission failure.
	var installOptions installer.InstallOptions
	var runtimeEnvironments []string
	if manifest.Package != nil {
		installOptions, err = s.resolveStackInstallOptions(ctx, manifest, nil, func(id string) { runtimeEnvironments = append(runtimeEnvironments, id) }, expectation.executionTarget)
		if err != nil {
			return installOutcome{}, err
		}
		if err := validateQBOX2ExecutionSupport(manifest, installOptions.Host.Target); err != nil {
			return installOutcome{}, err
		}
		if err := installer.ValidateInstallOptions(manifest, installOptions); err != nil {
			return installOutcome{}, err
		}
	} else if err := installer.CheckLegacyNativeTarget(ctx, path, runtime.GOOS+"-"+runtime.GOARCH); err != nil {
		return installOutcome{}, err
	}
	if manifest.Package != nil || s.hasRuntimeEnvironmentStore() {
		finishRuntimeLeases, pinErr := s.prepareModuleRuntimeLeases(manifest.Name, runtimeEnvironments)
		if pinErr != nil {
			return installOutcome{}, pinErr
		}
		defer func() {
			if cleanupErr := finishRuntimeLeases(out.Committed, err); cleanupErr != nil {
				if out.Committed {
					out.CleanupErr = errors.Join(out.CleanupErr, cleanupErr)
				} else {
					err = errors.Join(err, cleanupErr)
				}
			}
		}()
	}
	// Admission includes extracting and validating the exact signed bytes in an
	// isolated sibling tree. No live reads are drained and no old process or UI
	// capability is revoked until the candidate launch (including cwd) is valid.
	// Mutable runtime state is copied later, after stop, by Activate below.
	settlement := installFailureSettlement{rollbackClean: true}
	modulesDir := s.installedAppsDir()
	if err := os.MkdirAll(modulesDir, 0755); err != nil {
		return installOutcome{}, fmt.Errorf("create modules dir: %w", err)
	}
	modulesDir, err = filepath.Abs(modulesDir)
	if err != nil {
		return installOutcome{}, fmt.Errorf("resolve modules dir: %w", err)
	}

	var tx *installer.InstallTransaction
	if manifest.Package != nil {
		tx, err = installer.StageInstallVerifiedWithOptions(path, modulesDir, sigResult, expectedSHA256, installOptions)
	} else {
		tx, err = installer.StageInstallVerified(path, modulesDir, sigResult, expectedSHA256)
	}
	if err != nil {
		return installOutcome{}, err
	}
	stagingCleaned := false
	// A no-op once the install committed. On every failure path it restores the
	// previous revision, so a rollback that fails leaves the alias mid-swap and
	// only an operator can finish it.
	rollbackStaged := func() {
		if stagingCleaned {
			return
		}
		stagingCleaned = true
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			settlement.rollbackClean = false
			log.Printf("Warning: could not roll back the failed install of %q under %s; the app directory may hold a partial revision: %v", manifest.Name, modulesDir, rollbackErr)
			err = errors.Join(err, fmt.Errorf("roll back failed install: %w", rollbackErr))
		} else {
			settlement.transactionRolledBack = true
		}
	}
	defer rollbackStaged()
	stagedIdentity, err := installer.VerifyInstalledIdentity(tx.Result.InstallDir)
	if err != nil || !stagedIdentity.Valid || stagedIdentity.Fingerprint != sigResult.Fingerprint || stagedIdentity.AuthorKey != sigResult.AuthorKey {
		if err != nil {
			return installOutcome{}, fmt.Errorf("verify staged package identity: %w", err)
		}
		return installOutcome{}, fmt.Errorf("staged package identity changed after admission")
	}
	revisionDigest, err := installer.InstalledSignatureDigest(tx.Result.InstallDir)
	if err != nil {
		return installOutcome{}, fmt.Errorf("bind staged package revision: %w", err)
	}
	revision := base64.RawURLEncoding.EncodeToString(revisionDigest[:])
	// Verified asset reads hold directory handles that deny rename on Windows.
	// Quiesce them before revoking frames, stopping processes or cleaning up an
	// old uninstall. A cancelled drain has not changed the installed app.
	resumeAssets, drainErr := s.pauseStaticServeForMutation(ctx, manifest.Name)
	if drainErr != nil {
		return installOutcome{}, fmt.Errorf("wait for existing app asset reads: %w", drainErr)
	}
	defer resumeAssets()
	// This marker precedes pending cleanup, but only wraps failures once a
	// mutation-capable step began (pending uninstall cleanup or stopping/revoking
	// the existing module). Pre-mutation ownership and API contract checks stay
	// definite rejections rather than 503 outcome_unknown.
	mutationEntered := false
	defer func() {
		if err != nil && (mutationEntered || settlement.pendingCleanup) {
			err = &installMutationError{cause: err, MayHaveExecuted: !settlement.confirmed(s, manifest.Name)}
		}
	}()
	defer rollbackStaged()
	// A completed uninstall may have left its durable tombstone behind when a
	// network share refused the final delete. Resolve that marker before the
	// installer can create a new live tree for the same alias; otherwise the
	// next restart would have no safe way to distinguish old from new bytes.
	settlement.pendingCleanup, err = s.preparePendingModuleUninstallForInstallOutcome(manifest.Name)
	if err != nil {
		return installOutcome{}, err
	}
	if err := s.restoreInterruptedInstall(manifest.Name); err != nil {
		return installOutcome{}, err
	}
	// What the publisher attestations say about this install: the account the
	// alias is pinned to and the one this package names. Decided
	// once; moduleOps holds the alias until the install settles.
	evidence := s.publisherEvidence(path, manifest.Name, sigResult)
	trustedByAccountRegistry := evidence.incoming != nil && !evidence.incoming.Revoked && s.authors.trustedAccount(evidence.incoming.Issuer, evidence.incoming.Sub)
	if expectation.accountAdmitted && !trustedByAccountRegistry && !evidence.continuity(sigResult.AuthorKey) {
		return installOutcome{}, &authorTrustRequiredError{Signature: sigResult, Account: evidence.incoming}
	}
	// Early ownership check so a rejected package never stops the running
	// module; re-checked authoritatively under s.mu below.
	if err := s.enforceAliasOwnership(manifest.Name, sigResult, evidence, false, expectation.archivedActivation); err != nil {
		return installOutcome{}, err
	}
	var rollbackLineage func() error
	lineageCommitted := false
	defer func() {
		if err == nil || lineageCommitted || rollbackLineage == nil {
			return
		}
		if rollbackErr := rollbackLineage(); rollbackErr != nil {
			settlement.rollbackClean = false
			err = errors.Join(err, fmt.Errorf("restore module origin lineage: %w", rollbackErr))
		}
	}()
	var previousManifest *installer.Manifest
	if previous, readErr := s.readInstalledManifest(manifest.Name); readErr == nil {
		if !expectation.archivedActivation {
			if err := checkManifestAPICompatibility(manifest.Name, previous, manifest); err != nil {
				return installOutcome{}, err
			}
		}
		previousManifest = previous
	} else if !os.IsNotExist(readErr) {
		return installOutcome{}, fmt.Errorf("read current app contract: %w", readErr)
	}
	previousRuntime, err := s.captureModuleRuntime(manifest.Name)
	if err != nil {
		return installOutcome{}, err
	}
	settlement.capturePrevious(s, manifest.Name, previousManifest)
	mutationEntered = true
	wasActive, registered, err := s.prepareExistingModuleForInstall(manifest.Name)
	if err != nil {
		return installOutcome{}, err
	}
	if registered != (previousRuntime != nil) {
		return installOutcome{}, fmt.Errorf("module registry changed while preparing install")
	}
	// Starting a previous process is asynchronous; success from StartModule is
	// not proof that a running app recovered. Only an inactive web app qualifies.
	settlement.eligible = settlement.eligible && !wasActive

	var mutationLease io.Closer
	releaseMutationLease := func() error {
		if mutationLease == nil {
			return nil
		}
		releaseErr := closeInstallMutationLease(mutationLease)
		mutationLease = nil
		return releaseErr
	}
	// Every error after a successful stop must release the mutation lease and
	// restore the runtime state the user had before the attempted upgrade.
	defer func() {
		if err == nil {
			return
		}
		if releaseErr := releaseMutationLease(); releaseErr != nil {
			settlement.rollbackClean = false
			err = errors.Join(err, fmt.Errorf("release install lease: %w", releaseErr))
		}
		// tx.Rollback runs before this defer (it is registered below), so restore
		// the activation receipt and Dexus launch profile before attempting to
		// restart the old bytes. Otherwise the launch validator sees a mixed old
		// runtime/new receipt or Dexus may retain the failed update's command.
		if !lineageCommitted && rollbackLineage != nil {
			if rollbackErr := rollbackLineage(); rollbackErr != nil {
				settlement.rollbackClean = false
				err = errors.Join(err, fmt.Errorf("restore module origin lineage: %w", rollbackErr))
			} else {
				rollbackLineage = nil
			}
		}
		if !lineageCommitted && previousRuntime != nil {
			if restoreErr := s.restoreModuleRuntime(manifest.Name, previousRuntime); restoreErr != nil {
				settlement.rollbackClean = false
				err = errors.Join(err, fmt.Errorf("restore module launch profile: %w", restoreErr))
			}
		}
		err = s.restoreModuleAfterFailedMutation(manifest.Name, wasActive, err)
	}()

	// Register the one-shot cleanup after the recovery defer so an
	// activated transaction rolls back before the old runtime is restored.
	// The early defer also covers rejection/drain failure before process stop.
	defer rollbackStaged()

	// Durable bus decisions are keyed by caller lineage but historically named
	// targets only by alias. A different-publisher takeover must therefore
	// purge both inbound and outbound decisions before the replacement becomes
	// visible. Same-publisher updates deliberately preserve them.
	publisherTakeover := false
	accountContinuity := evidence.continuity(sigResult.AuthorKey)
	if s.moduleLineages != nil {
		if current, ok := s.moduleLineages.entry(manifest.Name); ok && !current.Tombstoned {
			// Another key of the account the app is pinned to is not a new
			// publisher: its decisions, data and lineage stay.
			publisherTakeover = current.AuthorKey != sigResult.AuthorKey && !(accountContinuity && current.AuthorKey == evidence.installedKey)
		}
	}
	var busIdentityRotation interface {
		Commit()
		Rollback() error
	}
	busIdentityCommitted := false
	defer func() {
		if err == nil || busIdentityCommitted || busIdentityRotation == nil {
			return
		}
		if rollbackErr := busIdentityRotation.Rollback(); rollbackErr != nil {
			settlement.rollbackClean = false
			err = errors.Join(err, fmt.Errorf("restore app-bus identity state: %w", rollbackErr))
		}
	}()

	// moduleOps already owns this alias. Do not take the server-wide s.mu here:
	// StartModule invokes the host environment callback, which resolves the
	// effective API port through apiPort() and therefore briefly takes s.mu.
	// Holding it across the restart self-deadlocks after the package is replaced.
	if registered {
		mutationLease, err = s.dexus.AcquireModuleRemovalLease(manifest.Name)
		if err != nil {
			return installOutcome{}, fmt.Errorf("reserve existing module for install: %w", err)
		}
	}

	if err := s.enforceAliasOwnership(manifest.Name, sigResult, evidence, true, expectation.archivedActivation); err != nil {
		return installOutcome{}, err
	}
	if accountContinuity && !publisherTakeover {
		// Runtime state crosses between exactly these two keys.
		if err := tx.AllowPublisherContinuity(evidence.installedKey, sigResult.AuthorKey); err != nil {
			return installOutcome{}, err
		}
	}
	if publisherTakeover && s.appBus != nil {
		rotation, prepareErr := s.appBus.PrepareAppIdentityRotation(manifest.Name)
		if prepareErr != nil {
			return installOutcome{}, fmt.Errorf("prepare app-bus identity rotation: %w", prepareErr)
		}
		busIdentityRotation = rotation
	}
	if expectation.archivedActivation {
		prepareState := tx.CheckRuntimeStateRetention
		if s.moduleLineages != nil {
			if previous, ok := s.moduleLineages.entry(manifest.Name); ok && !previous.Tombstoned {
				decoded, decodeErr := base64.RawURLEncoding.DecodeString(previous.Revision)
				if decodeErr != nil || len(decoded) != sha256.Size {
					return installOutcome{}, fmt.Errorf("current runtime state has no valid protected signature revision")
				}
				var previousRevision [sha256.Size]byte
				copy(previousRevision[:], decoded)
				prepareState = func() error {
					return tx.PrepareArchivedRuntimeState(previous.AuthorKey, previousRevision)
				}
			}
		}
		if err := prepareState(); err != nil {
			return installOutcome{}, err
		}
	}
	if err := tx.Activate(); err != nil {
		errors.As(err, &settlement.backupRejected)
		return installOutcome{}, err
	}
	s.revokeLaunchVerificationPass(manifest.Name)
	result := tx.Result
	if s.moduleLineages != nil {
		binding := moduleExecutionBinding{Target: result.ExecutionTarget, Environments: runtimeEnvironments}
		if accountContinuity && !publisherTakeover {
			rollbackLineage, err = s.moduleLineages.prepareAccountInstallWithLaunch(evidence.installedKey, manifest.Name, sigResult.Fingerprint, sigResult.AuthorKey, revision, expectedSHA256, manifest.Version, result.Command, result.InstallDir, result.StructuredLaunch, manifest.FormatVersion, binding)
		} else {
			rollbackLineage, err = s.moduleLineages.prepareInstallWithLaunch(manifest.Name, sigResult.Fingerprint, sigResult.AuthorKey, revision, expectedSHA256, manifest.Version, result.Command, result.InstallDir, result.StructuredLaunch, manifest.FormatVersion, binding)
		}
		if err != nil {
			return installOutcome{}, fmt.Errorf("persist module activation receipt: %w", err)
		}
	}

	if err := s.registerOrUpdateModule(result); err != nil {
		return installOutcome{}, err
	}

	s.cfgMu.Lock()
	if _, ok := s.cfg.SharedApps[result.Manifest.Name]; !ok {
		s.cfg.SharedApps[result.Manifest.Name] = false
		if err := s.cfg.Save(); err != nil {
			log.Printf("Warning: could not save sharing flag for %s: %v", result.Manifest.Name, err)
		}
	}
	sharedFlag := s.cfg.SharedApps[result.Manifest.Name]
	s.cfgMu.Unlock()
	if err := s.retirePortableRuntimeMigrationState(result.Manifest.Name); err != nil {
		return installOutcome{}, fmt.Errorf("clear pending legacy lifecycle state: %w", err)
	}
	tx.Commit()
	lineageCommitted = true
	if busIdentityRotation != nil {
		busIdentityRotation.Commit()
		busIdentityCommitted = true
	}
	// Publish the live projection while the per-app mutation still owns its
	// lock. Deferred HTTP/tool notifications may arrive after a newer install
	// or uninstall and must never restore this older registry entry or type.
	s.moduleDates.record(manifest.Name, expectedSHA256, time.Now())
	s.projectInstalledModule(result, sigResult)

	archiveDigest, digestErr := hashDexPackage(path)
	var archiveErr error
	if digestErr != nil || archiveDigest != expectedSHA256 {
		archiveErr = fmt.Errorf("package snapshot digest changed before archive")
	} else if !expectation.archivedActivation {
		_, archiveErr = s.store.Archive(path)
	}
	archived := archiveErr == nil
	if archiveErr == nil && !expectation.archivedActivation {
		if err := s.store.SetShared(result.Manifest.Name, sharedFlag); err != nil {
			archiveErr = err
			archived = false
		}
	}
	if archiveErr != nil {
		log.Printf("Warning: could not archive .qbox for %s: %v", result.Manifest.Name, archiveErr)
	}
	s.invalidateProductsCache()

	out = installOutcome{
		Committed: true,
		Result:    result, Archived: archived, ArchiveErr: archiveErr,
		PackageDigest: expectedSHA256, Signature: sigResult,
		PermissionDiff: s.permissionDiff(previousManifest, manifest),
	}
	if releaseErr := releaseMutationLease(); releaseErr != nil {
		out.CleanupErr = fmt.Errorf("release install lease: %w", releaseErr)
		log.Printf("Warning: installed module %q but could not release its mutation lease: %v", manifest.Name, releaseErr)
		if wasActive || expectation.startAfterInstall {
			out.RestartErr = fmt.Errorf("restart deferred after install lease cleanup failure: %w", releaseErr)
		}
		// Activation is committed. Do not enter failed-install restoration or
		// attempt a start with an unconfirmed lease release.
		return out, nil
	}
	if wasActive || expectation.startAfterInstall {
		if startErr := s.dexus.StartModule(manifest.Name); startErr != nil {
			out.RestartErr = startErr
			log.Printf("Warning: installed module %q but could not restore its running state: %v", manifest.Name, startErr)
		} else {
			out.Restarted = true
			log.Printf("Started module %q after package mutation", manifest.Name)
		}
	}
	return out, nil
}

// Called only while moduleOps owns manifest.Name. Explicit archive activation,
// uploads and agent-authored installs retain their separate version contracts.
func (s *Server) checkStoreUpgradeLocked(manifest *installer.Manifest) error {
	if !qdex.ValidDependencyVersion(manifest.Version) {
		return fmt.Errorf("Store package version %q is not strict SemVer", manifest.Version)
	}
	current := ""
	previous, err := s.readInstalledManifest(manifest.Name)
	if err == nil {
		current = previous.Version
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read installed version before Store update: %w", err)
	} else {
		// A damaged installed tree must not masquerade as a fresh install.
		if _, statErr := os.Lstat(filepath.Join(s.installedAppsDir(), manifest.Name)); statErr == nil || !os.IsNotExist(statErr) {
			return fmt.Errorf("cannot verify installed version before Store update: %w", err)
		}
		// Registered source modules also own their alias outside this tree.
		if s.dexus != nil {
			for _, module := range s.dexus.ListModules() {
				if module.Name == manifest.Name {
					current = module.Version
					if current == "" {
						return fmt.Errorf("cannot verify registered version before Store update")
					}
					break
				}
			}
		}
	}
	if previous != nil && current == "" {
		return fmt.Errorf("cannot verify installed version before Store update")
	}
	if current != "" && (!qdex.SatisfiesMinimum(manifest.Version, current) || qdex.SatisfiesMinimum(current, manifest.Version)) {
		return fmt.Errorf("Store version %q is not newer than installed version %q; select an archived version explicitly to switch versions", manifest.Version, current)
	}
	return nil
}

func (s *Server) permissionDiff(previous, next *installer.Manifest) []permissionChange {
	before := flattenUses(previous)
	after := flattenUses(next)
	changes := make([]permissionChange, 0)
	for key, change := range after {
		if _, exists := before[key]; exists {
			continue
		}
		change.Change = "added"
		if s.appRegistry != nil {
			if view, ok := s.appRegistry.Capability(change.App, change.Tool); ok {
				change.SideEffects = view.Tool.SideEffects
			}
		}
		changes = append(changes, change)
	}
	for key, change := range before {
		if _, exists := after[key]; exists {
			continue
		}
		change.Change = "removed"
		if s.appRegistry != nil {
			if view, ok := s.appRegistry.Capability(change.App, change.Tool); ok {
				change.SideEffects = view.Tool.SideEffects
			}
		}
		changes = append(changes, change)
	}
	sort.Slice(changes, func(i, j int) bool {
		left := changes[i].Change + "\x00" + changes[i].App + "\x00" + changes[i].Tool
		right := changes[j].Change + "\x00" + changes[j].App + "\x00" + changes[j].Tool
		return left < right
	})
	return changes
}

func flattenUses(manifest *installer.Manifest) map[string]permissionChange {
	out := make(map[string]permissionChange)
	if manifest == nil || manifest.API == nil {
		return out
	}
	for _, use := range manifest.API.Uses {
		for _, tool := range use.Tools {
			key := use.App + "\x00" + tool
			out[key] = permissionChange{App: use.App, Tool: tool, Why: use.Why}
		}
	}
	return out
}

// checkManifestAPICompatibility protects published tool and event names during
// package upgrades. An invalid new declaration is deliberately left to the
// registry's fail-closed handling: the app may still be installed, but none of
// its malformed capabilities become callable.
func checkManifestAPICompatibility(name string, previous, next *installer.Manifest) error {
	if previous == nil || next == nil {
		return nil
	}
	if previous.API != nil {
		if _, _, err := appcontract.ValidateContracts(name, previous.API); err != nil {
			return nil
		}
	}
	if next.API != nil {
		if _, _, err := appcontract.ValidateContracts(name, next.API); err != nil {
			return nil
		}
	}
	if err := appcontract.CheckCompatible(previous.API.Current(), next.API.Current()); err != nil {
		return fmt.Errorf("incompatible app API upgrade: %w; keep the old name or publish a new versioned capability/event", err)
	}
	return nil
}

// enforceAliasOwnership refuses to install over an app that belongs to a
// different supplier. logTakeover suppresses the takeover log line for the
// advisory pre-lock check so a takeover is logged once, not twice.
func (s *Server) enforceAliasOwnership(name string, incoming installer.SigResult, evidence publisherEvidence, logTakeover, archivedActivation bool) error {
	installDir := filepath.Join(s.installedAppsDir(), name)
	info, err := os.Stat(installDir)
	if os.IsNotExist(err) {
		if _, cfgErr := s.dexus.GetModuleConfig(name); cfgErr == nil {
			return fmt.Errorf("app alias %q is already registered by a non-package module", name)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect existing app alias %q: %w", name, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("app alias %q is occupied by a non-directory entry", name)
	}

	// The instance's own signing identity may replace any installed app:
	// editing another supplier's app deliberately re-publishes it under the
	// local identity (the supplier becomes us), and only this machine holds
	// the private key, so a hostile package can never carry this signature.
	if incoming.Valid && s.isInstanceAuthor(incoming) && (archivedActivation || !s.ownKeyRevoked(incoming.AuthorKey)) {
		if logTakeover {
			if existing, err := installer.VerifyInstalledIdentity(installDir); err == nil && existing.Valid &&
				existing.Fingerprint != incoming.Fingerprint {
				if evidence.continuity(incoming.AuthorKey) && existing.AuthorKey == evidence.installedKey {
					log.Printf("App %q updated by this device's key of %s (was key %s): same account, not a takeover", name, publisherAccountLabel(evidence.incoming), existing.Fingerprint)
				} else {
					log.Printf("Supplier takeover: app %q re-published under the local identity (was %s)", name, existing.Fingerprint)
				}
			}
		}
		return nil
	}

	// Explicit history repair may replace damaged supplier payload, but only
	// under the existing protected publisher and signature revision. Ordinary
	// installs still require the complete previous payload to verify below.
	if archivedActivation && incoming.Valid && s.moduleLineages != nil {
		if receipt, ok := s.moduleLineages.entry(name); ok && !receipt.Tombstoned &&
			receipt.AuthorKey == incoming.AuthorKey && receipt.Publisher == incoming.Fingerprint {
			decoded, err := base64.RawURLEncoding.DecodeString(receipt.Revision)
			if err != nil || len(decoded) != sha256.Size {
				return fmt.Errorf("app alias %q has no valid protected signature revision", name)
			}
			var revision [sha256.Size]byte
			copy(revision[:], decoded)
			if _, err := installer.ReadVerifiedInstalledFileBoundedForIdentity(installDir, "manifest.json", installer.MaxManifestBytes, revision, receipt.AuthorKey); err != nil {
				return fmt.Errorf("verify archived repair supplier for %q: %w", name, err)
			}
			return nil
		}
	}

	existing, err := installer.VerifyInstalledIdentity(installDir)
	if err != nil || !existing.Valid {
		return fmt.Errorf("app alias %q already exists but its supplier cannot be verified; uninstall it before installing a replacement", name)
	}
	if !incoming.Valid || incoming.Fingerprint == "" || incoming.AuthorKey == "" {
		return fmt.Errorf("app alias %q belongs to supplier %s; an unsigned or invalid package cannot replace it", name, existing.Fingerprint)
	}
	if incoming.Fingerprint != existing.Fingerprint || incoming.AuthorKey != existing.AuthorKey {
		if evidence.continuity(incoming.AuthorKey) && existing.AuthorKey == evidence.installedKey {
			if logTakeover {
				log.Printf("App %q updated by another key of %s (was key %s): same account, not a takeover", name, publisherAccountLabel(evidence.incoming), existing.Fingerprint)
			}
			return nil
		}
		return fmt.Errorf("app alias %q belongs to a different supplier (%s)", name, existing.Fingerprint)
	}
	// An app pinned to an account does not take updates from a key the
	// account revoked (a lost or stolen device), even the key it came with.
	if s.accountRevokedKey(evidence, incoming.AuthorKey) {
		return fmt.Errorf("app alias %q belongs to %s, who revoked the key %s that signed this package", name, publisherAccountLabel(evidence.installed), incoming.Fingerprint)
	}
	return nil
}

// isInstanceAuthor reports whether sig carries this instance's own author
// key — the identity used by the agent builder and local QBOX packagers.
func (s *Server) isInstanceAuthor(sig installer.SigResult) bool {
	return s.isInstanceAuthorKey(sig.AuthorKey)
}

// isInstanceAuthorKey recognises only keys held by this installation, including
// a previous account's signer. An IAM attestation of a remote key is not proof
// of local ownership and never grants the installation's own-key privileges.
func (s *Server) isInstanceAuthorKey(key string) bool {
	return s.ownsPublisherSigningKey(key)
}

func (s *Server) prepareExistingModuleForInstall(name string) (wasActive, registered bool, err error) {
	if name == "" {
		return false, false, nil
	}
	// Package replacement changes the executable revision. Revoke the old UI
	// generation before any stop/file mutation so it cannot race the update.
	s.revokeFrameTokens(name)
	if s.appRegistry != nil {
		s.appRegistry.ClearFrameReady(name)
	}
	_, cfgErr := s.dexus.GetModuleConfig(name)
	registered = cfgErr == nil
	if cfgErr != nil && !strings.Contains(cfgErr.Error(), "not found") {
		return false, false, fmt.Errorf("inspect existing module before install: %w", cfgErr)
	}
	wasActive = moduleWasActive(s.dexus.ListModules(), name)
	if !wasActive {
		return wasActive, registered, nil
	}
	if stopErr := s.dexus.StopModule(name); stopErr != nil {
		return wasActive, registered, fmt.Errorf("stop existing module before install: %w", stopErr)
	}
	// Windows may keep the executable locked briefly after process termination.
	time.Sleep(500 * time.Millisecond)
	return wasActive, registered, nil
}

func (s *Server) multistorAppsDir() string {
	return resolveAppPath(s.baseDir, s.cfg.DexArchivePath)
}

func (s *Server) installedAppsDir() string {
	// Installed package payloads deliberately stay in the portable multistor
	// beside the executable. Existing Multidex installations have always kept
	// their Library here, and moving only the runtime tree into the per-install
	// security namespace made an upgrade look like a clean installation. The
	// executable boundary is still fail-closed: every managed tree is verified
	// against its package signature and protected activation receipt before it
	// can run or serve an active document. Secrets, grants, identities and those
	// receipts remain in the protected per-user namespace.
	return filepath.Join(s.multistorAppsDir(), "installed")
}

// moduleDataDir is the durable namespace owned by a module. It lives beside
// installed packages and version archives, but outside the signed installed
// payload, so module upgrades preserve databases and user configuration.
func (s *Server) moduleDataDir(name string) string {
	if s.portableAppsRoot != "" {
		return filepath.Join(s.portableAppsRoot, "data", name)
	}
	return filepath.Join(s.securityDir, "app-data", name)
}

// moduleRuntimeDir is disposable process state: caches, temporary files and
// other data that a cleanup may remove without losing user-owned information.
func (s *Server) moduleRuntimeDir(name string) string {
	if s.portableAppsRoot != "" {
		return filepath.Join(filepath.Dir(s.portableAppsRoot), "runtime", "apps", name)
	}
	return filepath.Join(s.securityDir, "app-runtime", name)
}

// moduleStateDir is the compatibility spelling first consumed by native
// modules. State was never released by the host before the data/runtime split,
// so it aliases durable data rather than the disposable runtime namespace.
func (s *Server) moduleStateDir(name string) string {
	return s.moduleDataDir(name)
}

func (s *Server) moduleStorageEnvironment(name string) map[string]string {
	dataDir := s.moduleDataDir(name)
	return map[string]string{
		"MULTIDEX_APP_DATA_DIR":    dataDir,
		"MULTIDEX_APP_RUNTIME_DIR": s.moduleRuntimeDir(name),
		"MULTIDEX_APP_STATE_DIR":   dataDir,
	}
}

const (
	frameCapabilityQuery = "__multidex_cap"
	moduleSandboxBase    = "sandbox allow-scripts allow-forms allow-modals allow-downloads"
	moduleWorkerPolicy   = "; worker-src 'none'; child-src 'none'"
	maxModuleDocument    = 16 << 20
	maxModuleStaticAsset = 32 << 20
	maxStaticServeGlobal = 16
	maxStaticServePerApp = 4
	maxStaticWaitGlobal  = 128
	maxStaticWaitPerApp  = 32
	maxStaticServeWait   = 15 * time.Second
)

// moduleScrollbarDefaults gives every module the same unobtrusive scrollbars
// as the Multidex shell. It intentionally lives in the first, lowest-priority
// cascade layer: normal module-owned inline or linked styles therefore win
// without extra specificity or !important.
const moduleScrollbarDefaults = `<style id="__mdx-scrollbar-defaults__">
@layer multidex-defaults {
  :root {
    --_multidex-scrollbar-accent: 0, 247, 255;
    --_multidex-scrollbar-recess: 0, 0, 0;
  }
  :root[data-mdx-theme="dark"] {
    --_multidex-scrollbar-accent: 0, 214, 255;
    --_multidex-scrollbar-recess: 0, 0, 0;
  }
  :root[data-mdx-theme="light"] {
    --_multidex-scrollbar-accent: 78, 91, 108;
    --_multidex-scrollbar-recess: 210, 214, 219;
  }
  @supports not selector(::-webkit-scrollbar) {
    :where(*) {
      scrollbar-width: thin;
      scrollbar-color: rgba(var(--_multidex-scrollbar-accent), .3) rgba(var(--_multidex-scrollbar-recess), .2);
    }
  }
  :where(*)::-webkit-scrollbar { width: 3px; height: 3px; }
  :where(*)::-webkit-scrollbar-track { background: rgba(var(--_multidex-scrollbar-recess), .2); border-radius: 3px; }
  :where(*)::-webkit-scrollbar-thumb { background: rgba(var(--_multidex-scrollbar-accent), .3); border-radius: 3px; }
  :where(*)::-webkit-scrollbar-thumb:hover { background: rgba(var(--_multidex-scrollbar-accent), .5); }
  :where(*)::-webkit-scrollbar-corner { background: transparent; }
}
</style>`

type bufferedModuleDocument struct {
	header   http.Header
	body     bytes.Buffer
	status   int
	overflow bool
}

func newBufferedModuleDocument() *bufferedModuleDocument {
	return &bufferedModuleDocument{header: make(http.Header)}
}

func (w *bufferedModuleDocument) Header() http.Header { return w.header }

func (w *bufferedModuleDocument) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *bufferedModuleDocument) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.overflow || w.body.Len()+len(data) > maxModuleDocument {
		w.overflow = true
		return len(data), nil
	}
	return w.body.Write(data)
}

func (w *bufferedModuleDocument) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}

// handleMintAppFrameCapability is an admin-only launch primitive used by the
// trusted shell. appScopeVerdict rejects calls from an opaque module frame,
// including no-referrer calls, before this handler can run.
func (s *Server) handleMintAppFrameCapability(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	var request struct {
		RenewSession *string `json:"renew_session"`
		// An automatic recovery passes if_unowned: it must not take the module
		// from another window that still uses it.
		IfUnowned      bool   `json:"if_unowned"`
		NativeWindowID string `json:"native_window_id"`
	}
	if r.Body != nil {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil && err != io.EOF {
			jsonErr(w, "invalid frame capability request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			jsonErr(w, "invalid frame capability request", http.StatusBadRequest)
			return
		}
	}
	if request.RenewSession != nil && !validFrameSessionID(*request.RenewSession) {
		jsonErr(w, "a valid frame session is required", http.StatusBadRequest)
		return
	}
	var nativeAdmission *nativeWindowAdmission
	if request.NativeWindowID != "" {
		if !nativeModuleWindowID.MatchString(request.NativeWindowID) || request.RenewSession != nil || request.IfUnowned {
			jsonErr(w, "invalid native frame request", http.StatusBadRequest)
			return
		}
		if !requestTrustedLocal(r) || requestHostname(r) != "127.0.0.1" || requestScheme(r) != "http" {
			jsonErr(w, "native frames require the local desktop shell", http.StatusForbidden)
			return
		}
		nativeAdmission = s.nativeModuleWindowAdmission(name, request.NativeWindowID)
		if nativeAdmission == nil {
			jsonStatus(w, http.StatusConflict, map[string]string{"error": "native window is no longer current", "code": "native_window_closed"})
			return
		}
	}
	info, err := os.Stat(filepath.Join(s.installedAppsDir(), name))
	if err != nil || !info.IsDir() {
		jsonErr(w, "module not found", http.StatusNotFound)
		return
	}
	// Opening a web-only app is its executable launch boundary. Refresh the
	// signed payload verdict here instead of trusting a frontend status bit.
	if err := s.validateModuleLaunch(name); err != nil {
		if writePackageDependencyError(w, err) {
			return
		}
		jsonErr(w, err.Error(), http.StatusForbidden)
		return
	}
	if err := s.ensureModuleLineage(name); err != nil {
		jsonErr(w, err.Error(), http.StatusForbidden)
		return
	}
	binding, err := s.moduleRevisionBinding(name)
	if err != nil {
		jsonErr(w, "could not bind frame to installed module revision", http.StatusForbidden)
		return
	}
	var token string
	origin := ""
	trustedLocal := requestTrustedLocal(r)
	tunneled := !trustedLocal && requestIsLoopback(r) && s.adminToken != "" && s.remoteAuthorized(r)
	if requestLooksLikeBrowser(r) && !(trustedLocal && requestHostname(r) == "127.0.0.1" && requestScheme(r) == "http") {
		origin = requestScheme(r) + "://" + r.Host
	}
	// Serialize issuance with exposure changes. A request admitted before a
	// switch must publish its frame before the switch can revoke remote frames.
	s.cfgMu.RLock()
	if origin != "" && !trustedLocal && !tunneled && (s.cfg == nil || s.cfg.OnlyLocalhost) {
		s.cfgMu.RUnlock()
		jsonErr(w, "remote access is restricted by Only localhost", http.StatusForbidden)
		return
	}
	if nativeAdmission != nil {
		if s.nativeWindowBeforeMint != nil {
			s.nativeWindowBeforeMint()
		}
		var admitted bool
		token, admitted = s.mintNativeModuleFrame(name, request.NativeWindowID, binding, origin, nativeAdmission)
		if !admitted {
			s.cfgMu.RUnlock()
			jsonStatus(w, http.StatusConflict, map[string]string{"error": "native window is no longer current", "code": "native_window_closed"})
			return
		}
	} else if request.RenewSession != nil {
		var reason string
		token, reason = s.renewFrameSessionReason(name, *request.RenewSession, binding, origin)
		if token == "" {
			s.cfgMu.RUnlock()
			jsonStatus(w, http.StatusConflict, map[string]string{"error": "frame session is no longer current", "code": "frame_" + reason})
			return
		}
	} else {
		var owned bool
		token, owned = s.mintFrameTokenScoped(name, binding, origin, trustedLocal, tunneled, time.Now().Add(frameTokenTTL), request.IfUnowned)
		if owned {
			s.cfgMu.RUnlock()
			jsonStatus(w, http.StatusConflict, map[string]string{"error": "another window uses this module", "code": "frame_owned"})
			return
		}
	}
	s.cfgMu.RUnlock()
	if token == "" {
		jsonErr(w, "could not mint frame capability", http.StatusServiceUnavailable)
		return
	}
	session := frameSessionID(token)
	if session == "" {
		s.revokeFrameToken(token)
		jsonErr(w, "could not mint frame session", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	result := map[string]string{"app": name, "host": s.moduleHostForApp(name), "token": token, "session": session,
		"minted": strconv.FormatUint(s.frameMinted(token), 10)}
	if origin != "" {
		result["host"] = ""
		result["resource_base"] = opaqueFramePrefix + s.frameResourceKey(token)
	}
	jsonOK(w, result)
}

func (s *Server) ensureModuleLineage(name string) error {
	if s.moduleLineages == nil {
		return nil
	}
	lineage, ok := s.moduleLineages.entry(name)
	if !ok || lineage.Tombstoned || lineage.Publisher == "" {
		return fmt.Errorf("module has no protected activation lineage; reinstall from an approved package")
	}
	return nil
}

// handleRevokeAppFrameCapability is the trusted shell's close primitive. It
// revokes one exact frame generation, so a delayed close cannot affect a tab
// reopened in the meantime. Module-origin requests cannot reach this admin
// route even if they suppress Referer or swallow their child-side pagehide.
func (s *Server) handleRevokeAppFrameCapability(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	var body struct {
		Session string `json:"session"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || !validFrameSessionID(body.Session) {
		jsonErr(w, "a valid frame session is required", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		jsonErr(w, "a valid frame session is required", http.StatusBadRequest)
		return
	}
	revoked := s.revokeFrameSession(name, body.Session)
	if revoked && s.appRegistry != nil {
		s.appRegistry.ClearFrameReadySession(name, body.Session)
	}
	jsonOK(w, map[string]interface{}{"ok": true, "revoked": revoked})
}

// installedRevision is the binding of a module as long as its signature file
// stays the same: an update puts a new file there.
type installedRevision struct {
	size     int64
	modified time.Time
	binding  string
}

// moduleRevisionBinding is asked for several times by every request of a page.
func (s *Server) moduleRevisionBinding(name string) (string, error) {
	if !moduleNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid module name")
	}
	installDir := filepath.Join(s.installedAppsDir(), name)
	before, statErr := os.Lstat(filepath.Join(installDir, installer.SignatureName))
	if known, ok := s.installedRevisions.Load(name); ok && statErr == nil && before.Mode().IsRegular() {
		if known := known.(installedRevision); known.size == before.Size() && known.modified.Equal(before.ModTime()) {
			return known.binding, nil
		}
	}
	digest, err := installer.InstalledSignatureDigest(installDir)
	if err != nil {
		s.installedRevisions.Delete(name)
		return "", err
	}
	binding := base64.RawURLEncoding.EncodeToString(digest[:])
	after, err := os.Lstat(filepath.Join(installDir, installer.SignatureName))
	if err == nil && statErr == nil && after.Size() == before.Size() && after.ModTime().Equal(before.ModTime()) &&
		time.Since(after.ModTime()) > 2*time.Second { // a file system may give two quick writes one time
		s.installedRevisions.Store(name, installedRevision{size: after.Size(), modified: after.ModTime(), binding: binding})
	}
	return binding, nil
}

func (s *Server) moduleDocumentCSP(r *http.Request) string {
	// a-<hash>.localhost is a dedicated per-app origin only on the direct desktop
	// listener. Its real origin preserves localStorage/IndexedDB while the
	// fixed 127.0.0.1 shell origin remains DOM-inaccessible. Other authorized
	// shells use an opaque sandbox on their own origin.
	if name := moduleNameFromScopedPath(r.URL.Path); name != "" && s.directAppModuleHost(r, name) {
		_, port, _ := net.SplitHostPort(strings.TrimSpace(r.Host))
		shellOrigin := "http://127.0.0.1"
		if port != "" {
			shellOrigin += ":" + port
		}
		return moduleSandboxBase + " allow-same-origin" + moduleWorkerPolicy + "; base-uri 'none'; object-src 'none'; document-domain 'none'; frame-ancestors " + shellOrigin
	}
	return moduleSandboxBase + moduleWorkerPolicy + "; base-uri 'none'; object-src 'none'; document-domain 'none'; frame-ancestors 'self'"
}

func (s *Server) setModuleDocumentSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	// The CSP duplicates the iframe sandbox so stale frontend markup or a
	// direct navigation cannot erase the server-selected origin boundary.
	w.Header().Set("Content-Security-Policy", s.moduleDocumentCSP(r))
	// Enforce the document.domain prohibition in engines that ignore the CSP
	// spelling, and keep every app host in its own origin agent cluster.
	w.Header().Set("Permissions-Policy", "document-domain=()")
	w.Header().Set("Origin-Agent-Cluster", "?1")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func (s *Server) frameTokenForDocument(r *http.Request, name string) string {
	if token := r.URL.Query().Get(frameCapabilityQuery); s.appFromFrameRequest(r, token) == name {
		return token
	}
	if s.directAppModuleHost(r, name) && strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return s.activeFrameTokenForApp(name)
	}
	return ""
}

func moduleDocumentRedirectAllowed(r *http.Request, name, location string) bool {
	location = strings.TrimSpace(location)
	if location == "" {
		return false
	}
	reference, err := url.Parse(location)
	if err != nil {
		return false
	}
	base := &url.URL{Scheme: requestScheme(r), Host: r.Host, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	target := base.ResolveReference(reference)
	if target.User != nil || !requestOriginMatches(r, target.Scheme+"://"+target.Host) {
		return false
	}
	return moduleNameFromScopedPath(target.Path) == name
}

func moduleDocumentRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// sanitizeDexusProxyRequest clones r and strips host admin credentials
// (multidex_session / multidex_csrf cookies, X-Multidex-CSRF, and the host
// MULTIDEX_ADMIN_TOKEN Bearer header) before forwarding /v1/<module>/... to
// an untrusted module backend. Module-scoped X-Multidex-App-Token and
// module-owned cookies/tokens pass through intact.
func (s *Server) sanitizeDexusProxyRequest(r *http.Request) *http.Request {
	req := r.Clone(r.Context())
	req.Header = r.Header.Clone()
	req.Header.Del("X-Multidex-CSRF")
	if s.validAdminToken(r) {
		req.Header.Del("Authorization")
	}
	if rawCookies := req.Header.Values("Cookie"); len(rawCookies) > 0 {
		var kept []string
		for _, raw := range rawCookies {
			for _, part := range strings.Split(raw, ";") {
				trimmed := strings.TrimSpace(part)
				if trimmed == "" {
					continue
				}
				key, _, _ := strings.Cut(trimmed, "=")
				key = strings.TrimSpace(key)
				if strings.EqualFold(key, adminSessionCookie) || strings.EqualFold(key, adminCSRFCookie) {
					continue
				}
				kept = append(kept, trimmed)
			}
		}
		req.Header.Del("Cookie")
		if len(kept) > 0 {
			req.Header.Set("Cookie", strings.Join(kept, "; "))
		}
	}
	return req
}

func stripDexusResponseSetCookies(headers http.Header, allowModuleCookies bool) {
	if !allowModuleCookies {
		headers.Del("Set-Cookie")
		headers.Del("Set-Cookie2")
		return
	}
	for _, headerName := range []string{"Set-Cookie", "Set-Cookie2"} {
		values := headers.Values(headerName)
		if len(values) == 0 {
			continue
		}
		var kept []string
		for _, v := range values {
			pair, _, _ := strings.Cut(v, ";")
			name, _, _ := strings.Cut(pair, "=")
			name = strings.TrimSpace(name)
			if strings.EqualFold(name, adminSessionCookie) || strings.EqualFold(name, adminCSRFCookie) {
				continue
			}
			kept = append(kept, v)
		}
		headers.Del(headerName)
		for _, v := range kept {
			headers.Add(headerName, v)
		}
	}
}

type dexusCookieFilterWriter struct {
	http.ResponseWriter
	allowModuleCookies bool
	wroteHeader        bool
}

func (w *dexusCookieFilterWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		stripDexusResponseSetCookies(w.Header(), w.allowModuleCookies)
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *dexusCookieFilterWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *dexusCookieFilterWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *dexusCookieFilterWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// handleDexusRoute leaves API/streaming traffic byte-for-byte delegated to
// Dexus (with host admin credentials stripped). Only a browser document
// navigation is buffered so Multidex can inject the same scoped SDK bootstrap
// web-only modules receive. This lets existing native UIs use their own
// proxied API across the isolated module origin.
func (s *Server) handleDexusRoute(w http.ResponseWriter, r *http.Request) {
	name := moduleNameFromScopedPath(r.URL.Path)
	if !s.moduleDocumentRequest(r) {
		if name == "" {
			s.dexus.ServeHTTP(w, r)
			return
		}
		proxied := s.sanitizeDexusProxyRequest(r)
		// Keep WebSocket hijacking direct while still filtering HTTP responses.
		if strings.TrimSpace(r.Header.Get("Upgrade")) != "" {
			s.dexus.ServeHTTP(w, proxied)
			return
		}
		filtered := &dexusCookieFilterWriter{
			ResponseWriter:     w,
			allowModuleCookies: s.directAppModuleHost(r, name),
		}
		s.dexus.ServeHTTP(filtered, proxied)
		return
	}
	s.setModuleDocumentSecurityHeaders(w, r)
	documentToken := s.frameTokenForDocument(r, name)
	if documentToken == "" {
		http.Error(w, "a current frame capability is required for module documents", http.StatusForbidden)
		return
	}
	if err := s.validateModuleLaunch(name); err != nil {
		if writePackageDependencyError(w, err) {
			return
		}
		http.Error(w, "module payload verification failed", http.StatusForbidden)
		return
	}
	capture := newBufferedModuleDocument()
	request := s.sanitizeDexusProxyRequest(r)
	request.Header.Del("Accept-Encoding")
	s.dexus.ServeHTTP(capture, request)
	// A different revision may have activated while the native document was
	// being produced. Never release its bytes under the old frame's origin.
	if s.appFromFrameToken(documentToken) != name {
		http.Error(w, "module frame identity changed while loading", http.StatusConflict)
		return
	}
	if capture.overflow {
		http.Error(w, "module document exceeds 16 MiB", http.StatusBadGateway)
		return
	}
	status := capture.status
	if status == 0 {
		status = http.StatusOK
	}
	body := capture.body.Bytes()
	contentType := strings.ToLower(capture.Header().Get("Content-Type"))
	encoded := strings.TrimSpace(capture.Header().Get("Content-Encoding")) != ""
	if status >= 200 && status < 300 && encoded {
		http.Error(w, "encoded module documents cannot be security-instrumented", http.StatusBadGateway)
		return
	}
	if status >= 200 && status < 300 && !encoded && activeXMLDocument(contentType, body, r.URL.Path) {
		http.Error(w, "active XML/SVG module documents are not supported", http.StatusForbidden)
		return
	}
	if moduleDocumentRedirectStatus(status) && !moduleDocumentRedirectAllowed(r, name, capture.Header().Get("Location")) {
		http.Error(w, "module document redirect escaped its isolated app origin", http.StatusBadGateway)
		return
	}
	if status >= 200 && status < 300 && !encoded && htmlDocument(contentType, body, r.URL.Path) {
		prelude := s.appDocumentPrelude(name, documentToken, r.URL.Query().Get("__multidex_debug") == "1")
		body = []byte(injectAfterHead(string(body), prelude))
	}
	for header, values := range capture.Header() {
		w.Header()[header] = append([]string(nil), values...)
	}
	stripDexusResponseSetCookies(w.Header(), s.directAppModuleHost(r, name))
	// Upstream native modules cannot weaken the frame boundary or trigger an
	// out-of-band HTTP Refresh navigation after the redirect check above.
	w.Header().Del("Refresh")
	s.setModuleDocumentSecurityHeaders(w, r)
	if status >= 200 && status < 300 && !encoded && htmlDocument(contentType, body, r.URL.Path) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// moduleDocumentRequest recognizes installed native-module documents proxied
// through /v1/<name>/. Web-only documents set the same headers in their
// dedicated file handler below.
func (s *Server) moduleDocumentRequest(r *http.Request) bool {
	if !requestWantsDocument(r) || !strings.HasPrefix(r.URL.Path, "/v1/") {
		return false
	}
	name := strings.TrimPrefix(r.URL.Path, "/v1/")
	if cut := strings.IndexByte(name, '/'); cut >= 0 {
		name = name[:cut]
	}
	if !moduleNameRe.MatchString(name) || name == "providers" {
		return false
	}
	info, err := os.Stat(filepath.Join(s.installedAppsDir(), name))
	return err == nil && info.IsDir()
}

func requestIsModuleServiceWorker(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Service-Worker")), "script") ||
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")), "serviceworker")
}

func (s *Server) acquireStaticServe(name string) (func(), bool) {
	s.staticServeMu.Lock()
	defer s.staticServeMu.Unlock()
	return s.acquireStaticServeLocked(name)
}

func (s *Server) acquireStaticServeLocked(name string) (func(), bool) {
	if s.staticServePaused[name] != nil || s.staticServeTotal >= maxStaticServeGlobal || s.staticServeByApp[name] >= maxStaticServePerApp {
		return nil, false
	}
	if s.staticServeByApp == nil {
		s.staticServeByApp = make(map[string]int)
	}
	s.staticServeTotal++
	s.staticServeByApp[name]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.staticServeMu.Lock()
			defer s.staticServeMu.Unlock()
			s.staticServeTotal--
			if s.staticServeByApp[name] <= 1 {
				delete(s.staticServeByApp, name)
				if pause := s.staticServePaused[name]; pause != nil {
					pause.signalDrained()
				}
			} else {
				s.staticServeByApp[name]--
			}
			s.dispatchStaticServeLocked()
		})
	}, true
}

var errStaticServeBusy = errors.New("module asset serving is busy")

type staticServePause struct {
	drained chan struct{}
	once    sync.Once
}

func (p *staticServePause) signalDrained() { p.once.Do(func() { close(p.drained) }) }

// The caller owns moduleOps for name. Keep that per-app mutation reservation,
// but never hold staticServeMu while waiting: readers must be able to release
// their handles. Requests arriving during a pause retain their existing bounded
// admission wait, and unrelated apps continue serving normally.
func (s *Server) pauseStaticServeForMutation(ctx context.Context, name string) (func(), error) {
	bounded, cancel := context.WithTimeout(ctx, maxStaticServeWait)
	defer cancel()
	s.staticServeMu.Lock()
	if err := bounded.Err(); err != nil {
		s.staticServeMu.Unlock()
		return nil, err
	}
	if s.staticServePaused[name] != nil {
		s.staticServeMu.Unlock()
		return nil, errors.New("app asset serving is already paused for mutation")
	}
	if s.staticServePaused == nil {
		s.staticServePaused = make(map[string]*staticServePause)
	}
	pause := &staticServePause{drained: make(chan struct{})}
	s.staticServePaused[name] = pause
	if s.staticServeByApp[name] == 0 {
		pause.signalDrained()
	}
	s.staticServeMu.Unlock()
	var once sync.Once
	resume := func() {
		once.Do(func() {
			s.staticServeMu.Lock()
			defer s.staticServeMu.Unlock()
			if s.staticServePaused[name] == pause {
				delete(s.staticServePaused, name)
				s.dispatchStaticServeLocked()
			}
		})
	}
	select {
	case <-pause.drained:
	case <-bounded.Done():
	}
	if err := bounded.Err(); err != nil {
		resume()
		return nil, err
	}
	return resume, nil
}

type staticServeWaiter struct {
	name    string
	ctx     context.Context
	ready   chan struct{}
	release func()
}

// Keep the verified-byte memory limit, but let an ordinary browser burst wait
// for its next slot. Only queued requests allocate a timer. No lifecycle or
// filesystem lock is held while waiting, and every queue has a finite bound.
func (s *Server) waitStaticServe(ctx context.Context, name string) (func(), error) {
	s.staticServeMu.Lock()
	if err := ctx.Err(); err != nil {
		s.staticServeMu.Unlock()
		return nil, err
	}
	if release, ok := s.acquireStaticServeLocked(name); ok {
		s.staticServeMu.Unlock()
		return release, nil
	}
	waitingForApp := 0
	for _, waiting := range s.staticServeWaiters {
		if waiting.name == name {
			waitingForApp++
		}
	}
	if len(s.staticServeWaiters) >= maxStaticWaitGlobal || waitingForApp >= maxStaticWaitPerApp {
		s.staticServeMu.Unlock()
		return nil, errStaticServeBusy
	}
	bounded, cancel := context.WithTimeout(ctx, maxStaticServeWait)
	defer cancel()
	waiter := &staticServeWaiter{name: name, ctx: bounded, ready: make(chan struct{})}
	s.staticServeWaiters = append(s.staticServeWaiters, waiter)
	s.staticServeMu.Unlock()
	select {
	case <-waiter.ready:
	case <-bounded.Done():
	}
	s.staticServeMu.Lock()
	release := waiter.release
	if release == nil {
		for i, waiting := range s.staticServeWaiters {
			if waiting == waiter {
				copy(s.staticServeWaiters[i:], s.staticServeWaiters[i+1:])
				s.staticServeWaiters[len(s.staticServeWaiters)-1] = nil
				s.staticServeWaiters = s.staticServeWaiters[:len(s.staticServeWaiters)-1]
				break
			}
		}
	}
	s.staticServeMu.Unlock()
	if err := bounded.Err(); err != nil {
		// Cancellation can race a grant. Return its slot before reporting the
		// cancellation, otherwise enough disconnected loaders exhaust capacity.
		if release != nil {
			release()
		}
		return nil, err
	}
	return release, nil
}

// Reserve capacity before waking each waiter so a later request cannot steal
// it. Skip an app whose own slots are full; it must not block other apps.
func (s *Server) dispatchStaticServeLocked() {
	remaining := s.staticServeWaiters[:0]
	for _, waiter := range s.staticServeWaiters {
		if waiter.ctx.Err() != nil {
			close(waiter.ready)
			continue
		}
		if release, ok := s.acquireStaticServeLocked(waiter.name); ok {
			waiter.release = release
			close(waiter.ready)
		} else {
			remaining = append(remaining, waiter)
		}
	}
	for i := len(remaining); i < len(s.staticServeWaiters); i++ {
		s.staticServeWaiters[i] = nil
	}
	s.staticServeWaiters = remaining
}

func (s *Server) handleServeModuleFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		http.NotFound(w, r)
		return
	}
	if requestIsModuleServiceWorker(r) {
		http.Error(w, "persistent service workers are disabled for installed apps", http.StatusForbidden)
		return
	}

	// Resolve the module directory
	moduleDir := filepath.Join(s.installedAppsDir(), name)
	if _, err := os.Stat(moduleDir); os.IsNotExist(err) {
		http.NotFound(w, r)
		return
	}

	// Extract the relative path from the request URL
	// PathValue("name") matches {name}, so the rest of the path is what we want.
	// For "GET /modules/{name}/", the path is empty.
	// For "GET /modules/{name}/foo/bar", the path is "foo/bar".
	prefix := "/modules/" + name + "/"
	relPath := strings.TrimPrefix(r.URL.Path, prefix)
	if relPath == "" || relPath == "/" {
		// If it's a directory request, we might want to serve index.html
		// Let's try to find it in the manifest first if possible, or just default to index.html
		relPath = "index.html"
	}

	fullPath := filepath.Join(moduleDir, relPath)
	// Security check: the resolved path must be the module dir itself or live
	// under it. A bare prefix match would also accept sibling directories
	// ("calc" matching "calc-evil"), so require the path separator boundary.
	cleanDir := filepath.Clean(moduleDir)
	cleanPath := filepath.Clean(fullPath)
	if cleanPath != cleanDir && !strings.HasPrefix(cleanPath, cleanDir+string(filepath.Separator)) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	isDocument := requestWantsDocument(r) || isHTMLPath(relPath)
	documentToken := ""
	serveFrameToken := ""
	if isDocument {
		s.setModuleDocumentSecurityHeaders(w, r)
		documentToken = s.frameTokenForDocument(r, name)
		if documentToken == "" {
			http.Error(w, "a current frame capability is required for module documents", http.StatusForbidden)
			return
		}
		serveFrameToken = documentToken
	} else if s.directAppModuleHost(r, name) {
		serveFrameToken = s.activeFrameTokenForApp(name)
		if serveFrameToken == "" {
			http.Error(w, "a current frame capability is required for module assets", http.StatusForbidden)
			return
		}
	}
	releaseServe, err := s.waitStaticServe(r.Context(), name)
	if err != nil {
		if r.Context().Err() != nil {
			http.Error(w, "module asset request was cancelled", http.StatusRequestTimeout)
		} else {
			w.Header().Set("Retry-After", "1")
			http.Error(w, errStaticServeBusy.Error(), http.StatusServiceUnavailable)
		}
		return
	}
	defer releaseServe()
	// Never let a request queued by an old document borrow the replacement
	// document's token after a reinstall or frame revocation.
	if serveFrameToken != "" && s.appFromFrameToken(serveFrameToken) != name {
		http.Error(w, "module frame identity changed while waiting", http.StatusConflict)
		return
	}
	receipt, hasReceipt, err := s.validatedModuleActivationReceipt(name)
	if err != nil {
		http.Error(w, "module activation receipt mismatch", http.StatusForbidden)
		return
	}
	if isDocument {
		// Direct navigation is also an executable boundary and may bypass the
		// shell's capability-mint endpoint. Re-hash the signed payload before
		// returning a document; a failed verdict poisons the registry bit.
		if err := s.validateModuleLaunch(name); err != nil {
			if writePackageDependencyError(w, err) {
				return
			}
			http.Error(w, "module payload verification failed", http.StatusForbidden)
			return
		}
	} else if !hasReceipt && (s.appRegistry == nil || !s.appRegistry.Signed(name)) {
		// A protected activation receipt is already an immutable trust verdict:
		// the read below binds the opened file to its exact signature revision and
		// author key. Allow receipt-backed assets while the asynchronous startup
		// verifier is still populating the registry; otherwise a cold start can
		// cache blank icons for every module verified after the first one.
		// Packages without a receipt still require the compiled registry verdict.
		http.Error(w, "module payload is not trusted", http.StatusForbidden)
		return
	}

	// Serve only bytes named and hashed by signature.json. Reading through an
	// os.Root-backed verified handle rejects added files, symlink/reparse
	// escapes and verify-then-open swaps.
	assetLimit := int64(maxModuleStaticAsset)
	if isDocument {
		assetLimit = int64(maxModuleDocument)
	}
	if s.staticServeBeforeRead != nil {
		s.staticServeBeforeRead()
	}
	var data []byte
	if hasReceipt {
		revisionRaw, decodeErr := base64.RawURLEncoding.DecodeString(receipt.Revision)
		if decodeErr != nil || len(revisionRaw) != sha256.Size {
			http.Error(w, "module activation receipt is invalid", http.StatusForbidden)
			return
		}
		var revision [sha256.Size]byte
		copy(revision[:], revisionRaw)
		data, err = installer.ReadVerifiedInstalledFileBoundedForIdentity(
			moduleDir, filepath.ToSlash(relPath), assetLimit, revision, receipt.AuthorKey,
		)
	} else {
		data, err = installer.ReadVerifiedInstalledFileBounded(moduleDir, filepath.ToSlash(relPath), assetLimit)
	}
	if err != nil {
		if errors.Is(err, installer.ErrVerifiedFileTooLarge) {
			http.Error(w, "module asset exceeds the serving limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "module asset verification failed", http.StatusForbidden)
		return
	}
	if serveFrameToken != "" && s.appFromFrameToken(serveFrameToken) != name {
		http.Error(w, "module frame identity changed while loading", http.StatusConflict)
		return
	}
	contentType := mime.TypeByExtension(filepath.Ext(relPath))
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	if isDocument && int64(len(data)) > int64(maxModuleDocument) {
		http.Error(w, "module document exceeds the serving limit", http.StatusRequestEntityTooLarge)
		return
	}
	if isDocument && activeXMLDocument(contentType, data, relPath) {
		http.Error(w, "active XML/SVG module documents are not supported", http.StatusForbidden)
		return
	}
	if isDocument && htmlDocument(contentType, data, relPath) {
		prelude := s.appDocumentPrelude(name, documentToken, r.URL.Query().Get("__multidex_debug") == "1")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		body := []byte(injectAfterHead(string(data), prelude))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
		return
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, filepath.Base(relPath), time.Time{}, bytes.NewReader(data))
}

func isHTMLPath(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".html" || ext == ".htm"
}

func htmlDocument(contentType string, data []byte, name string) bool {
	contentType = strings.ToLower(contentType)
	if strings.Contains(contentType, "text/html") || isHTMLPath(name) {
		return true
	}
	trimmed := strings.ToLower(string(bytes.TrimSpace(data)))
	return strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html") ||
		strings.HasPrefix(trimmed, "<head") || strings.HasPrefix(trimmed, "<body")
}

func activeXMLDocument(contentType string, data []byte, name string) bool {
	contentType = strings.ToLower(contentType)
	ext := strings.ToLower(filepath.Ext(name))
	trimmed := strings.ToLower(string(bytes.TrimSpace(data)))
	return ext == ".svg" || ext == ".xhtml" || strings.Contains(contentType, "svg") ||
		strings.Contains(contentType, "xhtml") || strings.Contains(contentType, "xml") ||
		strings.HasPrefix(trimmed, "<svg") || strings.HasPrefix(trimmed, "<?xml")
}

// appIdentityScript renders the inline script that hands one frame its own
// identity. The supplied credential must be a frame token minted for exactly
// this app; stable native-process tokens and cross-app tokens are rejected.
func (s *Server) appIdentityScript(name, token string) string {
	if s.appFromFrameToken(token) != name {
		return ""
	}
	// json.Marshal escapes <, > and & as \u00xx, so the payload cannot close
	// the script element even if a name ever carried markup.
	identity := map[string]string{"name": name, "token": token}
	if origin := s.frameShellOrigin(token); origin != "" {
		identity["shell_origin"] = origin
		identity["resource_base"] = opaqueFramePrefix + s.frameResourceKey(token)
	}
	payload, err := json.Marshal(identity)
	if err != nil {
		return ""
	}
	return `<script>window.__MULTIDEX_APP__=Object.freeze(` + string(payload) + `);</script>` +
		`<script src="/js/sdk/multidex-app.js"></script>`
}

func (s *Server) appDocumentPrelude(name, token string, debug bool) string {
	identity := s.appIdentityScript(name, token)
	if identity == "" {
		return ""
	}
	prelude := moduleScrollbarDefaults + identity
	if debug {
		prelude += `<script src="/js/app-runtime-debug.js"></script>`
	}
	return prelude
}

// injectAfterHead places a prelude immediately inside <head> so it runs before
// the app's own scripts; documents without a head get it up front.
func injectAfterHead(html, prelude string) string {
	lower := strings.ToLower(html)
	if head := strings.Index(lower, "<head"); head >= 0 {
		if end := strings.Index(lower[head:], ">"); end >= 0 {
			at := head + end + 1
			return html[:at] + prelude + html[at:]
		}
	}
	return prelude + html
}

func (s *Server) registerOrUpdateModule(result *installer.Result) error {
	workDir := result.InstallDir
	commandArgs := []string{}
	if result.StructuredLaunch != nil {
		workDir = result.StructuredLaunch.WorkDir
		commandArgs = result.StructuredLaunch.Argv()
	}
	policy := qbox2RuntimePolicy(result.StructuredLaunch, result.InstallDir)
	console := result.Manifest.Console
	if policy != nil && policy.Container != nil {
		console = nil // a container has no terminal of the user
	}
	err := s.dexus.RegisterModuleWithRuntimePolicy(result.Manifest.Name, result.Manifest.Version, result.Command, commandArgs, workDir, result.Manifest.Autostart, result.Manifest.Frontend, console, policy)
	if err == nil {
		return nil
	}
	if !strings.Contains(err.Error(), "already registered") {
		return fmt.Errorf("register module: %w", err)
	}
	// An upgrade replaces the package, not the installation's own settings.
	// Autostart and parameters are the user's choice — the manifest only seeds
	// them at first registration (RegisterModule above). Rebuilding the config
	// from the manifest reset the autostart checkbox and erased parameters on
	// every reinstall, so the flag looked like it never stuck: agent edits and
	// store updates reinstall constantly. Args, env and secrets survive as nil
	// (dexus keeps the stored launch profile when an update omits them).
	cfg := dexussrv.ModuleConfig{
		Command:       result.Command,
		CommandArgs:   commandArgs,
		RuntimePolicy: policy,
		WorkDir:       workDir,
		Version:       result.Manifest.Version,
		Autostart:     result.Manifest.Autostart,
		Frontend:      result.Manifest.Frontend,
		Parameters:    map[string]interface{}{},
	}
	if current, cfgErr := s.dexus.GetModuleConfig(result.Manifest.Name); cfgErr == nil {
		cfg.Autostart = current.Autostart
		if current.Command == "" && result.Command != "" {
			// A page had nothing to start, so its flag was not a choice yet.
			cfg.Autostart = current.Autostart || result.Manifest.Autostart
		}
		cfg.Parameters = cloneAnyMap(current.Parameters)
	}
	if err := s.dexus.SetModuleConfig(result.Manifest.Name, cfg); err != nil {
		return fmt.Errorf("update registered module: %w", err)
	}
	if err := s.dexus.SetModuleConsole(result.Manifest.Name, console); err != nil {
		return fmt.Errorf("update module console capability: %w", err)
	}
	return nil
}

type moduleRuntimeSnapshot struct {
	config  dexussrv.ModuleConfig
	console *consolekit.Declaration
}

func (s *Server) captureModuleRuntime(name string) (*moduleRuntimeSnapshot, error) {
	current, err := s.dexus.GetModuleConfig(name)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, nil
		}
		return nil, fmt.Errorf("snapshot existing module launch profile: %w", err)
	}
	copyConfig := *current
	copyConfig.CommandArgs = append([]string(nil), current.CommandArgs...)
	copyConfig.Args = s.persistentModuleArgs(name, current.Args)
	copyConfig.Env = cloneStringMap(current.Env)
	copyConfig.SecretEnvKeys = append([]string(nil), current.SecretEnvKeys...)
	copyConfig.Parameters = cloneAnyMap(current.Parameters)
	// GetModuleConfig intentionally never returns secret values. A nil overlay
	// tells Dexus to retain its protected values while restoring public fields.
	copyConfig.SecretEnv = nil
	var console *consolekit.Declaration
	for _, module := range s.dexus.ListModules() {
		if module.Name != name || module.Console == nil {
			continue
		}
		copyConsole := *module.Console
		copyConsole.Args = append([]string(nil), module.Console.Args...)
		console = &copyConsole
		break
	}
	return &moduleRuntimeSnapshot{config: copyConfig, console: console}, nil
}

func (s *Server) restoreModuleRuntime(name string, snapshot *moduleRuntimeSnapshot) error {
	if snapshot == nil {
		return nil
	}
	var restoreErr error
	if err := s.dexus.SetModuleConfig(name, snapshot.config); err != nil {
		restoreErr = errors.Join(restoreErr, fmt.Errorf("config: %w", err))
	}
	if err := s.dexus.SetModuleConsole(name, snapshot.console); err != nil {
		restoreErr = errors.Join(restoreErr, fmt.Errorf("console: %w", err))
	}
	return restoreErr
}

func (s *Server) projectInstalledModule(result *installer.Result, signature installer.SigResult) {
	s.revokeFrameTokens(result.Manifest.Name)
	s.setModuleType(result.Manifest.Name, result.Manifest.Type)
	if s.appRegistry != nil {
		s.appRegistry.RegisterManifest(result.Manifest)
		s.appRegistry.SetSigned(result.Manifest.Name, signature.Valid)
	}
}

func (s *Server) publishInstall(out installOutcome) {
	if out.ProviderOperation != nil {
		if s.bus != nil {
			s.bus.Publish("stack_provider_installed", map[string]any{"provider_id": out.ProviderID, "operation_id": out.ProviderOperation.ID})
		}
		return
	}
	if !out.Committed || out.Result == nil {
		return
	}
	_, release, err := s.moduleOps.acquire(context.Background(), out.Result.Manifest.Name)
	if err != nil {
		log.Printf("Warning: could not publish installed module: %v", err)
		return
	}
	defer release()
	s.publishInstallUnderOperation(out)
}

// Callers that already own moduleOps must keep the freshness check and its
// notifications inside that operation, without re-entering the coordinator.
func (s *Server) publishInstallUnderOperation(out installOutcome) {
	if out.ProviderOperation != nil {
		return
	}
	if !out.Committed || out.Result == nil {
		return
	}
	result := out.Result
	if s.moduleLineages != nil {
		current, exists := s.moduleLineages.entry(result.Manifest.Name)
		if !exists || current.Tombstoned || current.PackageDigest != out.PackageDigest ||
			current.Version != result.Manifest.Version || current.AuthorKey != out.Signature.AuthorKey {
			return // Superseded results remain historical receipts, not live state.
		}
	}
	if s.appRegistry != nil {
		entry, _ := s.appRegistry.Describe(result.Manifest.Name)
		s.bus.Publish("bus_registry_changed", map[string]interface{}{
			"name": result.Manifest.Name, "revision": s.appRegistry.Revision(), "api_error": entry.APIError,
		})
	}
	s.notifyMCPListChanged()
	payload := map[string]interface{}{
		"name":            result.Manifest.Name,
		"version":         result.Manifest.Version,
		"permission_diff": out.PermissionDiff,
	}
	if out.PackageDigest != "" {
		payload["package_digest"] = out.PackageDigest
	}
	s.bus.Publish("module_installed", payload)
	s.bus.Publish("sharing_changed", map[string]interface{}{
		"name": result.Manifest.Name,
	})
}

func (s *Server) enrichModulesWithStoreMetadata(mods []dexussrv.ModuleInfo) []map[string]interface{} {
	products, err := s.cachedProducts()
	if err != nil {
		log.Printf("Warning: could not load dex metadata for status: %v", err)
	}
	byName := make(map[string]qboxstore.Product, len(products))
	for _, product := range products {
		byName[product.Name] = product
	}

	permissions := s.modulePermissions()
	pendingConsents := pendingConsentCounts(permissions.Consents)
	enriched := make([]map[string]interface{}, 0, len(mods))
	for _, mod := range mods {
		item := map[string]interface{}{
			"name":         mod.Name,
			"display_name": "",
			"description":  "",
			"icon":         "",
			"category":     "",
			"platforms":    []string{},
			"status":       mod.Status,
			"autostart":    mod.Autostart,
			"frontend":     mod.Frontend,
			"parameters":   mod.Parameters,
		}
		moduleType := s.moduleType(mod.Name)
		item["type"] = moduleType
		item["group_id"] = s.groups.Resolve(mod.Name, moduleType)
		if mod.Version != "" {
			item["version"] = mod.Version
		}
		item["package_digest"] = s.activeModulePackageDigest(mod.Name, mod.Version)
		if mod.Port != 0 {
			item["port"] = mod.Port
		}
		if mod.PID != 0 {
			item["pid"] = mod.PID
		}
		if mod.StartTime != nil {
			item["start_time"] = mod.StartTime
		}
		if mod.LastError != "" {
			item["last_error"] = mod.LastError
		}
		if product, ok := byName[mod.Name]; ok {
			item["latest_version"] = product.Version
		}
		// The running route belongs to the selected installed revision, while
		// catalog metadata can describe a newer archived package.
		if strings.TrimSpace(mod.Command) == "" {
			item["runtime"] = "web"
		} else {
			item["runtime"] = "native"
		}
		item["console_supported"] = mod.Console != nil && mod.Console.Interactive()
		item["protocol_version"] = appcontract.StandardVersion
		if s.appRegistry != nil {
			if app, ok := s.appRegistry.Describe(mod.Name); ok {
				if app.ProtocolVersion != "" {
					item["protocol_version"] = app.ProtocolVersion
				}
				if app.ConsoleContract != nil && !app.ConsoleContract.Supported {
					item["console_supported"] = false
				}
				// Registry entries are derived from the committed installed manifest,
				// including when archiving failed or an older release was activated.
				// The archive supplies only latest_version, never live presentation.
				if app.Version == mod.Version || mod.Version == "" {
					item["display_name"] = app.Title
					item["description"] = app.Description
					item["icon"] = app.Icon
					item["category"] = app.Category
					item["platforms"] = append([]string{}, app.Platforms...)
				}
				apiInfo := map[string]interface{}{
					"declared": app.API != nil,
					"signed":   app.Signed,
					"error":    app.APIError,
					"enabled":  s.appBus != nil,
				}
				if app.API != nil {
					apiInfo["tools"] = len(app.API.Tools)
					apiInfo["skills"] = len(app.API.Skills)
					apiInfo["events"] = len(app.API.Events)
					apiInfo["uses"] = len(app.API.Uses)
				}
				if s.appBus != nil && permissions.PolicyMode == "declared" {
					apiInfo["pending_consents"] = pendingConsents[mod.Name]
				}
				apiInfo["pending_permissions"] = permissions.pendingForModule(mod.Name)
				item["api"] = apiInfo
			}
		}
		enriched = append(enriched, item)
	}
	return enriched
}

func installResponse(out installOutcome) map[string]interface{} {
	if out.ProviderOperation != nil {
		return map[string]interface{}{"provider_installed": true, "module_installed": false, "provider_id": out.ProviderID, "version": out.Result.Manifest.Version, "provider_operation": out.ProviderOperation, "package_digest": out.PackageDigest}
	}
	resp := map[string]interface{}{
		"message":  "installed",
		"name":     out.Result.Manifest.Name,
		"version":  out.Result.Manifest.Version,
		"archived": out.Archived,
	}
	if out.PackageDigest != "" {
		resp["package_digest"] = out.PackageDigest
	}
	if out.ArchiveErr != nil {
		resp["archive_error"] = out.ArchiveErr.Error()
	}
	if out.CleanupErr != nil {
		resp["cleanup_error"] = out.CleanupErr.Error()
	}
	resp["restarted"] = out.Restarted
	if out.RestartPending {
		resp["restart_pending"] = true
	}
	if out.RestartErr != nil {
		resp["restart_error"] = out.RestartErr.Error()
	}
	resp["signature"] = out.Signature
	resp["permission_diff"] = out.PermissionDiff
	width := map[string]bool{}
	for _, change := range out.PermissionDiff {
		if change.Change == "added" {
			width[change.App] = true
		}
	}
	resp["permission_width"] = len(width)
	return resp
}

func (s *Server) handleInstallModule(w http.ResponseWriter, r *http.Request) {
	// Bound the whole request body up front (package limit + multipart
	// overhead): ParseMultipartForm's argument only caps what is buffered in
	// memory, not how much a client may send, so without this an upload
	// could fill the disk before any other check runs.
	steadyUpload(w, r)
	r.Body = http.MaxBytesReader(w, r.Body, maxDexSize+(1<<20))
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		jsonErr(w, "invalid multipart form: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			if err := r.MultipartForm.RemoveAll(); err != nil {
				log.Printf("Unable to remove multipart upload scratch files: %v", err)
			}
		}
	}()

	file, header, err := r.FormFile("package")
	if err != nil {
		jsonErr(w, "missing 'package' field: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	if !qdex.IsPackage(header.Filename) {
		jsonErr(w, "file must have .qbox extension", http.StatusBadRequest)
		return
	}

	// Write upload to a temp file.
	tmp, err := os.CreateTemp("", "multidex-install-*.qbox")
	if err != nil {
		jsonErr(w, "server error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	if _, err := tmp.ReadFrom(file); err != nil {
		jsonErr(w, "write temp file: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmp.Close()

	if manifest, err := installer.ReadManifestFromDex(tmp.Name()); err == nil && stackmanager.IsProviderPackage(manifest) {
		s.respondProviderPackageImport(w, r, tmp.Name())
		return
	}

	out, err := s.installDexPackageExpected(r.Context(), tmp.Name(), moduleInstallExpectation{executionTarget: r.FormValue("target"), expectedPackageDigest: r.FormValue("expected_sha256")})
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		if writeExecutionChoiceError(w, err) {
			return
		}
		var trustErr *authorTrustRequiredError
		if errors.As(err, &trustErr) {
			sig := trustErr.Signature
			jsonStatus(w, http.StatusPreconditionRequired, map[string]interface{}{
				"error":   "this package author is not trusted on this device",
				"code":    "author_trust_required",
				"author":  authorTrustDetailsWithToken(sig, trustErr.Account, trustErr.Attestation),
				"actions": []string{"cancel", "trust_and_install"},
			})
			return
		}
		log.Printf("Install of %q failed: %v", filepath.Base(header.Filename), err)
		jsonErr(w, "install failed: "+err.Error(), http.StatusBadRequest)
		return
	}

	log.Printf("Installed module %q v%s from %s", out.Result.Manifest.Name, out.Result.Manifest.Version, header.Filename)

	s.publishInstall(out)
	jsonOK(w, installResponse(out))
}

func (s *Server) handleUninstallModule(w http.ResponseWriter, r *http.Request) {
	deleteData, err := moduleUninstallDeleteData(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	name := r.PathValue("name")
	if !validModuleAlias(name) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	queued, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()
	if queued {
		log.Printf("Uninstall of %q resumed from the per-app queue", name)
	}
	// The per-alias operation is the mutation boundary. A global s.mu here would
	// unnecessarily freeze listener/status work during process and SMB waits.
	moduleCfg, cfgErr := s.dexus.GetModuleConfig(name)
	registered := cfgErr == nil
	moduleSnapshot := s.dexus.ListModules()
	wasActive := moduleWasActive(moduleSnapshot, name)
	if cfgErr != nil && !strings.Contains(cfgErr.Error(), "not found") {
		jsonErr(w, cfgErr.Error(), http.StatusBadRequest)
		return
	}
	if !registered {
		pending, err := protectedModuleRemovalPending(s.securityDir, name)
		if err != nil {
			jsonErr(w, "inspect pending uninstall: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if pending {
			// Continue the recorded choice, never reinterpret an interrupted
			// transaction using the options on a later request.
			if err := s.preparePendingModuleUninstallForInstall(name); err != nil {
				jsonErr(w, "resume pending uninstall: "+err.Error(), http.StatusConflict)
				return
			}
			s.publishModuleUninstalled(name)
			jsonOK(w, map[string]string{"message": "uninstalled"})
			return
		}
		if deleteData {
			// A stale registry is not authority to erase retained data. Only a
			// live registration (with its lifecycle lease) or an existing durable
			// uninstall intent can authorize the destructive choice.
			jsonErr(w, "module is not registered", http.StatusNotFound)
			return
		}
	}
	registrationHash := strings.Repeat("0", sha256.Size*2)
	if registered {
		moduleInfo, ok := findModuleInfo(moduleSnapshot, name)
		if !ok {
			jsonErr(w, "uninstall failed: module registration snapshot is inconsistent", http.StatusConflict)
			return
		}
		registrationHash, err = moduleRegistrationDigest(name, moduleCfg, moduleInfo)
		if err != nil {
			jsonErr(w, "uninstall failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if deleteData && registered {
		if err := s.validateModuleDataErasure(name, moduleCfg); err != nil {
			var refusal *moduleDataErasureError
			if errors.As(err, &refusal) {
				jsonStatus(w, http.StatusConflict, map[string]any{"code": refusal.Code, "error": refusal.Message})
			} else {
				jsonErr(w, "module data cannot be verified before removal", http.StatusConflict)
			}
			return
		}
	}
	// Durable authorization/origin removal happens only after Dexus has
	// durably unregistered the alias. Until then the tombstone can be restored
	// after a crash without losing the app's storage lineage or grants.
	s.revokeFrameTokens(name)
	if s.appRegistry != nil {
		s.appRegistry.ClearFrameReady(name)
	}

	if registered {
		// A failed stop must not turn into an unregister of a process that may
		// still be executing from the install tree.
		if err := s.dexus.StopModule(name); err != nil &&
			!strings.Contains(err.Error(), "not running") &&
			!strings.Contains(err.Error(), "not found") {
			log.Printf("Uninstall of %q stopped: %v", name, err)
			jsonErr(w, "uninstall failed: "+err.Error(), http.StatusConflict)
			return
		}
	}

	// Hold the same cross-process lease used by Dexus while a module runs. The
	// current instance has just stopped its child, so a conflict here proves a
	// second engine still owns the alias on Windows, Linux or macOS.
	var removalLease io.Closer
	releaseRemovalLease := func() error {
		if removalLease == nil {
			return nil
		}
		err := removalLease.Close()
		removalLease = nil
		return err
	}
	defer func() {
		if err := releaseRemovalLease(); err != nil {
			log.Printf("Warning: could not release uninstall lease for %s: %v", name, err)
		}
	}()
	if registered {
		var err error
		removalLease, err = s.dexus.AcquireModuleRemovalLease(name)
		if err != nil {
			err = s.restoreModuleAfterFailedMutation(name, wasActive, err)
			log.Printf("Uninstall of %q stopped by another running instance: %v", name, err)
			jsonErr(w, "uninstall failed: module is running in another instance: "+err.Error(), http.StatusConflict)
			return
		}
	}
	if deleteData && registered {
		// The early preflight avoids disturbing a module with known retained
		// data. Repeat under the cross-process lease: another engine could have
		// created a Docker receipt between that read and our lease acquisition.
		if err := s.validateModuleDataErasure(name, moduleCfg); err != nil {
			if leaseErr := releaseRemovalLease(); leaseErr != nil {
				err = errors.Join(err, fmt.Errorf("release uninstall lease: %w", leaseErr))
			} else {
				err = s.restoreModuleAfterFailedMutation(name, wasActive, err)
			}
			var refusal *moduleDataErasureError
			code := "container_data_state_unknown"
			if errors.As(err, &refusal) {
				code = refusal.Code
			}
			jsonStatus(w, http.StatusConflict, map[string]any{"code": code, "error": err.Error()})
			return
		}
	}

	// Move the live tree aside before unregistering. This is the filesystem
	// half of the transaction. Cross-process ownership is enforced by the lease
	// above; the rename makes registry rollback possible on every platform.
	workDir := filepath.Join(s.installedAppsDir(), name)
	if moduleCfg != nil && moduleCfg.WorkDir != "" {
		workDir = moduleCfg.WorkDir
	}
	removal, err := stageModuleRemoval(s.installedAppsDir(), s.securityDir, name, workDir, registrationHash)
	if err != nil {
		if leaseErr := releaseRemovalLease(); leaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release uninstall lease: %w", leaseErr))
		}
		err = s.restoreModuleAfterFailedMutation(name, wasActive, err)
		log.Printf("Uninstall of %q could not stage module files: %v", name, err)
		jsonErr(w, "uninstall failed: module files are in use: "+err.Error(), http.StatusConflict)
		return
	}
	if removal == nil {
		removal, err = reserveModuleRemovalMarker(s.securityDir, name, registrationHash)
		if err != nil {
			if leaseErr := releaseRemovalLease(); leaseErr != nil {
				err = errors.Join(err, fmt.Errorf("release uninstall lease: %w", leaseErr))
			}
			err = s.restoreModuleAfterFailedMutation(name, wasActive, err)
			jsonErr(w, "uninstall failed: reserve durable removal marker: "+err.Error(), http.StatusConflict)
			return
		}
	}
	if deleteData {
		if err := removal.authorizeDataDeletion(); err != nil {
			rollbackErr := removal.rollback()
			leaseErr := releaseRemovalLease()
			cause := errors.Join(err, rollbackErr, leaseErr)
			if rollbackErr == nil && leaseErr == nil {
				cause = s.restoreModuleAfterFailedMutation(name, wasActive, cause)
			}
			jsonErr(w, "uninstall data choice could not be persisted: "+cause.Error(), http.StatusInternalServerError)
			return
		}
	}
	rollbackRemoval := true
	defer func() {
		if rollbackRemoval && removal != nil {
			if rollbackErr := removal.rollback(); rollbackErr != nil {
				log.Printf("Error: could not restore module %q after failed uninstall: %v", name, rollbackErr)
			}
		}
	}()

	if registered {
		if err := s.dexus.UnregisterModule(name); err != nil {
			currentCfg, readErr := s.dexus.GetModuleConfig(name)
			switch classifyModuleUnregisterReadback(name, registrationHash, currentCfg, readErr, s.dexus.ListModules()) {
			case moduleUnregisterCommitted:
				// Dexus may report a persistence durability warning after both
				// its durable config and in-memory registry have removed the alias.
				// Registry readback is authoritative: keep the tombstone and finish.
				log.Printf("Unregister of %q returned %v after committing; continuing durable finalization", name, err)
			case moduleUnregisterRolledBack:
				if rollbackErr := removal.rollback(); rollbackErr != nil {
					rollbackRemoval = false
					log.Printf("Error: unregister %q failed and its files could not be restored: %v", name, rollbackErr)
					jsonErr(w, errors.Join(err, rollbackErr).Error(), http.StatusInternalServerError)
					return
				}
				rollbackRemoval = false
				if leaseErr := releaseRemovalLease(); leaseErr != nil {
					err = errors.Join(err, fmt.Errorf("release uninstall lease: %w", leaseErr))
				}
				err = s.restoreModuleAfterFailedMutation(name, wasActive, err)
				jsonErr(w, err.Error(), http.StatusBadRequest)
				return
			case moduleUnregisterAmbiguous:
				// Never restore old bytes over a registration that changed while
				// UnregisterModule was persisting. The protected marker blocks this
				// alias from launch/reinstall until recovery can classify it safely.
				rollbackRemoval = false
				if leaseErr := releaseRemovalLease(); leaseErr != nil {
					err = errors.Join(err, fmt.Errorf("release uninstall lease: %w", leaseErr))
				}
				log.Printf("Unregister of %q has ambiguous readback; protected recovery material retained: %v", name, err)
				jsonErr(w, "uninstall requires recovery: registry changed or could not be read back", http.StatusInternalServerError)
				return
			}
		}
	}
	rollbackRemoval = false
	if err := s.finalizeModuleUninstallState(name); err != nil {
		log.Printf("Uninstall of %q is durably unregistered but awaits finalization: %v", name, err)
		jsonErr(w, "uninstall pending durable finalization: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := removal.commit(); err != nil {
		// Finalization is durable and idempotent. Retain the tombstone as the
		// restart/reinstall marker until a later cleanup can remove it.
		log.Printf("Warning: could not remove finalized module tombstone for %s: %v", name, err)
	}
	s.publishModuleUninstalled(name)
	log.Printf("Uninstalled module %q", name)
	jsonOK(w, map[string]string{"message": "uninstalled"})
}

func moduleWasActive(modules []dexussrv.ModuleInfo, name string) bool {
	for _, module := range modules {
		if module.Name == name && (module.Status == "running" || module.Status == "starting") {
			return true
		}
	}
	return false
}

type moduleUnregisterReadback uint8

const (
	moduleUnregisterAmbiguous moduleUnregisterReadback = iota
	moduleUnregisterRolledBack
	moduleUnregisterCommitted
)

func classifyModuleUnregisterReadback(name, beforeHash string, current *dexussrv.ModuleConfig, currentErr error, modules []dexussrv.ModuleInfo) moduleUnregisterReadback {
	if currentErr == nil && current != nil {
		module, ok := findModuleInfo(modules, name)
		currentHash, digestErr := moduleRegistrationDigest(name, current, module)
		if ok && digestErr == nil && subtle.ConstantTimeCompare([]byte(beforeHash), []byte(currentHash)) == 1 {
			return moduleUnregisterRolledBack
		}
		return moduleUnregisterAmbiguous
	}
	if currentErr == nil || !strings.Contains(strings.ToLower(currentErr.Error()), "not found") {
		return moduleUnregisterAmbiguous
	}
	for _, module := range modules {
		if module.Name == name {
			return moduleUnregisterAmbiguous
		}
	}
	return moduleUnregisterCommitted
}

func (s *Server) restoreModuleAfterFailedMutation(name string, wasActive bool, cause error) error {
	if !wasActive {
		return cause
	}
	if err := s.dexus.StartModule(name); err != nil {
		return errors.Join(cause, fmt.Errorf("restore previously running module: %w", err))
	}
	log.Printf("Restored module %q after rejected package mutation", name)
	return cause
}

func (s *Server) finalizeModuleUninstallState(name string) error {
	if err := s.releaseModuleRuntimeLeases(name); err != nil {
		return err
	}
	// Stop public distribution first. Every later step is idempotent, and the
	// durable tombstone remains until all of them have succeeded.
	if err := s.store.SetShared(name, false); err != nil {
		return fmt.Errorf("disable archived package sharing: %w", err)
	}
	s.cfgMu.Lock()
	delete(s.cfg.SharedApps, name)
	if err := s.cfg.Save(); err != nil {
		s.cfgMu.Unlock()
		return fmt.Errorf("persist sharing removal: %w", err)
	}
	s.cfgMu.Unlock()

	if s.appBus != nil {
		rotation, err := s.appBus.PrepareAppIdentityRotation(name)
		if err != nil {
			return fmt.Errorf("persist app-bus identity rotation: %w", err)
		}
		rotation.Commit()
	}
	if s.moduleLineages != nil {
		if _, err := s.moduleLineages.rotateForUninstall(name); err != nil {
			return fmt.Errorf("persist isolated origin rotation: %w", err)
		}
	}
	s.revokeLaunchVerificationPass(name)
	if s.standaloneApprovals != nil {
		if _, err := s.standaloneApprovals.prepareRemove(name); err != nil {
			return fmt.Errorf("persist standalone approval removal: %w", err)
		}
	}
	if err := s.retirePortableRuntimeMigrationState(name); err != nil {
		return fmt.Errorf("retire legacy compatibility state: %w", err)
	}
	if s.groups != nil {
		if err := s.groups.RemoveModule(name); err != nil {
			return fmt.Errorf("remove module presentation: %w", err)
		}
	}
	if s.cron != nil {
		if err := s.cron.RemoveOwner(name); err != nil {
			return fmt.Errorf("remove module schedules: %w", err)
		}
	}
	if err := s.retireApplicationAgents(name); err != nil {
		return fmt.Errorf("stop the agents of the module: %w", err)
	}
	if err := s.forgetFrameWindows(name); err != nil {
		return fmt.Errorf("remove module window policy: %w", err)
	}

	s.revokeFrameTokens(name)
	s.mu.Lock()
	delete(s.prevState, name)
	s.mu.Unlock()
	if s.appRegistry != nil {
		s.appRegistry.Remove(name)
		s.bus.Publish("bus_registry_changed", map[string]interface{}{"name": name, "removed": true, "revision": s.appRegistry.Revision()})
	}
	s.forgetModuleType(name)
	s.moduleDates.forget(name)
	s.invalidateProductsCache()
	s.notifyMCPListChanged()
	return s.finalizeModuleDataDeletion(name)
}

func (s *Server) publishModuleUninstalled(name string) {
	s.bus.Publish("module_uninstalled", map[string]interface{}{"name": name})
	s.bus.Publish("sharing_changed", map[string]interface{}{"name": name, "shared": false})
}

type moduleRemoval struct {
	liveDir    string
	stagedDir  string
	markerPath string
}

var removeModulePath = os.RemoveAll

const (
	moduleRemovalMarkerVersion  = 1
	maxModuleRemovalMarkerBytes = 16 << 10
)

type moduleRemovalMarker struct {
	Version          int    `json:"version"`
	Alias            string `json:"alias"`
	PayloadName      string `json:"payload_name,omitempty"`
	LiveRelativePath string `json:"live_relative_path,omitempty"`
	RegistrationHash string `json:"registration_sha256"`
	DeleteData       bool   `json:"delete_data,omitempty"`
}

type moduleRegistrationAuthority struct {
	Alias      string                  `json:"alias"`
	Config     *dexussrv.ModuleConfig  `json:"config"`
	ModuleArgs []string                `json:"module_args"`
	Console    *consolekit.Declaration `json:"console,omitempty"`
}

func moduleRegistrationDigest(alias string, cfg *dexussrv.ModuleConfig, module dexussrv.ModuleInfo) (string, error) {
	if cfg == nil || module.Name != alias {
		return "", fmt.Errorf("module %q registration snapshot is incomplete", alias)
	}
	encoded, err := json.Marshal(moduleRegistrationAuthority{
		Alias: alias, Config: cfg, ModuleArgs: append([]string(nil), module.Args...), Console: module.Console,
	})
	if err != nil {
		return "", fmt.Errorf("encode module registration authority: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func findModuleInfo(modules []dexussrv.ModuleInfo, alias string) (dexussrv.ModuleInfo, bool) {
	for _, module := range modules {
		if module.Name == alias {
			return module, true
		}
	}
	return dexussrv.ModuleInfo{}, false
}

func validModuleAlias(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// stageModuleRemoval returns nil for source modules outside the managed install
// root and for already-absent trees. A managed tree is atomically renamed to a
// private tombstone so its registry entry can be removed transactionally.
func stageModuleRemoval(installRoot, securityDir, alias, workDir string, registrationHashes ...string) (*moduleRemoval, error) {
	if !validModuleAlias(alias) {
		return nil, fmt.Errorf("invalid module alias %q", alias)
	}
	registrationHash := strings.Repeat("0", sha256.Size*2)
	if len(registrationHashes) > 0 {
		registrationHash = registrationHashes[0]
	}
	root, err := filepath.Abs(installRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve install root: %w", err)
	}
	live, err := filepath.Abs(packageRemovalRoot(root, alias, workDir))
	if err != nil {
		return nil, fmt.Errorf("resolve module directory: %w", err)
	}
	rel, err := filepath.Rel(root, live)
	if err != nil || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil
	}
	if _, err := os.Lstat(live); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect module directory: %w", err)
	}
	staged, err := os.MkdirTemp(root, "."+alias+".uninstall-payload-")
	if err != nil {
		return nil, fmt.Errorf("reserve uninstall directory: %w", err)
	}
	if err := os.Remove(staged); err != nil {
		return nil, fmt.Errorf("prepare uninstall directory: %w", err)
	}
	markerPath, err := writeModuleRemovalMarker(securityDir, moduleRemovalMarker{
		Version: moduleRemovalMarkerVersion, Alias: alias, PayloadName: filepath.Base(staged),
		LiveRelativePath: filepath.Clean(rel), RegistrationHash: registrationHash,
	})
	if err != nil {
		return nil, err
	}
	if err := renameModulePath(live, staged); err != nil {
		// A durability barrier can fail after the namespace rename committed.
		// Delete the protected marker only when the old tree is still present
		// and the tombstone is absent; every other state needs restart recovery.
		oldExists, oldErr := moduleRemovalPathExists(live)
		newExists, newErr := moduleRemovalPathExists(staged)
		var cleanupErr error
		if oldErr == nil && newErr == nil && oldExists && !newExists {
			cleanupErr = removeModulePath(markerPath)
		}
		return nil, errors.Join(fmt.Errorf("stage module directory durably: %w", err), oldErr, newErr, cleanupErr)
	}
	return &moduleRemoval{liveDir: live, stagedDir: staged, markerPath: markerPath}, nil
}

// reserveModuleRemovalMarker creates the durable transaction marker used for
// source modules and already-absent managed trees. The marker lives in the
// protected security root, never in the share-writable installed-apps tree.
func reserveModuleRemovalMarker(securityDir, alias string, registrationHashes ...string) (*moduleRemoval, error) {
	if !validModuleAlias(alias) {
		return nil, fmt.Errorf("invalid module alias %q", alias)
	}
	registrationHash := strings.Repeat("0", sha256.Size*2)
	if len(registrationHashes) > 0 {
		registrationHash = registrationHashes[0]
	}
	markerPath, err := writeModuleRemovalMarker(securityDir, moduleRemovalMarker{
		Version: moduleRemovalMarkerVersion, Alias: alias, RegistrationHash: registrationHash,
	})
	if err != nil {
		return nil, err
	}
	return &moduleRemoval{markerPath: markerPath}, nil
}

func moduleRemovalMarkerDir(securityDir string) string {
	return filepath.Join(securityDir, "module-uninstall-markers")
}

func moduleRemovalMarkerPath(securityDir, alias string) string {
	return filepath.Join(moduleRemovalMarkerDir(securityDir), alias+".protected.json")
}

func protectedModuleRemovalPending(securityDir, alias string) (bool, error) {
	if strings.TrimSpace(securityDir) == "" || !validModuleAlias(alias) {
		return false, nil
	}
	_, err := os.Lstat(moduleRemovalMarkerPath(securityDir, alias))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func writeModuleRemovalMarker(securityDir string, marker moduleRemovalMarker) (string, error) {
	if strings.TrimSpace(securityDir) == "" {
		return "", errors.New("protected security directory is required for uninstall marker")
	}
	if marker.Version != moduleRemovalMarkerVersion || !validModuleAlias(marker.Alias) || !validModuleRegistrationHash(marker.RegistrationHash) {
		return "", errors.New("invalid uninstall marker")
	}
	if marker.PayloadName != "" {
		if !validModuleRemovalPayloadName(marker.Alias, marker.PayloadName) {
			return "", errors.New("invalid uninstall payload name")
		}
		if !validModuleRemovalRelativePath(marker.LiveRelativePath) {
			return "", errors.New("invalid uninstall live path")
		}
	} else if marker.LiveRelativePath != "" {
		return "", errors.New("marker-only uninstall cannot bind a live path")
	}
	path := moduleRemovalMarkerPath(securityDir, marker.Alias)
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("pending uninstall marker already exists for %q", marker.Alias)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect pending uninstall marker: %w", err)
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return "", err
	}
	if err := securematerial.WriteRecord(path, data, maxModuleRemovalMarkerBytes); err != nil {
		return "", fmt.Errorf("persist protected uninstall marker: %w", err)
	}
	return path, nil
}

func moduleRemovalPathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

var renameModulePath = atomicfs.Rename

func (r *moduleRemoval) rollback() error {
	if r == nil {
		return nil
	}
	if r.stagedDir != "" {
		if err := renameModulePath(r.stagedDir, r.liveDir); err != nil {
			return err
		}
		r.stagedDir = ""
	}
	if r.markerPath != "" {
		if err := removeModulePath(r.markerPath); err != nil {
			return err
		}
		r.markerPath = ""
	}
	return nil
}

func (r *moduleRemoval) commit() error {
	if r == nil {
		return nil
	}
	if r.stagedDir != "" {
		if err := removeModulePath(r.stagedDir); err != nil {
			return err
		}
		r.stagedDir = ""
	}
	if r.markerPath != "" {
		if err := removeModulePath(r.markerPath); err != nil {
			return err
		}
		r.markerPath = ""
	}
	return nil
}

var (
	errStagedModuleRemovalRecovery     = errors.New("staged module removal needs recovery")
	errStagedModuleRemovalFinalization = errors.New("staged module removal needs finalization")
)

type stagedModuleRemovalEntry struct {
	alias            string
	payloadPath      string
	markerPath       string
	livePath         string
	registrationHash string
	deleteData       bool
}

// listStagedModuleRemovals enumerates only authenticated protected markers.
// A directory name planted in the portable/share-writable install root has no
// authority to restore bytes, finalize state, block startup, or block install.
func listStagedModuleRemovals(installRoot, securityDir string) ([]stagedModuleRemovalEntry, error) {
	markerDir := moduleRemovalMarkerDir(securityDir)
	entries, err := os.ReadDir(markerDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read protected uninstall markers: %w", err)
	}
	var tombstones []stagedModuleRemovalEntry
	var markerErrs []error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".protected.json") {
			continue
		}
		alias := strings.TrimSuffix(entry.Name(), ".protected.json")
		if !validModuleAlias(alias) {
			markerErrs = append(markerErrs, fmt.Errorf("invalid protected uninstall marker name %q", entry.Name()))
			continue
		}
		removal, err := readStagedModuleRemoval(installRoot, securityDir, alias)
		if err != nil {
			markerErrs = append(markerErrs, err)
			continue
		}
		tombstones = append(tombstones, removal)
	}
	return tombstones, errors.Join(markerErrs...)
}

// Read only this alias: an unrelated corrupt marker must not prevent a valid
// transaction from completing (or make its data-deletion choice ambiguous).
func readStagedModuleRemoval(installRoot, securityDir, alias string) (stagedModuleRemovalEntry, error) {
	var result stagedModuleRemovalEntry
	if !validModuleAlias(alias) {
		return result, errors.New("invalid module alias")
	}
	markerPath := moduleRemovalMarkerPath(securityDir, alias)
	info, err := os.Lstat(markerPath)
	if err != nil {
		return result, fmt.Errorf("inspect protected uninstall marker %q: %w", alias, err)
	}
	if !isSafeModuleRemovalMarker(info) {
		return result, fmt.Errorf("protected uninstall marker %q is not a regular non-reparse file", alias)
	}
	data, err := securematerial.ReadRecord(markerPath, maxModuleRemovalMarkerBytes)
	if err != nil {
		return result, fmt.Errorf("read protected uninstall marker %q: %w", alias, err)
	}
	var marker moduleRemovalMarker
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&marker); err != nil {
		return result, fmt.Errorf("decode protected uninstall marker %q: %w", alias, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return result, fmt.Errorf("protected uninstall marker %q must contain one JSON object", alias)
	}
	validPayload := marker.PayloadName == "" && marker.LiveRelativePath == ""
	if marker.PayloadName != "" {
		validPayload = validModuleRemovalPayloadName(alias, marker.PayloadName) && validModuleRemovalRelativePath(marker.LiveRelativePath)
	}
	if marker.Version != moduleRemovalMarkerVersion || marker.Alias != alias || !validPayload || !validModuleRegistrationHash(marker.RegistrationHash) {
		return result, fmt.Errorf("protected uninstall marker %q is invalid", alias)
	}
	payload := ""
	if marker.PayloadName != "" {
		payload = filepath.Join(installRoot, marker.PayloadName)
	}
	return stagedModuleRemovalEntry{alias: alias, payloadPath: payload, markerPath: markerPath,
		livePath: filepath.Join(installRoot, marker.LiveRelativePath), registrationHash: marker.RegistrationHash, deleteData: marker.DeleteData}, nil
}

func registeredModuleRemovals(modules []dexussrv.ModuleInfo) map[string]dexussrv.ModuleInfo {
	registered := make(map[string]dexussrv.ModuleInfo, len(modules))
	for _, module := range modules {
		registered[module.Name] = module
	}
	return registered
}

// reconcileStagedModuleRemovals runs before the app registry is scanned. A
// registered alias proves UnregisterModule did not commit: marker-only entries
// are aborted and a single payload tombstone is restored. Ambiguous material is
// retained and reported per alias, but never prevents the rest of Multidex from
// starting (the affected app remains fail-closed).
type moduleRegistrationDigestLookup func(string, dexussrv.ModuleInfo) (string, error)

func reconcileStagedModuleRemovals(installRoot, securityDir string, modules []dexussrv.ModuleInfo, registrationDigests ...moduleRegistrationDigestLookup) error {
	entries, listErr := listStagedModuleRemovals(installRoot, securityDir)
	registered := registeredModuleRemovals(modules)
	cleanupErrs := []error{listErr}
	registrationDigest := moduleRegistrationDigestLookup(func(string, dexussrv.ModuleInfo) (string, error) {
		return strings.Repeat("0", sha256.Size*2), nil
	})
	if len(registrationDigests) > 0 {
		registrationDigest = registrationDigests[0]
	}
	for _, entry := range entries {
		module, exists := registered[entry.alias]
		if !exists {
			continue
		}
		if err := reconcileRegisteredModuleRemoval(installRoot, module, entry, registrationDigest); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	return errors.Join(cleanupErrs...)
}

func reconcileRegisteredModuleRemoval(installRoot string, module dexussrv.ModuleInfo, entry stagedModuleRemovalEntry, registrationDigest moduleRegistrationDigestLookup) error {
	alias := entry.alias
	if registrationDigest == nil {
		return fmt.Errorf("%w for %q: registration digest lookup is unavailable", errStagedModuleRemovalRecovery, alias)
	}
	currentHash, err := registrationDigest(alias, module)
	if err != nil || subtle.ConstantTimeCompare([]byte(currentHash), []byte(entry.registrationHash)) != 1 {
		if err == nil {
			err = errors.New("current registration differs from protected uninstall marker")
		}
		return fmt.Errorf("%w for %q: %v", errStagedModuleRemovalRecovery, alias, err)
	}
	if entry.payloadPath == "" {
		if err := removeModulePath(entry.markerPath); err != nil {
			return fmt.Errorf("abort protected uninstall marker for %q: %w", alias, err)
		}
		return nil
	}
	live := strings.TrimSpace(module.WorkDir)
	if live == "" {
		live = filepath.Join(installRoot, alias)
	}
	// Markers of earlier versions name the launch folder, not the package root.
	if !securematerial.PathsEqual(live, entry.livePath) {
		live = packageRemovalRoot(installRoot, alias, live)
	}
	managed, live, err := managedModuleRemovalPath(installRoot, live)
	if err != nil || !managed {
		if err == nil {
			err = errors.New("registered module workdir is outside the managed install root")
		}
		return fmt.Errorf("%w for %q: %v", errStagedModuleRemovalRecovery, alias, err)
	}
	if !securematerial.PathsEqual(live, entry.livePath) {
		return fmt.Errorf("%w for %q: registry workdir no longer matches protected uninstall marker", errStagedModuleRemovalRecovery, alias)
	}
	_, liveErr := os.Lstat(live)
	_, payloadErr := os.Lstat(entry.payloadPath)
	switch {
	case liveErr == nil && errors.Is(payloadErr, os.ErrNotExist):
		// Marker write committed but rename did not, or rollback restored the
		// payload and only protected-marker cleanup failed.
		return removeModulePath(entry.markerPath)
	case liveErr == nil && payloadErr == nil:
		return fmt.Errorf("%w for %q: live tree and authenticated payload tombstone both exist", errStagedModuleRemovalRecovery, alias)
	case errors.Is(liveErr, os.ErrNotExist) && payloadErr == nil:
		if err := renameModulePath(entry.payloadPath, live); err != nil {
			return fmt.Errorf("%w for %q: restore staged tree: %v", errStagedModuleRemovalRecovery, alias, err)
		}
		if err := removeModulePath(entry.markerPath); err != nil {
			return fmt.Errorf("clear restored uninstall marker for %q: %w", alias, err)
		}
		return nil
	case errors.Is(liveErr, os.ErrNotExist) && errors.Is(payloadErr, os.ErrNotExist):
		return fmt.Errorf("%w for %q: live tree and authenticated payload are both absent", errStagedModuleRemovalRecovery, alias)
	case liveErr != nil && !errors.Is(liveErr, os.ErrNotExist):
		return fmt.Errorf("%w for %q: inspect live tree: %v", errStagedModuleRemovalRecovery, alias, liveErr)
	default:
		return fmt.Errorf("%w for %q: inspect payload tombstone: %v", errStagedModuleRemovalRecovery, alias, payloadErr)
	}
}

// finalizeStagedModuleRemovals runs after protected security stores are open
// but before routes/listeners are exposed. An unregistered alias proves the
// registry commit completed, so all durable security, sharing and presentation
// state is finalized idempotently before its tombstone is deleted.
func finalizeStagedModuleRemovals(installRoot, securityDir string, modules []dexussrv.ModuleInfo, finalize func(string) error) error {
	entries, listErr := listStagedModuleRemovals(installRoot, securityDir)
	registered := registeredModuleRemovals(modules)
	var errs []error
	for _, entry := range entries {
		alias := entry.alias
		if _, exists := registered[alias]; exists {
			continue
		}
		if finalize == nil {
			errs = append(errs, fmt.Errorf("%w for %q: finalizer is unavailable", errStagedModuleRemovalFinalization, alias))
			continue
		}
		if err := finalize(alias); err != nil {
			errs = append(errs, fmt.Errorf("%w for %q: %v", errStagedModuleRemovalFinalization, alias, err))
			continue
		}
		if err := cleanupStagedModuleRemoval(entry); err != nil {
			errs = append(errs, fmt.Errorf("cleanup finalized uninstall for %q: %w", alias, err))
		}
	}
	if listErr != nil {
		errs = append(errs, fmt.Errorf("%w: read protected uninstall markers: %v", errStagedModuleRemovalFinalization, listErr))
	}
	return errors.Join(errs...)
}

// preparePendingModuleUninstallForInstall is the reinstall admission gate.
// Cleanup failure blocks new staging, ensuring a new live tree is never placed
// beside an old payload tombstone for the same alias.
func (s *Server) preparePendingModuleUninstallForInstall(alias string) error {
	_, err := s.preparePendingModuleUninstallForInstallOutcome(alias)
	return err
}

func (s *Server) preparePendingModuleUninstallForInstallOutcome(alias string) (mayHaveMutated bool, err error) {
	entry, err := readStagedModuleRemoval(s.installedAppsDir(), s.securityDir, alias)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil && inference.Forgettable(err) {
		log.Printf("Warning: the uninstall marker of %q cannot be read; the uninstall is finished without it and the data stays: %v", alias, err)
		entry, err = renewModuleRemovalMarker(s.installedAppsDir(), s.securityDir, alias)
	}
	if err != nil {
		return false, fmt.Errorf("inspect pending uninstall for %q: %w", alias, err)
	}
	pending := []stagedModuleRemovalEntry{entry}
	var modules []dexussrv.ModuleInfo
	if s.dexus != nil {
		modules = s.dexus.ListModules()
	}
	registered := registeredModuleRemovals(modules)
	if module, exists := registered[alias]; exists {
		for _, entry := range pending {
			if err := reconcileRegisteredModuleRemoval(s.installedAppsDir(), module, entry, func(alias string, module dexussrv.ModuleInfo) (string, error) {
				current, err := s.dexus.GetModuleConfig(alias)
				if err != nil {
					return "", err
				}
				return moduleRegistrationDigest(alias, current, module)
			}); err != nil {
				return true, fmt.Errorf("resolve pending uninstall before install: %w", err)
			}
		}
		return true, nil
	}
	if err := s.finalizeModuleUninstallState(alias); err != nil {
		return true, fmt.Errorf("finalize pending uninstall before install: %w", err)
	}
	var cleanupErrs []error
	for _, entry := range pending {
		if err := cleanupStagedModuleRemoval(entry); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	if err := errors.Join(cleanupErrs...); err != nil {
		return true, fmt.Errorf("pending uninstall cleanup blocks install of %q: %w", alias, err)
	}
	return true, nil
}

// renewModuleRemovalMarker replaces a marker nobody can read any more: a
// reinstall must stay the way out of an unfinished uninstall.
func renewModuleRemovalMarker(installRoot, securityDir, alias string) (stagedModuleRemovalEntry, error) {
	if _, err := securematerial.MoveAside(moduleRemovalMarkerPath(securityDir, alias)); err != nil {
		return stagedModuleRemovalEntry{}, err
	}
	if _, err := reserveModuleRemovalMarker(securityDir, alias); err != nil {
		return stagedModuleRemovalEntry{}, err
	}
	return readStagedModuleRemoval(installRoot, securityDir, alias)
}

func cleanupStagedModuleRemoval(entry stagedModuleRemovalEntry) error {
	if entry.payloadPath != "" {
		if err := removeModulePath(entry.payloadPath); err != nil {
			return fmt.Errorf("remove payload tombstone: %w", err)
		}
	}
	if err := removeModulePath(entry.markerPath); err != nil {
		return fmt.Errorf("remove protected uninstall marker: %w", err)
	}
	return nil
}

// packageRemovalRoot: a signed launch may run from a subfolder of its package.
func packageRemovalRoot(installRoot, alias, workDir string) string {
	packageRoot := filepath.Join(installRoot, alias)
	if inside, _, err := managedModuleRemovalPath(packageRoot, workDir); err == nil && inside {
		return packageRoot
	}
	return workDir
}

func managedModuleRemovalPath(installRoot, workDir string) (bool, string, error) {
	root, err := filepath.Abs(installRoot)
	if err != nil {
		return false, "", fmt.Errorf("resolve install root: %w", err)
	}
	live, err := filepath.Abs(workDir)
	if err != nil {
		return false, "", fmt.Errorf("resolve module directory: %w", err)
	}
	rel, err := filepath.Rel(root, live)
	if err != nil {
		return false, "", err
	}
	managed := rel != "." && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	return managed, live, nil
}

func validModuleRemovalPayloadName(alias, name string) bool {
	prefix := "." + alias + ".uninstall-payload-"
	return filepath.Base(name) == name && strings.HasPrefix(name, prefix) && len(name) > len(prefix)
}

func validModuleRemovalRelativePath(path string) bool {
	clean := filepath.Clean(path)
	return path != "" && clean == path && clean != "." && !filepath.IsAbs(clean) &&
		clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func validModuleRegistrationHash(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// ── Module Config ───────────────────────────────────────────────────────────

func (s *Server) handleGetModuleConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	cfg, err := s.dexus.GetModuleConfig(name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	moduleType := s.moduleType(name)
	payload["type"] = moduleType
	payload["group_id"] = s.groups.Resolve(name, moduleType)
	payload["groups"] = s.moduleGroupViews()
	jsonOK(w, payload)
}

func (s *Server) handlePutModuleConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// GET enriches the Dexus config with read-only library metadata. Accept
	// those exact fields on PUT so the response can safely be round-tripped,
	// while DisallowUnknownFields still rejects future/attacker-controlled
	// configuration knobs that the compiled backend does not understand.
	var payload struct {
		dexussrv.ModuleConfig
		Type    string          `json:"type"`
		GroupID string          `json:"group_id"`
		Groups  json.RawMessage `json:"groups"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	body := payload.ModuleConfig
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		jsonErr(w, "module config must contain one JSON object", http.StatusBadRequest)
		return
	}
	_, release, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer release()
	managed := false
	managedVersion := ""
	if s.moduleLineages != nil {
		if receipt, ok := s.moduleLineages.entry(name); ok && !receipt.Tombstoned {
			managed = true
			managedVersion = receipt.Version
			expectedDir := receipt.WorkDir
			if receipt.LaunchWorkDir != "" {
				expectedDir = receipt.LaunchWorkDir
			}
			if filepath.Clean(body.WorkDir) != filepath.Clean(expectedDir) || body.Command != receipt.Command {
				jsonErr(w, "managed module command and workdir are fixed by its signed activation receipt", http.StatusForbidden)
				return
			}
		}
	}
	previous, err := s.captureModuleRuntime(name)
	if err != nil || previous == nil {
		if err == nil {
			err = fmt.Errorf("module %q not found", name)
		}
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	if managed {
		// These package-owned fields may come from a settings form opened
		// before an update. Saving arguments/environment must not roll them back.
		body.Version = managedVersion
		body.Frontend = previous.config.Frontend
		body.CommandArgs = append([]string(nil), previous.config.CommandArgs...)
		body.RuntimePolicy = previous.config.RuntimePolicy
	}
	if !managed && s.standaloneApprovals == nil {
		jsonErr(w, "protected standalone approval store is unavailable", http.StatusInternalServerError)
		return
	}
	body.Args = s.persistentModuleArgs(name, body.Args)
	if err := s.consumePortableRuntimeMigrationState(name); err != nil {
		jsonErr(w, "clear pending legacy configuration state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.dexus.SetModuleConfig(name, body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !managed {
		updated, captureErr := s.captureModuleRuntime(name)
		if captureErr == nil && updated == nil {
			captureErr = fmt.Errorf("updated standalone module disappeared")
		}
		if captureErr == nil {
			captureErr = s.standaloneApprovals.approve(name, updated)
		}
		if captureErr != nil {
			restoreErr := s.restoreModuleRuntime(name, previous)
			jsonErr(w, errors.Join(fmt.Errorf("persist standalone approval: %w", captureErr), restoreErr).Error(), http.StatusInternalServerError)
			return
		}
	}
	jsonOK(w, map[string]string{"message": "config updated"})
}
