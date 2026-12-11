// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/qsign"
)

// InstalledPackageSnapshot is a private .qbox reconstructed from exactly the
// supplier-signed payload of one installed app. Runtime-created extra files are
// deliberately absent.
type InstalledPackageSnapshot struct {
	Path      string
	SHA256    string
	Signature SigResult
}

// SnapshotVerifiedInstalledPackage reconstructs a .qbox from one rooted view of
// an installed package. The signature metadata must match the protected
// activation receipt, every signed file is read through os.Root without a
// symlink/reparse component and rehashed while being written, and the finished
// archive passes the ordinary full package verifier before it is returned.
// The caller owns Snapshot.Path and must remove it when it is no longer needed.
func SnapshotVerifiedInstalledPackage(installDir, snapshotDir string, expectedSignatureDigest [sha256.Size]byte, expectedAuthorKey, expectedFingerprint string) (snapshot InstalledPackageSnapshot, err error) {
	if strings.TrimSpace(expectedAuthorKey) == "" || strings.TrimSpace(expectedFingerprint) == "" {
		return snapshot, fmt.Errorf("expected installed publisher identity is incomplete")
	}
	rootInfo, err := os.Lstat(installDir)
	if err != nil {
		return snapshot, fmt.Errorf("inspect installed package root: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return snapshot, fmt.Errorf("installed package root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return snapshot, fmt.Errorf("open installed package root: %w", err)
	}
	defer root.Close()

	signatureRaw, err := readRootRegularFileBounded(root, SignatureName, maxSignatureBytes)
	if err != nil {
		return snapshot, fmt.Errorf("read installed signature: %w", err)
	}
	actualSignatureDigest := sha256.Sum256(signatureRaw)
	if subtle.ConstantTimeCompare(actualSignatureDigest[:], expectedSignatureDigest[:]) != 1 {
		return snapshot, fmt.Errorf("installed signature revision differs from the protected activation receipt")
	}
	sig, err := decodeSignature(bytes.NewReader(signatureRaw))
	if err != nil {
		return snapshot, fmt.Errorf("parse installed signature: %w", err)
	}
	if reason := validateSignatureSchema(sig); reason != "" {
		return snapshot, fmt.Errorf("invalid installed signature: %s", reason)
	}
	publicKey, err := qsign.ParsePublic(sig.AuthorKey)
	if err != nil {
		return snapshot, fmt.Errorf("invalid installed author key")
	}
	identity := SigResult{
		Present: true, AuthorName: sig.AuthorName, AuthorKey: sig.AuthorKey,
		Fingerprint: qsign.Fingerprint(publicKey),
	}
	if subtle.ConstantTimeCompare([]byte(identity.AuthorKey), []byte(expectedAuthorKey)) != 1 ||
		subtle.ConstantTimeCompare([]byte(identity.Fingerprint), []byte(expectedFingerprint)) != 1 {
		return snapshot, fmt.Errorf("installed publisher differs from the protected activation receipt")
	}
	if !qsign.Verify(sig.AuthorKey, canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files), sig.Signature) {
		return snapshot, fmt.Errorf("installed author signature does not verify")
	}

	manifestDigest, ok := sig.Files["manifest.json"]
	if !ok {
		return snapshot, fmt.Errorf("installed signature does not cover manifest.json")
	}
	manifestRaw, err := readRootRegularFileBounded(root, "manifest.json", maxInstalledManifestBytes)
	if err != nil {
		return snapshot, fmt.Errorf("read installed manifest: %w", err)
	}
	manifestHash := sha256.Sum256(manifestRaw)
	if !strings.EqualFold(hex.EncodeToString(manifestHash[:]), manifestDigest) {
		return snapshot, fmt.Errorf("installed manifest does not match supplier signature")
	}
	var descriptor struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(manifestRaw, &descriptor); err != nil {
		return snapshot, fmt.Errorf("parse installed manifest: %w", err)
	}
	if descriptor.Name == "" || descriptor.Name != filepath.Base(filepath.Clean(installDir)) {
		return snapshot, fmt.Errorf("installed manifest alias does not match its directory")
	}
	images, err := containerPathsFromManifest(manifestRaw)
	if err != nil {
		return snapshot, err
	}

	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		return snapshot, fmt.Errorf("create installed snapshot directory: %w", err)
	}
	snapshotDirInfo, err := os.Lstat(snapshotDir)
	if err != nil || !snapshotDirInfo.IsDir() || snapshotDirInfo.Mode()&os.ModeSymlink != 0 {
		return snapshot, fmt.Errorf("installed snapshot directory is not a real directory")
	}
	if err := os.Chmod(snapshotDir, 0o700); err != nil {
		return snapshot, fmt.Errorf("protect installed snapshot directory: %w", err)
	}
	temp, err := os.CreateTemp(snapshotDir, ".installed-package-*.qbox")
	if err != nil {
		return snapshot, err
	}
	path := temp.Name()
	succeeded := false
	defer func() {
		if !succeeded {
			_ = temp.Close()
			_ = os.Remove(path)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return snapshot, err
	}

	archiveHash := sha256.New()
	bounded := &installedSnapshotArchiveWriter{dst: temp, hash: archiveHash, limit: MaxDexArchiveBytes}
	zw := zip.NewWriter(bounded)
	paths := make([]string, 0, len(sig.Files))
	for name := range sig.Files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	var expanded, ordinary uint64
	for _, name := range paths {
		file, size, openErr := openRootSnapshotFile(root, filepath.FromSlash(name), int64(payloadFileLimit(images, name)))
		if openErr != nil {
			_ = zw.Close()
			return snapshot, fmt.Errorf("read signed installed file %s: %w", name, openErr)
		}
		if !images[name] {
			ordinary += uint64(size)
		}
		if ordinary > MaxArchiveExpandedBytes {
			_ = file.Close()
			_ = zw.Close()
			return snapshot, fmt.Errorf("installed signed payload exceeds %d bytes", MaxArchiveExpandedBytes)
		}
		if ^uint64(0)-expanded < uint64(size) || expanded+uint64(size) > MaxContainerExpandedBytes {
			_ = file.Close()
			_ = zw.Close()
			return snapshot, fmt.Errorf("installed signed payload exceeds %d bytes", MaxContainerExpandedBytes)
		}
		expanded += uint64(size)
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			_ = zw.Close()
			return snapshot, statErr
		}
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(info.Mode().Perm())
		entry, createErr := zw.CreateHeader(header)
		if createErr != nil {
			_ = file.Close()
			_ = zw.Close()
			return snapshot, createErr
		}
		fileHash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(entry, fileHash), io.LimitReader(file, size+1))
		closeErr := file.Close()
		if copyErr != nil {
			_ = zw.Close()
			return snapshot, copyErr
		}
		if closeErr != nil {
			_ = zw.Close()
			return snapshot, closeErr
		}
		if written != size {
			_ = zw.Close()
			return snapshot, fmt.Errorf("signed installed file %s changed size while snapshotting", name)
		}
		if !strings.EqualFold(hex.EncodeToString(fileHash.Sum(nil)), sig.Files[name]) {
			_ = zw.Close()
			return snapshot, fmt.Errorf("signed installed file digest mismatch: %s", name)
		}
	}
	if ordinary+uint64(len(signatureRaw)) > MaxArchiveExpandedBytes {
		_ = zw.Close()
		return snapshot, fmt.Errorf("installed signed payload exceeds %d bytes", MaxArchiveExpandedBytes)
	}
	if ^uint64(0)-expanded < uint64(len(signatureRaw)) || expanded+uint64(len(signatureRaw)) > MaxContainerExpandedBytes {
		_ = zw.Close()
		return snapshot, fmt.Errorf("installed signed payload exceeds %d bytes", MaxContainerExpandedBytes)
	}
	signatureEntry, err := zw.CreateHeader(&zip.FileHeader{Name: SignatureName, Method: zip.Deflate})
	if err != nil {
		_ = zw.Close()
		return snapshot, err
	}
	if _, err := signatureEntry.Write(signatureRaw); err != nil {
		_ = zw.Close()
		return snapshot, err
	}
	if err := zw.Close(); err != nil {
		return snapshot, err
	}
	if err := temp.Sync(); err != nil {
		return snapshot, err
	}
	if err := temp.Close(); err != nil {
		return snapshot, err
	}

	verified, err := VerifySignature(path)
	if err != nil {
		return snapshot, fmt.Errorf("verify installed package snapshot: %w", err)
	}
	if !verified.Present || !verified.Valid {
		return snapshot, fmt.Errorf("verify installed package snapshot: %s", verified.Reason)
	}
	if subtle.ConstantTimeCompare([]byte(verified.AuthorKey), []byte(expectedAuthorKey)) != 1 ||
		subtle.ConstantTimeCompare([]byte(verified.Fingerprint), []byte(expectedFingerprint)) != 1 {
		return snapshot, fmt.Errorf("installed package snapshot publisher changed during verification")
	}
	var format struct {
		FormatVersion string `json:"format_version"`
	}
	if err := json.Unmarshal(manifestRaw, &format); err != nil {
		return snapshot, err
	}
	if format.FormatVersion == "2.0" {
		if _, err := VerifyPackageContract(nil, path); err != nil {
			return snapshot, fmt.Errorf("verify installed QBOX2 contract: %w", err)
		}
	}
	snapshot = InstalledPackageSnapshot{
		Path: path, SHA256: hex.EncodeToString(archiveHash.Sum(nil)), Signature: verified,
	}
	succeeded = true
	return snapshot, nil
}

type installedSnapshotArchiveWriter struct {
	dst   io.Writer
	hash  hash.Hash
	limit int64
	size  int64
}

func (w *installedSnapshotArchiveWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-w.size {
		return 0, fmt.Errorf("installed package snapshot exceeds %d bytes", w.limit)
	}
	n, err := w.dst.Write(p)
	if n > 0 {
		_, _ = w.hash.Write(p[:n])
		w.size += int64(n)
	}
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}

func openRootSnapshotFile(root *os.Root, name string, maxBytes int64) (*os.File, int64, error) {
	current := ""
	for _, component := range strings.Split(filepath.ToSlash(name), "/") {
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return nil, 0, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, 0, fmt.Errorf("path contains a symbolic link or reparse point: %s", current)
		}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxBytes {
		_ = file.Close()
		return nil, 0, fmt.Errorf("%w: %s is not a bounded regular file", ErrVerifiedFileTooLarge, name)
	}
	return file, info.Size(), nil
}
