// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package-level vars/consts and generic helpers shared across the qboxstore
// package (name/version/channel validation, file copy, version comparison).
package qboxstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9-]+$`)
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+([-.+][A-Za-z0-9.-]+)?$`)
)

const metadataFile = "metadata.json"

const (
	ChannelStable  = "stable"
	ChannelBeta    = "beta"
	ChannelNightly = "nightly"
)

var validChannels = map[string]bool{
	ChannelStable:  true,
	ChannelBeta:    true,
	ChannelNightly: true,
}

var supportedPlatforms = map[string]bool{
	"windows": true,
	"linux":   true,
	"darwin":  true,
}

var crossPlatformOS = []string{"windows", "linux", "darwin"}

// ValidChannel returns true if ch is a recognized channel name.
func ValidChannel(ch string) bool {
	return validChannels[ch]
}

func validName(name string) bool {
	return nameRE.MatchString(name)
}

func validVersion(version string) bool {
	return versionRE.MatchString(version)
}

func validFilename(filename string) bool {
	return filename != "" &&
		qdex.IsPackage(filename) &&
		filepath.Base(filename) == filename &&
		!strings.Contains(filename, "..")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-copy-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	success = true
	return nil
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-sidecar-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	success = true
	return nil
}

// fileSHA256 returns the lowercase hex SHA-256 digest of the file at path.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checksumSidecar returns the digest stored next to a .qbox file, computing and
// persisting it on first access so catalog listings stay cheap afterwards.
func checksumSidecar(dexPath string) (string, error) {
	sidecar := dexPath + ".sha256"
	if data, err := os.ReadFile(sidecar); err == nil {
		// Sidecar format: "<hex digest>  <filename>". An empty or corrupted
		// sidecar falls through to recomputation instead of being trusted.
		if fields := strings.Fields(string(data)); len(fields) > 0 && len(fields[0]) == 64 {
			return strings.ToLower(fields[0]), nil
		}
	}
	digest, err := fileSHA256(dexPath)
	if err != nil {
		return "", err
	}
	// Best effort: a read-only store still serves computed digests.
	_ = os.WriteFile(sidecar, []byte(digest+"  "+filepath.Base(dexPath)+"\n"), 0644)
	return digest, nil
}

// readChecksumSidecar returns a valid 64-hex recorded digest from <archive>.sha256,
// or ("", false) when the sidecar is absent, not a regular non-symlink file, empty or malformed.
func readChecksumSidecar(archivePath string) (string, bool) {
	sidecarPath := archivePath + ".sha256"
	info, err := os.Lstat(sidecarPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	f, err := os.Open(sidecarPath)
	if err != nil {
		return "", false
	}
	opened, statErr := f.Stat()
	if statErr != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		_ = f.Close()
		return "", false
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 1024))
	_ = f.Close()
	if readErr != nil {
		return "", false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", false
	}
	digest := strings.ToLower(fields[0])
	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}
	return digest, true
}

// Keep legacy checksum backfill when a sidecar is missing or syntactically
// invalid without ever overwriting an existing valid recorded digest on read.
func backfillChecksumSidecar(archivePath, digest string) {
	if _, ok := readChecksumSidecar(archivePath); ok {
		return
	}
	want := []byte(digest + "  " + filepath.Base(archivePath) + "\n")
	_ = writeMetadataAtomic(archivePath+".sha256", want, 0644)
}

// compareVersions compares two semver-ish version strings, returning -1, 0 or 1
// per semver 2.0.0 precedence rules:
//   - numeric major.minor.patch are compared numerically;
//   - a version WITHOUT a prerelease has higher precedence than one WITH a
//     prerelease at the same core version (1.0.0 > 1.0.0-beta);
//   - prerelease identifiers are compared field by field: numeric identifiers
//     compare numerically and rank lower than alphanumeric ones, which compare
//     lexically; a larger set of fields wins when all preceding fields are equal;
//   - build metadata (everything after '+') is ignored entirely.
func compareVersions(a, b string) int {
	aCore, aPre := splitVersion(a)
	bCore, bPre := splitVersion(b)

	if c := compareCore(aCore, bCore); c != 0 {
		return c
	}

	// Equal core: a missing prerelease outranks a present one.
	aHasPre := aPre != ""
	bHasPre := bPre != ""
	switch {
	case !aHasPre && bHasPre:
		return 1
	case aHasPre && !bHasPre:
		return -1
	case !aHasPre && !bHasPre:
		return 0
	}
	return comparePrerelease(aPre, bPre)
}

// splitVersion strips build metadata (after '+') and separates the core
// (major.minor.patch) from the prerelease (after the first '-').
func splitVersion(v string) (core, prerelease string) {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

// compareCore compares dot-separated numeric cores numerically.
func compareCore(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		av, bv := 0, 0
		if i < len(as) {
			fmt.Sscanf(as[i], "%d", &av)
		}
		if i < len(bs) {
			fmt.Sscanf(bs[i], "%d", &bv)
		}
		if av > bv {
			return 1
		}
		if av < bv {
			return -1
		}
	}
	return 0
}

// comparePrerelease compares two non-empty prerelease strings per semver.
func comparePrerelease(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if c := comparePrereleaseField(as[i], bs[i]); c != 0 {
			return c
		}
	}
	// All shared fields equal: the version with more fields has higher precedence.
	switch {
	case len(as) > len(bs):
		return 1
	case len(as) < len(bs):
		return -1
	default:
		return 0
	}
}

// comparePrereleaseField compares a single prerelease identifier. Numeric
// identifiers compare numerically and rank lower than alphanumeric ones, which
// compare lexically (ASCII).
func comparePrereleaseField(a, b string) int {
	aNum, aIsNum := parseNumericIdent(a)
	bNum, bIsNum := parseNumericIdent(b)
	switch {
	case aIsNum && bIsNum:
		switch {
		case aNum > bNum:
			return 1
		case aNum < bNum:
			return -1
		default:
			return 0
		}
	case aIsNum && !bIsNum:
		return -1
	case !aIsNum && bIsNum:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

// parseNumericIdent reports whether s is a purely numeric identifier and its value.
func parseNumericIdent(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n := 0
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, false
	}
	return n, true
}

func contains(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}
