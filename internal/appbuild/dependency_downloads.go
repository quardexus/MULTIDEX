// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	maxDependencyBytes = 128 << 20
	// The archive behind an address is taken to be the same for this time.
	dependencyAddressAge = 24 * time.Hour
	dependencyAddress    = "address-"
)

// dependencyStore keeps downloaded archives by their SHA-256: a build does not
// load again what its preparation or an earlier build had. GitHub, where most PHP
// packages lie, allows an address only some 60 anonymous downloads an hour.
type dependencyStore struct {
	root   string // empty: nothing is kept
	client *http.Client
}

// place puts the archive with this digest at dest.
func (s dependencyStore) place(ctx context.Context, address, digest, dest string) (int64, error) {
	if size, ok := s.kept(ctx, digest); ok {
		return size, copyRegular(ctx, filepath.Join(s.root, digest), dest, maxDependencyBytes)
	}
	output, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	got, size, err := s.load(ctx, address, output)
	err = errors.Join(err, output.Close())
	if err == nil && got != digest {
		err = errors.New("the archive differs from its locked SHA256")
	}
	if err != nil {
		_ = os.Remove(dest)
		return size, err
	}
	s.keep(ctx, dest, digest)
	return size, nil
}

// digest tells what an address serves.
func (s dependencyStore) digest(ctx context.Context, address string) (string, int64, error) {
	if s.root == "" {
		return s.load(ctx, address, io.Discard)
	}
	note := filepath.Join(s.root, dependencyAddress+digestBytes([]byte(address)))
	if info, err := os.Lstat(note); err == nil && time.Since(info.ModTime()) < dependencyAddressAge {
		if known, err := readRegular(ctx, note, 64); err == nil && hashPattern.Match(known) {
			if size, ok := s.kept(ctx, string(known)); ok {
				return string(known), size, nil
			}
		}
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return "", 0, err
	}
	output, err := os.CreateTemp(s.root, ".download-")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(output.Name())
	got, size, err := s.load(ctx, address, output)
	if err = errors.Join(err, output.Close()); err != nil {
		return "", size, err
	}
	if err := os.Rename(output.Name(), filepath.Join(s.root, got)); err != nil && !s.has(ctx, got) {
		return "", size, err
	}
	_ = os.WriteFile(note, []byte(got), 0600)
	return got, size, nil
}

func (s dependencyStore) has(ctx context.Context, digest string) bool {
	_, ok := s.kept(ctx, digest)
	return ok
}

// kept checks an archive before it is used; use makes it young.
func (s dependencyStore) kept(ctx context.Context, digest string) (int64, bool) {
	if s.root == "" || !hashPattern.MatchString(digest) {
		return 0, false
	}
	path := filepath.Join(s.root, digest)
	got, size, err := streamRegular(ctx, path, maxDependencyBytes, nil)
	if err != nil || got != digest {
		return 0, false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return size, true
}

// keep is a convenience: a full disk does not stop the build here.
func (s dependencyStore) keep(ctx context.Context, archive, digest string) {
	if s.root == "" || os.MkdirAll(s.root, 0700) != nil {
		return
	}
	temp, err := os.CreateTemp(s.root, ".download-")
	if err != nil {
		return
	}
	defer os.Remove(temp.Name())
	_, _, err = streamRegular(ctx, archive, maxDependencyBytes, temp)
	if errors.Join(err, temp.Close()) == nil {
		_ = os.Rename(temp.Name(), filepath.Join(s.root, digest))
	}
}

func (s dependencyStore) load(ctx context.Context, address string, output io.Writer) (string, int64, error) {
	if err := plannedDependencyURL(address); err != nil {
		return "", 0, err
	}
	client := http.Client{Timeout: 10 * time.Minute}
	if s.client != nil {
		client = *s.client
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 6 {
			return errors.New("too many dependency redirects")
		}
		return plannedDependencyURL(req.URL.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "Multidex-Dependencies/1")
	response, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", 0, downloadRefused(req.URL.Hostname(), response)
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(output, hash), io.LimitReader(response.Body, maxDependencyBytes+1))
	if err == nil {
		err = ctx.Err() // a cancelled stream can end like a complete one
	}
	if err != nil {
		return "", size, err
	}
	if size > maxDependencyBytes {
		return "", size, errors.New("dependency archive exceeds 128 MiB")
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

// downloadRefused says until when a host refuses an address that asked too often.
func downloadRefused(host string, response *http.Response) error {
	text := fmt.Sprintf("the dependency download from %s returned HTTP %d", host, response.StatusCode)
	if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusTooManyRequests {
		return errors.New(text)
	}
	var until time.Time
	if seconds, err := strconv.ParseInt(response.Header.Get("Retry-After"), 10, 32); err == nil {
		until = time.Now().Add(time.Duration(seconds) * time.Second)
	} else if reset, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && response.Header.Get("X-RateLimit-Remaining") == "0" {
		until = time.Unix(reset, 0)
	}
	if until.IsZero() {
		return errors.New(text)
	}
	return fmt.Errorf("%s: its limit for this address is used up until %s. Archives that are already here are kept; try again then", text, until.Local().Format("15:04"))
}
