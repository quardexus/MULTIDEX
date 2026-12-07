// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// BundleUpdateOptions binds an archive to the running installation and the
// same release trust root used by portable executable updates.
type BundleUpdateOptions struct {
	Executable, Product, LocalVersion, Platform, PublicKey string
}

var ErrBundleRecoveryRequired = errors.New("an unfinished application bundle update requires recovery")

const (
	bundleJournalSchema       = "quardexus.bundle-update.v1"
	bundleExecutable          = "Contents/MacOS/multidex-app"
	bundleMaxEntries          = 20000
	bundleMaxBytes      int64 = 2 << 30
)

type bundleIdentity struct {
	Version    string `json:"version"`
	TreeSHA256 string `json:"tree_sha256"`
}

type bundleJournal struct {
	Schema   string         `json:"schema"`
	Target   string         `json:"target"`
	Stage    string         `json:"stage"`
	Health   string         `json:"health"`
	Platform string         `json:"platform"`
	Old      bundleIdentity `json:"old"`
	New      bundleIdentity `json:"new"`
	Phase    string         `json:"phase"`
}

func verifyBundleManifest(m Manifest, opts BundleUpdateOptions) error {
	if opts.Product != "multidex" || (opts.Platform != "darwin-arm64" && opts.Platform != "darwin-amd64") {
		return errors.New("application bundle update requires a Multidex macOS release")
	}
	if err := Verify(m, opts.Product, opts.LocalVersion, opts.Platform, opts.PublicKey); err != nil {
		return fmt.Errorf("verify application bundle release: %w", err)
	}
	want := "multidex-app_" + m.Version + "_" + strings.ReplaceAll(opts.Platform, "-", "_") + ".dmg"
	if m.Filename != want {
		return errors.New("application bundle update requires the signed DMG artifact")
	}
	return nil
}

func readBundleVersion(root, expectedVersion string) (string, error) {
	p := filepath.Join(root, "Contents", "Info.plist")
	info, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 64<<10 {
		return "", errors.New("invalid application bundle Info.plist")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	var plist struct {
		XMLName xml.Name `xml:"plist"`
		Dict    struct {
			Entries []struct {
				XMLName xml.Name
				Value   string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		return "", fmt.Errorf("parse application bundle Info.plist: %w", err)
	}
	want := map[string]string{"CFBundleIdentifier": "com.quardexus.multidex", "CFBundleExecutable": "multidex-app", "CFBundlePackageType": "APPL", "CFBundleVersion": expectedVersion, "CFBundleShortVersionString": expectedVersion}
	seen := map[string]bool{}
	for i, item := range plist.Dict.Entries {
		expected, needed := want[item.Value]
		if item.XMLName.Local != "key" || !needed {
			continue
		}
		if seen[item.Value] || i+1 >= len(plist.Dict.Entries) || plist.Dict.Entries[i+1].XMLName.Local != "string" || plist.Dict.Entries[i+1].Value != expected {
			return "", fmt.Errorf("application bundle %s does not match the release", item.Value)
		}
		seen[item.Value] = true
	}
	if len(seen) != len(want) {
		return "", errors.New("application bundle identity or version is incomplete")
	}
	return expectedVersion, nil
}

// Fingerprinting covers names, file kinds, permission bits and all bytes. It
// ignores timestamps so ditto/rename do not change identity. WalkDir does not
// follow links; permitted framework links must resolve inside the same bundle.
func bundleTreeFingerprint(root string) (string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("application bundle is not a direct directory")
	}
	h := sha256.New()
	entries := 0
	var total int64
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		entries++
		if entries > bundleMaxEntries {
			return errors.New("application bundle exceeds file limit")
		}
		i, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%d:%s:%o:", len(rel), rel, uint32(i.Mode()))
		if i.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) {
				return errors.New("application bundle contains an absolute symbolic link")
			}
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return fmt.Errorf("resolve application bundle link: %w", err)
			}
			inside, err := filepath.Rel(root, resolved)
			if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
				return errors.New("application bundle symbolic link escapes the bundle")
			}
			fmt.Fprintf(h, "link:%d:%s\n", len(link), link)
			return nil
		}
		if (runtime.GOOS != "windows" && i.Mode().Perm()&0o022 != 0) || i.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			return errors.New("application bundle has unsafe writable or privileged permissions")
		}
		if i.IsDir() {
			_, err = io.WriteString(h, "directory\n")
			return err
		}
		if !i.Mode().IsRegular() {
			return errors.New("application bundle contains a special file")
		}
		total += i.Size()
		if total > bundleMaxBytes {
			return errors.New("application bundle exceeds size limit")
		}
		size, digest, err := fingerprintDirectFile(p, "application bundle member")
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "file:%d:%s\n", size, digest)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func validBundleDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && strings.ToLower(s) == s
}
