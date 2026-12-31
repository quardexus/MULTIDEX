// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qboxstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const CatalogDescriptorSchema = "quardexus.qbox-catalog.v1"
const MaxCatalogDescriptorSize = 2 << 20

type CatalogDescriptor struct {
	Schema   string   `json:"schema"`
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	Channel  string   `json:"channel"`
	Filename string   `json:"filename"`
	SHA256   string   `json:"sha256"`
	Size     int64    `json:"size"`
	Manifest Manifest `json:"manifest"`
}

func (s *Store) walkCatalogArchives(visit func(path, name, version, channel string) error) error {
	rootInfo, err := os.Lstat(s.root)
	if err != nil {
		return fmt.Errorf("catalog root: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("catalog root must be a real directory")
	}
	return filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == s.root {
			return nil
		}
		relative, err := filepath.Rel(s.root, path)
		if err != nil {
			return err
		}
		parts := strings.Split(relative, string(os.PathSeparator))
		if entry.IsDir() {
			valid := len(parts) == 1 && validName(parts[0]) ||
				len(parts) == 2 && validName(parts[0]) && (ValidChannel(parts[1]) || validVersion(parts[1])) ||
				len(parts) == 3 && validName(parts[0]) && ValidChannel(parts[1]) && validVersion(parts[2])
			if !valid {
				return filepath.SkipDir
			}
			return nil
		}
		if !validFilename(entry.Name()) {
			return nil
		}
		name, version, channel := "", "", ChannelStable
		switch len(parts) {
		case 3:
			name, version = parts[0], parts[1]
		case 4:
			name, channel, version = parts[0], parts[1], parts[2]
		default:
			return nil
		}
		if !validName(name) || !validVersion(version) || !ValidChannel(channel) {
			return nil
		}
		return visit(path, name, version, channel)
	})
}

func (s *Store) ExportArchiveDescriptor(path, name, version, channel string) error {
	if !validName(name) || !validVersion(version) || !ValidChannel(channel) || !s.isValidStorePath(path) {
		return errors.New("invalid catalog archive location")
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if stem != name+"-"+version {
		return errors.New("archive filename does not match release")
	}
	parent := filepath.Dir(path)
	expected := filepath.Join(s.root, name, channel, version)
	if parent != expected && !(channel == ChannelStable && parent == filepath.Join(s.root, name, version)) {
		return errors.New("archive directory does not match release")
	}
	// Check every parent, not just the final file: a symlinked version/product
	// must not turn source-side refresh into a write outside this store.
	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("catalog parent must be a real directory")
		}
		if dir == s.root {
			break
		}
		if filepath.Dir(dir) == dir {
			return errors.New("catalog parent escapes root")
		}
	}
	manifest, size, digest, err := inspectStableCatalogArchive(path)
	if err != nil {
		return err
	}
	if manifest.Name != name || manifest.Version != version {
		return errors.New("manifest identity does not match release directory")
	}
	descriptor := CatalogDescriptor{Schema: CatalogDescriptorSchema, Name: name, Version: version, Channel: channel,
		Filename: stem + ".qbox", SHA256: digest, Size: size, Manifest: *manifest}
	raw, err := json.MarshalIndent(descriptor, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > MaxCatalogDescriptorSize {
		return errors.New("catalog descriptor exceeds limit")
	}
	destination := path + ".catalog.json"
	if old, err := os.Open(destination); err == nil {
		oldBytes, readErr := io.ReadAll(io.LimitReader(old, MaxCatalogDescriptorSize+1))
		_ = old.Close()
		if readErr != nil {
			return readErr
		}
		if bytes.Equal(oldBytes, raw) {
			info, err := os.Lstat(destination)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("catalog descriptor must be a real file")
			}
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeMetadataAtomic(destination, raw, 0644)
}

// Hash both sides of parsing through the same open handle and compare path
// identity/metadata afterwards. A partial/concurrent publisher cannot pair a
// manifest from one generation with the bytes of another generation.
func inspectStableCatalogArchive(path string) (*Manifest, int64, string, error) {
	found, err := readWholeArchive(path)
	if err == nil {
		err = found.invalid
	}
	if err != nil {
		return nil, 0, "", err
	}
	return found.manifest, found.file.Size(), found.digest, nil
}

func readWholeArchive(path string) (verifiedArchive, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return verifiedArchive{}, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return verifiedArchive{}, errors.New("archive must be a real regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return verifiedArchive{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return verifiedArchive{}, errors.New("archive changed while opening")
	}
	hash := func() (string, error) {
		h := sha256.New()
		_, err := io.Copy(h, io.NewSectionReader(f, 0, before.Size()))
		return hex.EncodeToString(h.Sum(nil)), err
	}
	digest, err := hash()
	if err != nil {
		return verifiedArchive{}, err
	}
	manifest, invalid := readCatalogManifest(f, before.Size())
	afterDigest, err := hash()
	if err != nil {
		return verifiedArchive{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || digest != afterDigest {
		return verifiedArchive{}, errors.New("archive changed during catalog export")
	}
	return verifiedArchive{file: before, digest: digest, manifest: manifest, invalid: invalid}, nil
}

// inspectStableLocalArchive validates archive file identity, manifest structure,
// and stability without hashing the full archive when a local caller already
// holds the recorded checksum sidecar (or only needs version identity).
// Public/P2P catalogs (Store.verified) and descriptor exports hash the bytes.
func inspectStableLocalArchive(path string, verifyArtifacts bool) (*Manifest, int64, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return nil, 0, errors.New("archive must be a real regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || before.Size() != opened.Size() || !before.ModTime().Equal(opened.ModTime()) {
		return nil, 0, errors.New("archive changed while opening")
	}
	manifest, err := readCatalogManifestWithMode(f, before.Size(), verifyArtifacts)
	if err != nil {
		return nil, 0, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, 0, errors.New("archive changed during local inspection")
	}
	return manifest, before.Size(), nil
}
