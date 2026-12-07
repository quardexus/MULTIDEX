// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

// Bump when a profile's pinned acquisition recipe changes independently of its
// provider descriptor. Empty-version requests still resolve current metadata.
const acquisitionCacheRecipe = "managed-acquisition/2026-11-22.1"
const acquisitionCacheName = ".multidex-acquisition.json"
const acquisitionCacheEntries = 4096

type acquisitionCacheRecord struct {
	Schema   string              `json:"schema"`
	Key      string              `json:"key"`
	Artifact acquisitionArtifact `json:"artifact"`
	Tooling  []profileTooling    `json:"tooling,omitempty"`
}

func acquisitionVersionKey(version string) string {
	// Build metadata (notably a JDK build number) is part of an exact choice.
	return strings.TrimPrefix(strings.TrimPrefix(version, "go"), "v")
}

func acquisitionCacheKey(ctx context.Context, p Provider, version string, host Target) string {
	var bootstrap []any
	if snapshot, ok := ctx.Value(bootstrapContextKey{}).(bootstrapSnapshot); ok {
		for _, environment := range snapshot.environments {
			// Lease owners and timestamps are mutable. Only the exact dependency
			// inputs belong to a shared acquisition or an offline receipt.
			bootstrap = append(bootstrap, []any{environment.ID, environment.ProviderID, environment.Version, environment.Executable, environment.SHA256, environment.Target, environment.Tools, environment.NativeSDK})
		}
	}
	return digestJSON([]any{acquisitionCacheRecipe, p, acquisitionVersionKey(version), host.ID(), acquisitionProfile(ctx), bootstrap})
}

func acquisitionIdentity(p Provider, artifact acquisitionArtifact, host Target, tooling []profileTooling) string {
	base := []string{p.ID, artifact.Version, host.ID(), artifact.Algorithm, artifact.Hash}
	if p.Builtin && len(tooling) == 0 {
		return digestJSON(base) // preserve existing plain SDK installation paths
	}
	return digestJSON([]any{base, p, tooling})
}

func writeAcquisitionCache(ctx context.Context, tree string, p Provider, host Target, artifact acquisitionArtifact, tooling []profileTooling) error {
	record := acquisitionCacheRecord{Schema: acquisitionCacheRecipe, Key: acquisitionCacheKey(ctx, p, artifact.Version, host), Artifact: artifact, Tooling: tooling}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return securematerial.WriteRecord(filepath.Join(tree, acquisitionCacheName), raw, 64<<10)
}

// The receipt is committed in the SDK's atomic rename, not in a separate index
// that can claim an installation whose activation was interrupted.
func (a *ManagedAcquirer) existingAcquisition(ctx context.Context, p Provider, version, root string) (Environment, error) {
	if version == "" {
		return Environment{}, os.ErrNotExist
	}
	dir, err := os.Open(root)
	if err != nil {
		return Environment{}, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(acquisitionCacheEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return Environment{}, err
	}
	if len(entries) > acquisitionCacheEntries {
		return Environment{}, &Failure{Code: "environment_cache_limit", Message: "Managed SDK inventory exceeds its bounded offline lookup; remove unused environments before preparing another SDK."}
	}
	key := acquisitionCacheKey(ctx, p, version, a.host)
	var foundDir string
	var artifact acquisitionArtifact
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return Environment{}, err
		}
		if !strings.HasPrefix(entry.Name(), "sdk-") {
			continue
		}
		candidate := filepath.Join(root, entry.Name())
		if err := acquireRealDirectory(candidate); err != nil {
			return Environment{}, err
		}
		raw, err := securematerial.ReadRecord(filepath.Join(candidate, acquisitionCacheName), 64<<10)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} // older SDKs remain usable online
		if err != nil {
			return Environment{}, err
		}
		var record acquisitionCacheRecord
		if json.Unmarshal(raw, &record) != nil {
			return Environment{}, &Failure{Code: "invalid_ownership", Message: "Managed SDK acquisition receipt is invalid; no cached executable was run."}
		}
		if record.Schema != acquisitionCacheRecipe {
			continue // an older recipe needs ordinary online resolution, not trust
		}
		if record.Key != key {
			continue
		}
		if validateArtifact(record.Artifact) != nil || acquisitionVersionKey(record.Artifact.Version) != acquisitionVersionKey(version) || entry.Name() != "sdk-"+acquisitionIdentity(p, record.Artifact, a.host, record.Tooling) {
			return Environment{}, &Failure{Code: "invalid_ownership", Message: "Managed SDK acquisition receipt differs from the exact requested release."}
		}
		if foundDir != "" {
			return Environment{}, &Failure{Code: "environment_cache_ambiguous", Message: "Multiple immutable SDK artifacts match this version. Select an existing environment explicitly."}
		}
		foundDir, artifact = candidate, record.Artifact
	}
	if foundDir == "" {
		return Environment{}, os.ErrNotExist
	}
	return a.existing(ctx, p, artifact, foundDir)
}
