// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type plannedDependencyArtifact struct {
	Path   string `json:"path"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}
type plannedDependencyLock struct {
	Schema    string                      `json:"schema"`
	Artifacts []plannedDependencyArtifact `json:"artifacts"`
}

func decodePlannedDependencyLock(raw []byte) (plannedDependencyLock, error) {
	var lock plannedDependencyLock
	if len(raw) > 4<<20 {
		return lock, fmt.Errorf("dependency lock exceeds its limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&lock); err != nil {
		return lock, err
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return lock, fmt.Errorf("dependency lock contains trailing JSON")
	}
	if lock.Schema != "mdx-download-lock/1" || len(lock.Artifacts) > 4096 {
		return lock, fmt.Errorf("dependency lock requires mdx-download-lock/1 with at most 4096 artifacts")
	}
	seen := map[string]bool{}
	for _, artifact := range lock.Artifacts {
		key := strings.ToLower(artifact.Path)
		digest, err := hex.DecodeString(artifact.SHA256)
		if validPath(artifact.Path) != nil || seen[key] || err != nil || len(digest) != sha256.Size || strings.ToLower(artifact.SHA256) != artifact.SHA256 {
			return lock, fmt.Errorf("dependency artifact requires a unique portable path and lowercase SHA256")
		}
		if err := plannedDependencyURL(artifact.URL); err != nil {
			return lock, err
		}
		seen[key] = true
	}
	return lock, nil
}

func plannedDependencyURL(value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("dependency download requires an HTTPS URL without credentials or fragment")
	}
	return nil
}

func downloadPlannedDependencies(ctx context.Context, root string, lock plannedDependencyLock, store dependencyStore) error {
	var total int64
	for _, artifact := range lock.Artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := filepath.Join(root, filepath.FromSlash(artifact.Path))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		size, err := store.place(ctx, artifact.URL, artifact.SHA256, file)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("locked dependency %s: %w", artifact.Path, err)
		}
		if total += size; total > 1<<30 {
			return fmt.Errorf("locked dependencies exceed 1 GiB")
		}
	}
	return nil
}
