// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/securematerial"
)

type pulledSourceReceipt struct {
	Schema      string `json:"schema"`
	SHA256      string `json:"sha256"`
	AuthorKey   string `json:"author_key"`
	Fingerprint string `json:"fingerprint"`
	App         string `json:"app"`
	Version     string `json:"version"`
}

func (s *Server) pulledSourceReceiptPath(sha256Hex string) (string, error) {
	digest := strings.ToLower(strings.TrimSpace(sha256Hex))
	if s == nil || s.securityDir == "" || len(digest) != 64 {
		return "", errors.New("invalid pulled source digest")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", errors.New("invalid pulled source digest")
	}
	return filepath.Join(s.securityDir, "pulled-sources", digest+".json"), nil
}

func (s *Server) recordPulledSourceReceipt(sha256Hex, authorKey, fingerprint, app, version string) error {
	path, err := s.pulledSourceReceiptPath(sha256Hex)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(pulledSourceReceipt{
		Schema:      "mdx-pulled-source/1",
		SHA256:      strings.ToLower(strings.TrimSpace(sha256Hex)),
		AuthorKey:   authorKey,
		Fingerprint: fingerprint,
		App:         app,
		Version:     version,
	})
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, 64<<10)
}

func (s *Server) hasPulledSourceReceipt(sha256Hex, authorKey, fingerprint string) bool {
	path, err := s.pulledSourceReceiptPath(sha256Hex)
	if err != nil {
		return false
	}
	raw, err := securematerial.ReadBounded(path, 64<<10)
	if err != nil {
		return false
	}
	var receipt pulledSourceReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return false
	}
	return receipt.Schema == "mdx-pulled-source/1" &&
		receipt.SHA256 == strings.ToLower(strings.TrimSpace(sha256Hex)) &&
		receipt.AuthorKey != "" && receipt.AuthorKey == authorKey &&
		receipt.Fingerprint != "" && receipt.Fingerprint == fingerprint
}

var errArchivedEditTargetNotFound = errors.New("archived edit target not found")

func (s *Server) prepareConversationEditTarget(ctx context.Context, sessionID string, request conversationEditTargetRequest) (agent.SessionPreparation, error) {
	if s == nil || s.securityDir == "" {
		return agent.SessionPreparation{}, &agent.Error{Code: "storage", Detail: "application artifact storage is not configured"}
	}
	workspace, err := appbuild.OpenContext(ctx, filepath.Join(s.securityDir, "app-builds"))
	if err != nil {
		return agent.SessionPreparation{}, &agent.Error{Code: "storage", Detail: err.Error()}
	}
	snapshot, binding, displayName, err := s.captureArchivedAgentSource(ctx, request.App, request.Version, request.Channel)
	if err != nil {
		return agent.SessionPreparation{}, classifyEditTargetError(err)
	}
	defer os.Remove(snapshot.Path)
	ref := "edit-" + strings.TrimPrefix(sessionID, "chat-")
	artifact, err := workspace.Import(ctx, appbuild.SourceInput{
		Ref: ref, Owner: sessionID, Binding: binding, DexPath: snapshot.Path,
		SHA256: snapshot.SHA256, Signature: snapshot.Signature,
	})
	if err != nil {
		return agent.SessionPreparation{}, &agent.Error{Code: "storage", Detail: err.Error()}
	}
	baseVersion := binding.BaseVersion
	if baseVersion == "" {
		baseVersion = artifact.Manifest.Version
	}
	target := &agent.EditTarget{
		App: request.App, DisplayName: displayName, SourceRef: artifact.Ref,
		BaseVersion: baseVersion, ArchiveSHA256: artifact.PackageSHA256,
		ActiveRevision: binding.ActiveRevision, ArchiveOnly: binding.MustNotExist,
	}
	return agent.SessionPreparation{EditTarget: target, Rollback: func() error {
		return workspace.Discard(context.Background(), sessionID, artifact.Ref)
	}}, nil
}

func (s *Server) captureArchivedAgentSource(ctx context.Context, app, version string, channels ...string) (snapshot installer.InstalledPackageSnapshot, binding appbuild.Binding, displayName string, err error) {
	if err = RequireStorageDir(s.multistorAppsDir()); err != nil {
		return
	}
	_, releaseOperation, err := s.moduleOps.acquire(ctx, app)
	if err != nil {
		return snapshot, binding, displayName, err
	}
	installed := true
	manifest, err := s.readInstalledManifest(app)
	if err != nil {
		if !os.IsNotExist(err) {
			releaseOperation()
			return snapshot, binding, displayName, ClassifyStorageError(s.multistorAppsDir(), err)
		}
		installed = false
	}
	var lineage moduleLineage
	revision := ""
	if installed {
		if manifest.Name != app {
			releaseOperation()
			return snapshot, binding, displayName, errors.New("installed manifest does not match the requested app")
		}
		var valid bool
		lineage, valid, err = s.validatedModuleActivationReceipt(app)
		if err != nil || !valid || lineage.Alias != app || lineage.Version != manifest.Version || lineage.AuthorKey == "" || lineage.Publisher == "" {
			releaseOperation()
			if err != nil {
				return snapshot, binding, displayName, ClassifyStorageError(s.multistorAppsDir(), err)
			}
			return snapshot, binding, displayName, errors.New("installed app has no matching protected publisher/version receipt")
		}
		revision, err = TreeRevision(filepath.Join(s.installedAppsDir(), app))
		if err != nil {
			releaseOperation()
			return snapshot, binding, displayName, ClassifyStorageError(s.multistorAppsDir(), err)
		}
	}
	releases, err := s.store.ListReleases(app, false, "", channels...)
	if err != nil {
		releaseOperation()
		return snapshot, binding, displayName, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	found := false
	for _, candidate := range releases {
		if candidate.Version == version {
			found = true
			break
		}
	}
	if !found {
		releaseOperation()
		if !installed {
			return snapshot, binding, displayName, errors.New("edit target app is not installed")
		}
		return snapshot, binding, displayName, fmt.Errorf("%w: release %s v%s", errArchivedEditTargetNotFound, app, version)
	}
	trustedDigest := ""
	if installed && version == lineage.Version {
		trustedDigest = lineage.PackageDigest
	}
	dexPath, release, cleanup, err := s.copyArchivedReleaseWithReceiptDigest(app, version, trustedDigest, channels...)
	releaseOperation()
	if err != nil {
		return snapshot, binding, displayName, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	if err = ctx.Err(); err != nil {
		return
	}
	releaseDigest := strings.ToLower(release.Sha256)
	digest, err := hex.DecodeString(releaseDigest)
	if err != nil || len(digest) != 32 {
		return snapshot, binding, displayName, errors.New("archived release checksum is invalid")
	}
	var signature installer.SigResult
	if installed {
		signature, err = s.enforcePackagePolicy(dexPath)
		if err != nil {
			return snapshot, binding, displayName, ClassifyStorageError(dexPath, err)
		}
		if signature.Fingerprint != lineage.Publisher || signature.AuthorKey != lineage.AuthorKey {
			return snapshot, binding, displayName, errors.New("archived package publisher does not match the installed app lineage")
		}
	} else {
		signature, err = verifyRequiredPackageSignature(dexPath)
		if err != nil {
			return snapshot, binding, displayName, ClassifyStorageError(dexPath, err)
		}
		if _, policyErr := s.enforcePackagePolicy(dexPath); policyErr != nil && !s.hasPulledSourceReceipt(releaseDigest, signature.AuthorKey, signature.Fingerprint) {
			return snapshot, binding, displayName, ClassifyStorageError(dexPath, policyErr)
		}
	}
	var archivedManifest *installer.Manifest
	if installed {
		archivedManifest, err = installer.ReadManifestFromDex(dexPath)
	} else {
		archivedManifest, err = installer.VerifyPackageContract(ctx, dexPath)
	}
	if err != nil {
		return snapshot, binding, displayName, ClassifyStorageError(dexPath, err)
	}
	if !installed && (archivedManifest.FormatVersion != qdex.Version2 || archivedManifest.Package == nil || archivedManifest.Package.Source.Policy != "include" || len(archivedManifest.Package.Source.Artifacts) == 0) {
		return snapshot, binding, displayName, errors.New("uninstalled archived package does not include editable QBOX2 sources")
	}
	if archivedManifest.Name != app || archivedManifest.Version != version {
		return snapshot, binding, displayName, errors.New("archived manifest does not match the requested app version")
	}
	if archivedManifest.DisplayName == "" || len(archivedManifest.DisplayName) > 512 || strings.TrimSpace(archivedManifest.DisplayName) != archivedManifest.DisplayName {
		return snapshot, binding, displayName, errors.New("archived manifest has no valid display name")
	}
	if err = appbuild.ValidateManifest(*archivedManifest); err != nil {
		return snapshot, binding, displayName, err
	}
	snapshot = installer.InstalledPackageSnapshot{Path: dexPath, SHA256: releaseDigest, Signature: signature}
	if installed {
		binding = appbuild.Binding{App: app, BaseVersion: version, ActiveRevision: revision}
	} else {
		binding = appbuild.Binding{App: app, MustNotExist: true}
	}
	displayName = archivedManifest.DisplayName
	return
}

func classifyEditTargetError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &agent.Error{Code: "conflict", Detail: err.Error()}
	}
	if errors.Is(err, ErrStorageUnavailable) {
		return &agent.Error{Code: "storage", Detail: err.Error()}
	}
	if os.IsNotExist(err) || errors.Is(err, errArchivedEditTargetNotFound) {
		return &agent.Error{Code: "not_found", Detail: err.Error()}
	}
	return &agent.Error{Code: "conflict", Detail: err.Error()}
}
