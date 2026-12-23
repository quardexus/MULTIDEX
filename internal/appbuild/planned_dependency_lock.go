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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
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
		return lock, fmt.Errorf("dependency lock requires mdx-download-lock/1 with at most4096 artifacts")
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

func downloadPlannedDependencies(ctx context.Context, root string, lock plannedDependencyLock, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	copyClient := *client
	copyClient.Jar = nil
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 6 {
			return fmt.Errorf("too many dependency redirects")
		}
		return plannedDependencyURL(req.URL.String())
	}
	var total int64
	for _, artifact := range lock.Artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := plannedDependencyURL(artifact.URL); err != nil {
			return err
		}
		file := filepath.Join(root, filepath.FromSlash(artifact.Path))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "Multidex-Dependency-Lock/1")
		response, err := copyClient.Do(req)
		if err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return fmt.Errorf("dependency download returned HTTP%d", response.StatusCode)
		}
		output, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			response.Body.Close()
			return err
		}
		hash := sha256.New()
		count, copyErr := io.Copy(io.MultiWriter(output, hash), io.LimitReader(response.Body, (128<<20)+1))
		closeErr := output.Close()
		response.Body.Close()
		// A cancelled stream can end like a complete one.
		if err := ctx.Err(); err != nil {
			_ = os.Remove(file)
			return err
		}
		total += count
		if copyErr != nil || closeErr != nil || count > 128<<20 || total > 1<<30 || hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
			_ = os.Remove(file)
			return fmt.Errorf("locked dependency failed bounded download or SHA256 verification: %s", artifact.Path)
		}
	}
	return nil
}
