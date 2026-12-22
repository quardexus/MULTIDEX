// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/atomicfs"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/strictjson"
)

const ProviderPackageExtension = "multidex.stack-provider"
const ProviderPackageSchema = "mdx-stack-package/1"
const MaxProviderPackageBytes int64 = 512 << 20

// Package descriptors contain portable paths. The host selects exactly one
// signed executable artifact for its OS/architecture and owns the final path.
type ProviderPackageDescriptor struct {
	Schema    string            `json:"schema"`
	Provider  Provider          `json:"provider"`
	Adapters  map[string]string `json:"adapters"`
	Arguments []string          `json:"arguments,omitempty"`
}

type ProviderPackage struct {
	Directory         string `json:"directory"`
	SHA256            string `json:"sha256"`
	AuthorKey         string `json:"author_pubkey"`
	SignatureSHA256   string `json:"signature_sha256"`
	ConformanceTarget string `json:"conformance_target"`
	OperationID       string `json:"operation_id"`
}

// InstalledProviderPackage is public receipt metadata, not an ordinary module.
// Only the currently active adapter version is advertised as installed.
type InstalledProviderPackage struct {
	Name       string `json:"name"`
	ProviderID string `json:"provider_id"`
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
}

func (m *Manager) installedProviderPackagesLocked() []InstalledProviderPackage {
	result := []InstalledProviderPackage{}
	for _, provider := range m.state.Providers {
		receipt, ok := m.state.ProviderPackages[providerVersionKey(provider.ID, provider.Version)]
		if ok {
			result = append(result, InstalledProviderPackage{Name: filepath.Base(receipt.Directory), ProviderID: provider.ID, Version: provider.Version, SHA256: receipt.SHA256})
		}
	}
	slices.SortFunc(result, func(a, b InstalledProviderPackage) int { return strings.Compare(a.ProviderID, b.ProviderID) })
	return result
}

func IsProviderPackage(manifest *installer.Manifest) bool {
	return manifest != nil && manifest.Package != nil && len(manifest.Package.Extensions[ProviderPackageExtension]) > 0
}

// AuthorizeProviderPackage is a host-only handoff after an approved-source
// decision. No JSON request can supply it. Exact bytes/publisher only; restart
// drops this authority and interrupted work is never automatically replayed.
func (m *Manager) AuthorizeProviderPackage(digest string, signature installer.SigResult) error {
	if !sha256Pattern.MatchString(digest) || !signature.Present || !signature.Valid || signature.AuthorKey == "" || signature.Fingerprint == "" {
		return errors.New("verified package admission required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.approvedPackages == nil {
		m.approvedPackages = map[string]installer.SigResult{}
	}
	m.approvedPackages[digest] = signature
	return nil
}

func checkProviderAdapter(ctx context.Context, p Provider, target Target) error {
	input, _ := json.Marshal(map[string]any{"protocol": acquisitionAdapterProtocol, "action": "self_check", "provider_id": p.ID, "provider_version": p.Version, "target": target.ID()})
	raw, err := runAcquisitionAdapter(ctx, p.Adapter.Executable, p.Adapter.Arguments, input, filepath.Dir(p.Adapter.Executable))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var result struct {
		Protocol        string   `json:"protocol"`
		ProviderID      string   `json:"provider_id"`
		ProviderVersion string   `json:"provider_version"`
		Target          string   `json:"target"`
		Passed          bool     `json:"passed"`
		Checks          []string `json:"checks"`
	}
	if strictjson.Decode(raw, &result) != nil || result.Protocol != acquisitionAdapterProtocol || result.ProviderID != p.ID || result.ProviderVersion != p.Version || result.Target != target.ID() || !result.Passed {
		return &Failure{Code: "provider_conformance_failed", Message: "The provider did not complete its exact host-target self-check."}
	}
	for _, required := range []string{"prepare", "build", "cancel", "templates", "instructions"} {
		if !slices.Contains(result.Checks, required) {
			return &Failure{Code: "provider_conformance_failed", Message: "The provider self-check omitted a required contract: " + required}
		}
	}
	return nil
}

// RetainProviderPackage snapshots a bounded upload before asynchronous work.
// The returned digest belongs in the durable request; the worker verifies it
// again. Intake files are private, content-addressed and never executable.
func (m *Manager) RetainProviderPackage(ctx context.Context, path string) (string, string, error) {
	if !filepath.IsAbs(path) {
		return "", "", &Failure{Code: "invalid_package", Message: "Select an absolute provider QBOX path."}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > MaxProviderPackageBytes {
		return "", "", &Failure{Code: "invalid_package", Message: "Provider package must be a bounded regular QBOX file."}
	}
	dir := filepath.Join(m.root, "provider-intake")
	if err := portableruntime.EnsureDirectory(dir, 0700); err != nil {
		return "", "", err
	}
	source, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer source.Close()
	opened, err := source.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", "", errors.New("provider package changed while opening")
	}
	tmp, err := os.CreateTemp(dir, ".incoming-*.qbox")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmp.Name())
	_, copyErr := io.Copy(tmp, io.LimitReader(source, MaxProviderPackageBytes+1))
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err = errors.Join(copyErr, syncErr, closeErr); err != nil {
		return "", "", err
	}
	stat, err := os.Stat(tmp.Name())
	if err != nil || stat.Size() > MaxProviderPackageBytes {
		return "", "", errors.New("provider package exceeds its size bound")
	}
	digest, err := fileHash(ctx, tmp.Name())
	if err != nil {
		return "", "", err
	}
	dest := filepath.Join(dir, digest+".qbox")
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, err := fileHash(ctx, dest); err == nil {
		if existing != digest {
			return "", "", errors.New("retained provider package integrity differs")
		}
		return dest, digest, nil
	}
	if err = atomicfs.Rename(tmp.Name(), dest); err != nil {
		return "", "", err
	}
	return dest, digest, nil
}

func (m *Manager) importProviderPackage(ctx context.Context, rec operationRecord) (*Environment, bool, error) {
	r := rec.Request
	if !sha256Pattern.MatchString(r.PackageSHA256) {
		return nil, false, &Failure{Code: "invalid_package", Message: "An exact retained package digest is required."}
	}
	digest, err := fileHash(ctx, r.PackagePath)
	if err != nil || digest != r.PackageSHA256 {
		return nil, false, &Failure{Code: "package_integrity", Message: "Provider package bytes changed before import."}
	}
	var signature installer.SigResult
	if m.options.PackagePolicy != nil {
		signature, err = m.options.PackagePolicy(r.PackagePath)
	} else {
		err = &Failure{Code: "provider_trust_unavailable", Message: "Publisher trust validation is unavailable."}
	}
	if err != nil {
		m.mu.Lock()
		approved, ok := m.approvedPackages[digest]
		m.mu.Unlock()
		if !ok {
			return nil, false, err
		}
		actual, verifyErr := installer.VerifySignature(r.PackagePath)
		if verifyErr != nil || !actual.Valid || actual.AuthorKey != approved.AuthorKey || actual.Fingerprint != approved.Fingerprint {
			return nil, false, &Failure{Code: "package_integrity", Message: "Approved provider package publisher differs."}
		}
		signature, err = actual, nil
	}
	if !signature.Present || !signature.Valid {
		return nil, false, &Failure{Code: "provider_trust_required", Message: "A valid trusted publisher signature is required."}
	}
	base := filepath.Join(m.root, "providers")
	if err = portableruntime.EnsureDirectory(base, 0700); err != nil {
		return nil, false, err
	}
	extraction, err := installer.ExtractVerifiedPackage(ctx, r.PackagePath, base, signature, digest)
	if err != nil {
		return nil, false, err
	}
	defer extraction.Close()
	manifest := &extraction.Manifest
	if manifest.FormatVersion != "2.0" || manifest.Type != "tool" || !IsProviderPackage(manifest) {
		return nil, false, &Failure{Code: "invalid_provider_package", Message: "A QBOX2 tool with a stack-provider extension is required."}
	}
	var descriptor ProviderPackageDescriptor
	if err = strictjson.Decode(manifest.Package.Extensions[ProviderPackageExtension], &descriptor); err != nil || descriptor.Schema != ProviderPackageSchema || descriptor.Provider.Builtin || descriptor.Provider.Adapter != nil || len(descriptor.Adapters) == 0 || len(descriptor.Adapters) > 6 || len(descriptor.Arguments) > 32 {
		return nil, false, &Failure{Code: "invalid_provider_package", Message: "Invalid portable stack-provider descriptor."}
	}
	p := descriptor.Provider
	if p.Version != manifest.Version {
		return nil, false, &Failure{Code: "invalid_provider_package", Message: "Provider and package versions must match."}
	}
	artifactID := descriptor.Adapters[m.options.Host.ID()]
	artifactPath := ""
	artifactHash := ""
	for target, id := range descriptor.Adapters {
		if !ValidTarget(target) || ValidContainerTarget(target) || id == "" {
			return nil, false, &Failure{Code: "invalid_provider_package", Message: "Provider adapter targets must be exact native targets."}
		}
		found := false
		for _, artifact := range manifest.Package.Artifacts {
			if artifact.Role == "container-image" {
				return nil, false, &Failure{Code: "invalid_provider_package", Message: "Provider bundles cannot contain container images."}
			}
			if artifact.ID == id && artifact.Role == "executable" && slices.Contains(artifact.Targets, target) {
				found = true
				if id == artifactID {
					artifactPath, artifactHash = artifact.Path, artifact.SHA256
				}
			}
		}
		if !found {
			return nil, false, &Failure{Code: "invalid_provider_package", Message: "A declared provider adapter is not an indexed executable for its target."}
		}
	}
	if artifactPath == "" {
		return nil, false, &Failure{Code: "target_unavailable", Message: "This provider package has no adapter for this host target."}
	}
	p.Adapter = &Adapter{Executable: filepath.Join(extraction.Directory, filepath.FromSlash(artifactPath)), SHA256: artifactHash, Arguments: descriptor.Arguments}
	m.mu.Lock()
	registry := m.providersLocked()
	m.mu.Unlock()
	if err = ValidateProvider(p, registry); err != nil {
		return nil, false, err
	}
	// Reject an identity takeover, downgrade or stale update before executing
	// even the self-check of otherwise globally trusted publisher code.
	candidate := p
	adapter := *p.Adapter
	adapter.Executable = filepath.Join(base, digest, manifest.Name, filepath.FromSlash(artifactPath))
	candidate.Adapter = &adapter
	m.mu.Lock()
	preview := cloneState(m.state)
	err = checkProviderPublisher(preview, p.ID, signature.AuthorKey)
	previewAction := "register_provider"
	if r.ExpectedVersion != "" {
		previewAction = "update_provider"
	}
	if err == nil {
		err = activateProviderVersion(&preview, candidate, previewAction, r.ExpectedVersion, m.providersLocked()...)
	}
	m.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	for _, profile := range p.Profiles {
		for _, resource := range []string{profile.Template, profile.Instructions} {
			if _, err = readProviderResource(extraction.Directory, resource); err != nil {
				return nil, false, err
			}
		}
	}
	signedIdentity, err := installer.InstalledSignatureDigest(extraction.Directory)
	if err != nil {
		return nil, false, err
	}
	if err = os.Chmod(p.Adapter.Executable, 0700); err != nil {
		return nil, false, err
	}
	if err = m.progress(rec.View.ID, "conformance", nil); err != nil {
		return nil, false, err
	}
	if err = m.options.CheckProvider(ctx, p, m.options.Host); err != nil {
		return nil, false, err
	}
	if current, err := fileHash(ctx, p.Adapter.Executable); err != nil || current != p.Adapter.SHA256 {
		return nil, false, &Failure{Code: "adapter_integrity", Message: "Provider adapter changed during conformance."}
	}
	finalRoot := filepath.Join(base, digest)
	finalDir := filepath.Join(finalRoot, manifest.Name)
	pending, err := os.MkdirTemp(base, ".provider-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(pending)
	pendingDir := filepath.Join(pending, manifest.Name)
	if err = os.Mkdir(pendingDir, 0700); err != nil {
		return nil, false, err
	}
	if err = copyProviderTree(ctx, extraction.Directory, pendingDir); err != nil {
		return nil, false, err
	}
	if checked, err := installer.VerifyInstalledIdentity(pendingDir); err != nil || !checked.Valid || checked.AuthorKey != signature.AuthorKey {
		return nil, false, &Failure{Code: "package_integrity", Message: "Provider bundle changed during conformance or staging."}
	}
	if observed, err := installer.InstalledSignatureDigest(pendingDir); err != nil || observed != signedIdentity {
		return nil, false, &Failure{Code: "package_integrity", Message: "Provider signature identity changed during conformance."}
	}
	p.Adapter.Executable = filepath.Join(finalDir, filepath.FromSlash(artifactPath))
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneState(m.state)
	key := providerVersionKey(p.ID, p.Version)
	if err = checkProviderPublisher(next, p.ID, signature.AuthorKey); err != nil {
		return nil, false, err
	}
	action := "register_provider"
	if r.ExpectedVersion != "" {
		action = "update_provider"
	}
	if err = activateProviderVersion(&next, p, action, r.ExpectedVersion, m.providersLocked()...); err != nil {
		return nil, false, err
	}
	if err = ValidateProvider(p, m.providersLocked()); err != nil {
		return nil, false, err
	}
	if next.ProviderPackages == nil {
		next.ProviderPackages = map[string]ProviderPackage{}
	}
	signatureDigest, err := installer.InstalledSignatureDigest(pendingDir)
	if err != nil {
		return nil, false, err
	}
	next.ProviderPackages[key] = ProviderPackage{Directory: finalDir, SHA256: digest, AuthorKey: signature.AuthorKey, SignatureSHA256: hex.EncodeToString(signatureDigest[:]), ConformanceTarget: m.options.Host.ID(), OperationID: rec.View.ID}
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	if _, err = os.Lstat(finalRoot); errors.Is(err, os.ErrNotExist) {
		if err = atomicfs.Rename(pending, finalRoot); err != nil {
			return nil, false, err
		}
	} else if err != nil {
		return nil, false, err
	} else {
		if checked, err := installer.VerifyInstalledIdentity(finalDir); err != nil || !checked.Valid || checked.AuthorKey != signature.AuthorKey {
			return nil, false, &Failure{Code: "package_integrity", Message: "Retained provider bundle identity differs."}
		}
	}
	err = m.commitLocked(ctx, rec, next)
	return nil, err == nil, err
}

func copyProviderTree(ctx context.Context, source, destination string) error {
	var total int64
	count := 0
	signatureFile, err := os.Open(filepath.Join(source, installer.SignatureName))
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(signatureFile, installer.MaxSignatureBytes+1))
	closeErr := signatureFile.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		return err
	}
	if int64(len(raw)) > installer.MaxSignatureBytes {
		return errors.New("provider signature exceeds its bound")
	}
	var signed installer.SignatureFile
	if json.Unmarshal(raw, &signed) != nil {
		return errors.New("invalid provider signature")
	}
	return filepath.WalkDir(source, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == source {
			return nil
		}
		count++
		if count > 10000 {
			return errors.New("provider bundle contains too many files")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("provider bundle contains a symbolic link")
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if info.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if filepath.ToSlash(rel) != installer.SignatureName && signed.Files[filepath.ToSlash(rel)] == "" {
			return &Failure{Code: "provider_conformance_mutation", Message: "The provider self-check added files outside its signed bundle."}
		}
		if !info.Mode().IsRegular() || info.Size() > 128<<20 {
			return errors.New("provider file exceeds its bound")
		}
		total += info.Size()
		if total > MaxProviderPackageBytes {
			return errors.New("provider bundle exceeds its total bound")
		}
		input, err := os.Open(name)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(output, io.LimitReader(input, info.Size()+1))
		return errors.Join(copyErr, output.Sync(), output.Close())
	})
}

func readProviderResource(directory, name string) ([]byte, error) {
	if !validEntrypoint(name) || name == "." {
		return nil, &Failure{Code: "invalid_provider_resource", Message: "Provider templates and instructions must name portable package files."}
	}
	raw, err := installer.ReadVerifiedInstalledFileBounded(directory, name, 256<<10)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) || len(strings.TrimSpace(string(raw))) == 0 {
		return nil, errors.New("provider resource must contain bounded UTF-8 text")
	}
	return raw, nil
}

func (m *Manager) ProviderResource(ctx context.Context, id, version, kind, profileID string) ([]byte, error) {
	if version == "" {
		return nil, &Failure{Code: "invalid_request", Message: "An exact provider version is required for resources."}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	p, err := m.providerVersionLocked(id, version)
	receipt, ok := m.state.ProviderPackages[providerVersionKey(p.ID, p.Version)]
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &Failure{Code: "provider_resource_unavailable", Message: "This provider version has no verified bundled resources."}
	}
	for _, profile := range p.Profiles {
		if profile.ID == profileID {
			resource := ""
			switch kind {
			case "template":
				resource = profile.Template
			case "instructions":
				resource = profile.Instructions
			}
			if resource == "" {
				break
			}
			decoded, err := hex.DecodeString(receipt.SignatureSHA256)
			if err != nil || len(decoded) != sha256.Size {
				return nil, errors.New("provider resource identity is unavailable")
			}
			var identity [sha256.Size]byte
			copy(identity[:], decoded)
			return installer.ReadVerifiedInstalledFileBoundedForIdentity(receipt.Directory, resource, 256<<10, identity, receipt.AuthorKey)
		}
	}
	return nil, fmt.Errorf("unknown provider profile or resource kind")
}

func checkProviderPublisher(next state, id, author string) error {
	for key, receipt := range next.ProviderPackages {
		if strings.HasPrefix(key, id+"@") && receipt.AuthorKey != author {
			return &Failure{Code: "provider_publisher_mismatch", Message: "A different publisher cannot replace this provider identity."}
		}
	}
	return nil
}
