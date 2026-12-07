// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	SignatureVersion = "quardexus.update.v1"
	TrustedHost      = "update.quardexus.com"
	maxArtifactSize  = 512 << 20
)

// trustedPublicKey is injected into release builds via -ldflags. It is the raw
// 32-byte Ed25519 public key encoded as unpadded base64url.
var trustedPublicKey string

var (
	safeSegmentRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// semverRE splits a version into core, prerelease and build metadata. The
	// three are captured separately because they rank differently: build
	// metadata carries no precedence at all, while a prerelease ranks *below*
	// the release it leads to.
	semverRE = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:-([0-9A-Za-z.-]+))?(?:\+([0-9A-Za-z.-]+))?$`)
)

type Manifest struct {
	SignatureVersion string `json:"signature_version"`
	Product          string `json:"product"`
	Version          string `json:"version"`
	Platform         string `json:"platform"`
	Filename         string `json:"filename"`
	URL              string `json:"url"`
	Size             int64  `json:"size"`
	SHA256           string `json:"sha256"`
	Signature        string `json:"signature"`
	Notes            string `json:"notes,omitempty"`
}

func TrustedPublicKey() string {
	return trustedPublicKey
}

func (m Manifest) canonical() ([]byte, error) {
	for name, value := range map[string]string{
		"product": m.Product, "version": m.Version, "platform": m.Platform,
		"filename": m.Filename, "url": m.URL,
	} {
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("invalid %s", name)
		}
	}
	if m.SignatureVersion != SignatureVersion {
		return nil, fmt.Errorf("unsupported signature version %q", m.SignatureVersion)
	}
	if m.Size <= 0 || m.Size > maxArtifactSize {
		return nil, fmt.Errorf("invalid artifact size %d", m.Size)
	}
	if len(m.SHA256) != 64 {
		return nil, errors.New("invalid sha256 length")
	}
	if _, err := hex.DecodeString(m.SHA256); err != nil || m.SHA256 != strings.ToLower(m.SHA256) {
		return nil, errors.New("invalid sha256")
	}
	return []byte(strings.Join([]string{
		SignatureVersion,
		"product=" + m.Product,
		"version=" + m.Version,
		"platform=" + m.Platform,
		"filename=" + m.Filename,
		"url=" + m.URL,
		"size=" + strconv.FormatInt(m.Size, 10),
		"sha256=" + m.SHA256,
	}, "\n")), nil
}

func Verify(m Manifest, expectedProduct, localVersion, expectedPlatform, publicKey string) error {
	message, err := m.canonical()
	if err != nil {
		return err
	}
	if !safeSegmentRE.MatchString(m.Product) || m.Product != expectedProduct {
		return fmt.Errorf("unexpected update product %q", m.Product)
	}
	if !safeSegmentRE.MatchString(m.Platform) || m.Platform != expectedPlatform {
		return fmt.Errorf("unexpected update platform %q", m.Platform)
	}
	if !safeSegmentRE.MatchString(m.Filename) || path.Base(m.Filename) != m.Filename {
		return errors.New("invalid update filename")
	}
	if compareVersions(m.Version, localVersion) <= 0 {
		return fmt.Errorf("update version %q is not newer than %q", m.Version, localVersion)
	}
	if err := validateDownloadURL(m); err != nil {
		return err
	}

	pub, err := base64.RawURLEncoding.DecodeString(publicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("trusted update public key is not configured")
	}
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("invalid update signature encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), message, sig) {
		return errors.New("update signature verification failed")
	}
	return nil
}

func validateDownloadURL(m Manifest) error {
	u, err := url.Parse(m.URL)
	if err != nil {
		return fmt.Errorf("invalid update URL: %w", err)
	}
	if u.Scheme != "https" || !strings.EqualFold(u.Hostname(), TrustedHost) ||
		(u.Port() != "" && u.Port() != "443") || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return errors.New("update URL is outside the trusted HTTPS origin")
	}
	expectedPath := "/" + m.Product + "/download/" + m.Version + "/" + m.Filename
	if u.EscapedPath() != expectedPath {
		return errors.New("update URL path does not match signed metadata")
	}
	return nil
}

// semver is a parsed version: the numeric core plus the dot-separated
// prerelease identifiers. Build metadata is discarded, per semver §10.
type semver struct {
	core [3]uint64
	pre  []string
}

func parseSemver(v string) (semver, bool) {
	match := semverRE.FindStringSubmatch(strings.TrimSpace(v))
	if match == nil {
		return semver{}, false
	}
	var out semver
	for i := range out.core {
		n, err := strconv.ParseUint(match[i+1], 10, 64)
		if err != nil {
			return semver{}, false
		}
		out.core[i] = n
	}
	if match[4] != "" {
		out.pre = strings.Split(match[4], ".")
		for _, id := range out.pre {
			if id == "" {
				return semver{}, false // "1.2.3-rc..1"
			}
		}
	}
	return out, true
}

// compareVersions orders a against b by semver precedence. An unparseable
// version on either side returns -1 so a malformed manifest never reads as an
// upgrade.
func compareVersions(a, b string) int {
	va, okA := parseSemver(a)
	vb, okB := parseSemver(b)
	if !okA || !okB {
		return -1
	}
	for i := range va.core {
		if va.core[i] != vb.core[i] {
			return sign(va.core[i] > vb.core[i])
		}
	}
	return comparePrerelease(va.pre, vb.pre)
}

// comparePrerelease implements semver §11.4: an absent prerelease outranks any
// present one, identifiers are compared field by field, a numeric identifier
// ranks below an alphanumeric one, and when every shared field ties the longer
// list wins.
func comparePrerelease(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		if len(a) == len(b) {
			return 0
		}
		return sign(len(a) == 0)
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := compareIdentifier(a[i], b[i]); c != 0 {
			return c
		}
	}
	if len(a) == len(b) {
		return 0
	}
	return sign(len(a) > len(b))
}

func compareIdentifier(a, b string) int {
	numericA, numericB := isNumericID(a), isNumericID(b)
	switch {
	case numericA && numericB:
		// Compared as unbounded integers: strip leading zeros, then longer
		// wins and equal lengths fall back to lexical order.
		a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
		if len(a) != len(b) {
			return sign(len(a) > len(b))
		}
	case numericA:
		return -1
	case numericB:
		return 1
	}
	return strings.Compare(a, b)
}

func isNumericID(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func sign(greater bool) int {
	if greater {
		return 1
	}
	return -1
}
