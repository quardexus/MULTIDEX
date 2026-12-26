// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// signature.go verifies the author signature embedded in a .qbox package. A
// signed package carries a `signature.json` at its root listing the SHA-256 of
// every other file plus an Ed25519 signature by the author's key. Verification
// is content-complete: every file in the archive must be accounted for, so a
// tampered or added file fails even if the manifest is untouched.
package installer

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/qsign"
)

// SignatureFile is the on-disk `signature.json` inside a .qbox package.
type SignatureFile struct {
	Version    int               `json:"version"`
	AuthorName string            `json:"author_name"`
	AuthorKey  string            `json:"author_pubkey"`
	CreatedAt  string            `json:"created_at"`
	Files      map[string]string `json:"files"` // archive path -> sha256 hex
	Signature  string            `json:"signature"`
}

// SignatureName is the reserved entry that holds the signature itself.
const SignatureName = "signature.json"

const (
	signatureSchemaVersion          = 1
	maxSignatureBytes               = MaxSignatureBytes
	maxInstalledManifestBytes       = MaxManifestBytes
	maxDefaultVerifiedBytes   int64 = 100 << 20
)

// ErrVerifiedFileTooLarge lets HTTP callers distinguish a resource-bound
// refusal from a bad digest without disclosing signed package internals.
var ErrVerifiedFileTooLarge = errors.New("verified installed file exceeds the allowed size")

// InstalledSignatureDigest returns a bounded digest of the signature metadata
// from one already-open rooted handle. Frame revision binding can use it
// without reintroducing an unbounded os.ReadFile before verification.
func InstalledSignatureDigest(installDir string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	info, err := os.Lstat(installDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return zero, fmt.Errorf("installed root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return zero, err
	}
	defer root.Close()
	raw, err := readRootRegularFileBounded(root, SignatureName, maxSignatureBytes)
	if err != nil {
		return zero, err
	}
	return sha256.Sum256(raw), nil
}

// DexSignatureDigest returns the digest of the bounded signature metadata in
// a package archive. Compatibility startup uses it to prove that an existing
// installed tree is the exact signed revision archived for that name/version,
// without extracting or executing anything from either source.
func DexSignatureDigest(dexPath string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return zero, fmt.Errorf("preflight .qbox: %w", err)
	}
	reader, err := zip.OpenReader(dexPath)
	if err != nil {
		return zero, fmt.Errorf("open .qbox: %w", err)
	}
	defer reader.Close()
	if err := validateArchiveExpansion(reader.File); err != nil {
		return zero, err
	}
	var signature *zip.File
	for _, file := range reader.File {
		if file.Name != SignatureName {
			continue
		}
		if signature != nil {
			return zero, fmt.Errorf("duplicate %s", SignatureName)
		}
		signature = file
	}
	if signature == nil {
		return zero, os.ErrNotExist
	}
	if signature.FileInfo().IsDir() || signature.UncompressedSize64 > uint64(maxSignatureBytes) {
		return zero, fmt.Errorf("%s is not a bounded regular file", SignatureName)
	}
	stream, err := signature.Open()
	if err != nil {
		return zero, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(stream, maxSignatureBytes+1))
	closeErr := stream.Close()
	if readErr != nil {
		return zero, readErr
	}
	if closeErr != nil {
		return zero, closeErr
	}
	if int64(len(raw)) > maxSignatureBytes || uint64(len(raw)) != signature.UncompressedSize64 {
		return zero, fmt.Errorf("%s exceeds its bounded archive size", SignatureName)
	}
	return sha256.Sum256(raw), nil
}

// SigResult summarizes verification for the caller's trust policy.
type SigResult struct {
	Present     bool   `json:"present"`
	Valid       bool   `json:"valid"`
	AuthorName  string `json:"author_name,omitempty"`
	AuthorKey   string `json:"author_pubkey,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// canonicalPackageMessage builds the exact bytes the author signs. External
// QBOX packagers must produce this exact canonical layout so signatures verify
// in Go. Keep the format stable.
func canonicalPackageMessage(authorName, createdAt string, files map[string]string) []byte {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	// This signed wire domain predates the public .qbox extension. Keeping it
	// stable lets a renamed legacy archive retain its publisher signature.
	b.WriteString("qdex.pkg.signature.v1\n")
	b.WriteString("author=" + authorName + "\n")
	b.WriteString("created_at=" + createdAt + "\n")
	b.WriteString("files\n")
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k + "=" + files[k])
	}
	return []byte(b.String())
}

// VerifySignature reads signature.json (if any) and fully validates the package.
// A package without a signature returns {Present:false} and no error.
func VerifySignature(dexPath string) (SigResult, error) {
	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return SigResult{}, fmt.Errorf("preflight .qbox: %w", err)
	}
	r, err := zip.OpenReader(dexPath)
	if err != nil {
		return SigResult{}, fmt.Errorf("open .qbox: %w", err)
	}
	defer r.Close()
	return verifySignatureArchive(&r.Reader)
}

// VerifySignatureFile validates the same bounded, already-open package that a
// caller will stream. It neither reopens the pathname nor changes the offset.
func VerifySignatureFile(file *os.File) (SigResult, error) {
	if err := preflightZipFile(file); err != nil {
		return SigResult{}, fmt.Errorf("preflight .qbox: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		return SigResult{}, err
	}
	archive, err := zip.NewReader(file, info.Size())
	if err != nil {
		return SigResult{}, fmt.Errorf("open .qbox: %w", err)
	}
	return verifySignatureArchive(archive)
}

func verifySignatureArchive(r *zip.Reader) (SigResult, error) {
	return verifySignatureArchiveCapturingManifest(r, nil, nil)
}

// verifySignatureArchiveCapturingManifest is verifySignatureArchive that also
// keeps the bytes of the attestation carrier (attestation_carrier.go) and of
// the manifest when their targets are not nil. The kept bytes are exactly the
// ones hashed for the files map, so a valid result proves the signature covers
// them.
func verifySignatureArchiveCapturingManifest(r *zip.Reader, carrier, manifest *[]byte) (SigResult, error) {
	if err := validateArchiveExpansion(r.File); err != nil {
		return SigResult{}, err
	}

	var sig *SignatureFile
	actual := make(map[string]string)
	seenPaths := make(map[string]string)
	invalidPathReason := ""
	for _, f := range r.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		isDirectory := strings.HasSuffix(name, "/")
		validatedName := name
		if isDirectory {
			validatedName = strings.TrimSuffix(name, "/")
		}
		if err := validateSignedPath(validatedName); err != nil && invalidPathReason == "" {
			invalidPathReason = fmt.Sprintf("invalid archive path %q: %v", f.Name, err)
		}
		collisionKey := signedPathCollisionKey(validatedName)
		if previous, exists := seenPaths[collisionKey]; exists && invalidPathReason == "" {
			invalidPathReason = fmt.Sprintf("ambiguous archive paths %q and %q", previous, f.Name)
		} else {
			seenPaths[collisionKey] = f.Name
		}
		if isDirectory {
			continue
		}
		if name == SignatureName {
			if sig != nil && invalidPathReason == "" {
				invalidPathReason = "ambiguous archive paths: duplicate signature.json"
			}
			s, err := readSignatureEntry(f)
			if err != nil {
				return SigResult{Present: true}, err
			}
			sig = s
			continue
		}
		if carrier != nil && name == AttestationName && f.UncompressedSize64 <= uint64(maxAttestationFileBytes) {
			raw, digest, err := readZipEntryBounded(f, maxAttestationFileBytes)
			if err != nil {
				return SigResult{}, err
			}
			*carrier = raw
			actual[name] = digest
			continue
		}
		if manifest != nil && name == "manifest.json" && f.UncompressedSize64 <= uint64(MaxManifestBytes) {
			raw, digest, err := readZipEntryBounded(f, MaxManifestBytes)
			if err != nil {
				return SigResult{}, err
			}
			*manifest = raw
			actual[name] = digest
			continue
		}
		digest, err := hashZipEntry(f)
		if err != nil {
			return SigResult{}, err
		}
		actual[name] = digest
	}

	if sig == nil {
		return SigResult{Present: false}, nil
	}

	res := SigResult{Present: true, AuthorName: sig.AuthorName, AuthorKey: sig.AuthorKey}
	if pk, err := qsign.ParsePublic(sig.AuthorKey); err == nil {
		res.Fingerprint = qsign.Fingerprint(pk)
	}
	if invalidPathReason != "" {
		res.Reason = invalidPathReason
		return res, nil
	}
	if reason := validateSignatureSchema(sig); reason != "" {
		res.Reason = reason
		return res, nil
	}

	// Every archived file must be listed with a matching digest, and vice versa.
	if len(actual) != len(sig.Files) {
		res.Reason = fmt.Sprintf("file count mismatch: archive has %d, signature lists %d", len(actual), len(sig.Files))
		return res, nil
	}
	for name, want := range sig.Files {
		got, ok := actual[name]
		if !ok {
			res.Reason = "signed file missing from archive: " + name
			return res, nil
		}
		if !strings.EqualFold(got, want) {
			res.Reason = "digest mismatch for " + name
			return res, nil
		}
	}

	msg := canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files)
	if !qsign.Verify(sig.AuthorKey, msg, sig.Signature) {
		res.Reason = "author signature does not verify"
		return res, nil
	}
	res.Valid = true
	return res, nil
}

// VerifyInstalledIdentity verifies the author identity retained in an
// installed package. Runtime files may be added after installation, so extra
// live files are ignored. Every path named by the signed payload map must,
// however, still be a regular file with exactly the supplier-signed digest.
func VerifyInstalledIdentity(installDir string) (SigResult, error) {
	return verifyInstalledIdentity(installDir, verifyReaders())
}

// VerifyInstalledIdentityBehind is for a check nobody waits for: with all
// readers at work, everything else on the disk took four times as long.
func VerifyInstalledIdentityBehind(installDir string) (SigResult, error) {
	return verifyInstalledIdentity(installDir, 2)
}

func verifyReaders() int { return min(runtime.GOMAXPROCS(0), 8) }

func verifyInstalledIdentity(installDir string, readers int) (SigResult, error) {
	rootInfo, err := os.Lstat(installDir)
	if err != nil {
		return SigResult{}, fmt.Errorf("inspect installed package root: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return SigResult{}, fmt.Errorf("installed package root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return SigResult{}, fmt.Errorf("open installed package root: %w", err)
	}
	defer root.Close()
	return verifyInstalledFiles(root, filepath.Base(filepath.Clean(installDir)), readers)
}

func verifyInstalledIdentityRoot(root *os.Root, expectedAlias string) (SigResult, error) {
	return verifyInstalledFiles(root, expectedAlias, verifyReaders())
}

func verifyInstalledFiles(root *os.Root, expectedAlias string, workers int) (SigResult, error) {
	raw, err := readRootRegularFileBounded(root, SignatureName, maxSignatureBytes)
	if err != nil {
		return SigResult{}, fmt.Errorf("read installed signature: %w", err)
	}
	sig, err := decodeSignature(bytes.NewReader(raw))
	if err != nil {
		return SigResult{Present: true}, fmt.Errorf("parse installed signature: %w", err)
	}
	res := SigResult{Present: true, AuthorName: sig.AuthorName, AuthorKey: sig.AuthorKey}
	if reason := validateSignatureSchema(sig); reason != "" {
		res.Reason = reason
		return res, nil
	}
	pub, err := qsign.ParsePublic(sig.AuthorKey)
	if err != nil {
		res.Reason = "invalid installed author key"
		return res, nil
	}
	res.Fingerprint = qsign.Fingerprint(pub)
	if !qsign.Verify(sig.AuthorKey, canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files), sig.Signature) {
		res.Reason = "installed author signature does not verify"
		return res, nil
	}

	if len(sig.Files) > MaxArchiveEntries-1 {
		res.Reason = "installed signature lists too many files"
		return res, nil
	}
	images, err := rootContainerPaths(root)
	if err != nil {
		return res, err
	}
	names := make([]string, 0, len(sig.Files))
	for name := range sig.Files {
		names = append(names, name)
	}
	sort.Strings(names)

	type fileVerifyOutcome struct {
		size   int64
		reason string
		err    error
	}
	outcomes := make([]fileVerifyOutcome, len(names))
	folders := &signedFolders{opened: map[string]*os.Root{".": root}}
	defer folders.close()
	var totalVerified, totalOrdinary atomic.Uint64
	var stop atomic.Bool

	verifyOne := func(idx int) {
		if stop.Load() {
			return
		}
		name := names[idx]
		want := sig.Files[name]
		got, size, err := folders.hash(filepath.FromSlash(name), int64(payloadFileLimit(images, name)))
		if err != nil {
			if os.IsNotExist(err) {
				outcomes[idx].reason = "signed installed file is missing: " + name
			} else {
				outcomes[idx].err = fmt.Errorf("hash signed installed file %s: %w", name, err)
			}
			stop.Store(true)
			return
		}
		outcomes[idx].size = size
		vTotal := totalVerified.Add(uint64(size))
		if !images[name] && totalOrdinary.Add(uint64(size)) > MaxArchiveExpandedBytes {
			outcomes[idx].err = fmt.Errorf("installed signed payload exceeds %d bytes", MaxArchiveExpandedBytes)
			stop.Store(true)
			return
		}
		if vTotal > MaxContainerExpandedBytes {
			outcomes[idx].err = fmt.Errorf("installed signed payload exceeds %d bytes", MaxContainerExpandedBytes)
			stop.Store(true)
			return
		}
		if !strings.EqualFold(got, want) {
			if name == "manifest.json" {
				outcomes[idx].reason = "installed manifest does not match supplier signature"
			} else {
				outcomes[idx].reason = "signed installed file digest mismatch: " + name
			}
			stop.Store(true)
			return
		}
	}

	if len(names) <= 4 || workers == 1 {
		for i := range names {
			verifyOne(i)
			if stop.Load() {
				break
			}
		}
	} else {
		if workers > len(names) {
			workers = len(names)
		}
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if stop.Load() {
						return
					}
					idx := int(next.Add(1) - 1)
					if idx >= len(names) {
						return
					}
					verifyOne(idx)
				}
			}()
		}
		wg.Wait()
	}

	var verifiedBytes, ordinaryBytes uint64
	for i, name := range names {
		outcome := outcomes[i]
		if outcome.err != nil {
			return res, outcome.err
		}
		if outcome.reason != "" {
			res.Reason = outcome.reason
			return res, nil
		}
		verifiedBytes += uint64(outcome.size)
		if !images[name] {
			ordinaryBytes += uint64(outcome.size)
		}
		if ordinaryBytes > MaxArchiveExpandedBytes {
			return res, fmt.Errorf("installed signed payload exceeds %d bytes", MaxArchiveExpandedBytes)
		}
		if verifiedBytes > MaxContainerExpandedBytes {
			return res, fmt.Errorf("installed signed payload exceeds %d bytes", MaxContainerExpandedBytes)
		}
	}

	_, ok := sig.Files["manifest.json"]
	if !ok {
		res.Reason = "installed signature does not cover manifest.json"
		return res, nil
	}
	manifest, err := readRootRegularFileBounded(root, "manifest.json", maxInstalledManifestBytes)
	if err != nil {
		return res, fmt.Errorf("read installed manifest: %w", err)
	}
	var descriptor struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(manifest, &descriptor); err != nil {
		return res, fmt.Errorf("parse installed manifest: %w", err)
	}
	if descriptor.Name == "" || descriptor.Name != expectedAlias {
		res.Reason = "installed manifest alias does not match its directory"
		return res, nil
	}
	res.Valid = true
	return res, nil
}

// signedFolders opens each folder of a package once for a whole check. Through
// the root every file would open all folders of its path again and again.
type signedFolders struct {
	mu     sync.Mutex
	opened map[string]*os.Root
}

func (f *signedFolders) hash(name string, maxBytes int64) (string, int64, error) {
	if !filepath.IsLocal(name) {
		return "", 0, fmt.Errorf("signed name leaves the package: %s", name)
	}
	f.mu.Lock()
	folder, err := f.openLocked(filepath.Dir(name))
	f.mu.Unlock()
	if err != nil {
		return "", 0, err
	}
	return hashRootRegularFileBounded(folder, filepath.Base(name), maxBytes)
}

func (f *signedFolders) openLocked(name string) (*os.Root, error) {
	if folder := f.opened[name]; folder != nil {
		return folder, nil
	}
	parent, err := f.openLocked(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	folder, err := openPinnedChildRoot(parent, filepath.Base(name)) // refuses a link
	if err != nil {
		return nil, err
	}
	f.opened[name] = folder
	return folder, nil
}

// close leaves the package root to its owner.
func (f *signedFolders) close() {
	for name, folder := range f.opened {
		if name != "." {
			_ = folder.Close()
		}
	}
}

func hashRootRegularFileBounded(root *os.Root, name string, maxBytes int64) (string, int64, error) {
	current := ""
	for _, component := range strings.Split(filepath.ToSlash(name), "/") {
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return "", 0, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", 0, fmt.Errorf("path contains a symbolic link or reparse point: %s", current)
		}
	}
	file, err := root.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxBytes {
		return "", 0, fmt.Errorf("%w: %s is not a bounded regular file", ErrVerifiedFileTooLarge, name)
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, maxBytes+1))
	if err != nil {
		return "", 0, err
	}
	if written != info.Size() || written > maxBytes {
		return "", 0, fmt.Errorf("%w: %s changed size during verification", ErrVerifiedFileTooLarge, name)
	}
	return hex.EncodeToString(hash.Sum(nil)), written, nil
}

// ReadVerifiedInstalledFile returns the exact bytes of one supplier-signed
// installed file. It rejects unsigned extra files and every symlink/reparse
// component, opens beneath an os.Root, and hashes the already-open handle so a
// path swap between verification and serving cannot change the bytes returned.
func ReadVerifiedInstalledFile(installDir, name string) ([]byte, error) {
	return ReadVerifiedInstalledFileBounded(installDir, name, maxDefaultVerifiedBytes)
}

// ReadVerifiedInstalledFileBounded is ReadVerifiedInstalledFile with an
// allocation and response-size ceiling. Both signature.json and the requested
// file are read from already-open handles with a LimitReader backstop, so a
// concurrent growth or path swap cannot escape the bound.
func ReadVerifiedInstalledFileBounded(installDir, name string, maxBytes int64) ([]byte, error) {
	return readVerifiedInstalledFileBounded(installDir, name, maxBytes, nil)
}

// ReadVerifiedInstalledFileBoundedForIdentity additionally binds the opened
// rooted snapshot to the exact protected activation receipt admitted by the
// caller. This prevents a directory replacement between a receipt check and
// root.Open from serving a replacement publisher's bytes under the old app
// origin.
func ReadVerifiedInstalledFileBoundedForIdentity(installDir, name string, maxBytes int64, expectedSignatureDigest [sha256.Size]byte, expectedAuthorKey string) ([]byte, error) {
	if strings.TrimSpace(expectedAuthorKey) == "" {
		return nil, fmt.Errorf("expected installed author identity is missing")
	}
	expectation := &installedFileExpectation{signatureDigest: expectedSignatureDigest, authorKey: expectedAuthorKey}
	return readVerifiedInstalledFileBounded(installDir, name, maxBytes, expectation)
}

type installedFileExpectation struct {
	signatureDigest [sha256.Size]byte
	authorKey       string
}

func readVerifiedInstalledFileBounded(installDir, name string, maxBytes int64, expected *installedFileExpectation) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("invalid verified file size limit")
	}
	canonical := filepath.ToSlash(name)
	if err := validateSignedPath(canonical); err != nil || canonical == SignatureName {
		if err == nil {
			err = fmt.Errorf("reserved signature entry")
		}
		return nil, fmt.Errorf("invalid installed file path %q: %w", name, err)
	}
	rootInfo, err := os.Lstat(installDir)
	if err != nil {
		return nil, fmt.Errorf("inspect installed root: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("installed root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return nil, fmt.Errorf("open installed root: %w", err)
	}
	defer root.Close()
	return readVerifiedInstalledFileRoot(root, canonical, maxBytes, expected)
}

func readVerifiedInstalledFileRoot(root *os.Root, canonical string, maxBytes int64, expected *installedFileExpectation) ([]byte, error) {
	signatureRaw, err := readRootRegularFileBounded(root, SignatureName, maxSignatureBytes)
	if err != nil {
		return nil, fmt.Errorf("read installed signature: %w", err)
	}
	if expected != nil {
		actual := sha256.Sum256(signatureRaw)
		if subtle.ConstantTimeCompare(actual[:], expected.signatureDigest[:]) != 1 {
			return nil, fmt.Errorf("installed signature revision differs from the protected activation receipt")
		}
	}
	sig, err := decodeSignature(bytes.NewReader(signatureRaw))
	if err != nil {
		return nil, fmt.Errorf("parse installed signature: %w", err)
	}
	if reason := validateSignatureSchema(sig); reason != "" {
		return nil, fmt.Errorf("invalid installed signature: %s", reason)
	}
	if expected != nil && subtle.ConstantTimeCompare([]byte(sig.AuthorKey), []byte(expected.authorKey)) != 1 {
		return nil, fmt.Errorf("installed author differs from the protected activation receipt")
	}
	if !qsign.Verify(sig.AuthorKey, canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files), sig.Signature) {
		return nil, fmt.Errorf("installed author signature does not verify")
	}
	want, ok := sig.Files[canonical]
	if !ok {
		return nil, fmt.Errorf("installed file is not supplier-signed: %s", canonical)
	}
	data, err := readRootRegularFileBounded(root, filepath.FromSlash(canonical), maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read signed installed file %s: %w", canonical, err)
	}
	digest := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(digest[:]), want) {
		return nil, fmt.Errorf("signed installed file digest mismatch: %s", canonical)
	}
	return data, nil
}

func readRootRegularFileBounded(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	current := ""
	for _, component := range strings.Split(filepath.ToSlash(name), "/") {
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("path contains a symbolic link or reparse point: %s", current)
		}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path is not a regular file")
	}
	if info.Size() < 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrVerifiedFileTooLarge, name, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %s grew beyond %d bytes", ErrVerifiedFileTooLarge, name, maxBytes)
	}
	return data, nil
}

func readSignatureEntry(f *zip.File) (*SignatureFile, error) {
	if f.UncompressedSize64 > uint64(maxSignatureBytes) {
		return nil, fmt.Errorf("%w: archive %s is %d bytes (limit %d)", ErrVerifiedFileTooLarge, SignatureName, f.UncompressedSize64, maxSignatureBytes)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxSignatureBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxSignatureBytes {
		return nil, fmt.Errorf("%w: archive %s grew beyond %d bytes", ErrVerifiedFileTooLarge, SignatureName, maxSignatureBytes)
	}
	s, err := decodeSignature(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", SignatureName, err)
	}
	return s, nil
}

func decodeSignature(r io.Reader) (*SignatureFile, error) {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var sig SignatureFile
	if err := decoder.Decode(&sig); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return &sig, nil
}

func validateSignatureSchema(sig *SignatureFile) string {
	if sig.Version != signatureSchemaVersion {
		return fmt.Sprintf("unsupported signature schema version %d", sig.Version)
	}
	if strings.TrimSpace(sig.AuthorName) == "" {
		return "signature schema missing author_name"
	}
	// The author name is interpolated into the canonical signed message as its
	// own "author=<name>" line; a name carrying the framing bytes could restate
	// later fields inside that line.
	if err := rejectCanonicalSeparators("author_name", sig.AuthorName); err != nil {
		return fmt.Sprintf("invalid author_name: %v", err)
	}
	if strings.TrimSpace(sig.AuthorKey) == "" {
		return "signature schema missing author_pubkey"
	}
	if _, err := qsign.ParsePublic(sig.AuthorKey); err != nil {
		return fmt.Sprintf("invalid author_pubkey: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, sig.CreatedAt); err != nil {
		return "signature schema has invalid created_at"
	}
	if len(sig.Files) == 0 {
		return "signature schema has no signed files"
	}
	if len(sig.Files) > MaxArchiveEntries-1 {
		return fmt.Sprintf("signature schema lists too many files: %d", len(sig.Files))
	}
	if strings.TrimSpace(sig.Signature) == "" {
		return "signature schema missing signature"
	}

	seen := make(map[string]string, len(sig.Files))
	for name, digest := range sig.Files {
		if err := validateSignedPath(name); err != nil {
			return fmt.Sprintf("invalid signed path %q: %v", name, err)
		}
		if strings.EqualFold(name, SignatureName) {
			return fmt.Sprintf("invalid signed path %q: reserved signature entry", name)
		}
		collisionKey := signedPathCollisionKey(name)
		if previous, exists := seen[collisionKey]; exists {
			return fmt.Sprintf("ambiguous signed paths %q and %q", previous, name)
		}
		seen[collisionKey] = name
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size {
			return fmt.Sprintf("invalid SHA-256 digest for signed path %q", name)
		}
	}
	return ""
}

func validateSignedPath(name string) error {
	if name == "" {
		return fmt.Errorf("empty path")
	}
	if strings.Contains(name, "\\") {
		return fmt.Errorf("backslash separator is not canonical")
	}
	// canonicalPackageMessage serializes the signed file map as "path=digest"
	// entries joined by newlines. A path carrying either separator would make
	// that serialization non-injective: two different file maps could produce
	// byte-identical signed messages, letting one genuine publisher signature
	// validate a package whose files were merged away. Refuse the separators so
	// the signed message stays a faithful description of the file set.
	if err := rejectCanonicalSeparators("path", name); err != nil {
		return err
	}
	if path.IsAbs(name) || path.Clean(name) != name || name == "." {
		return fmt.Errorf("path must be relative and normalized")
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || component == "." || component == ".." {
			return fmt.Errorf("path contains an empty or relative component")
		}
		if strings.TrimRight(component, ". ") != component {
			return fmt.Errorf("path component has an ambiguous trailing dot or space")
		}
		if strings.Contains(component, ":") {
			return fmt.Errorf("path component contains a platform-specific separator")
		}
		if windowsReservedPathComponent(component) {
			return fmt.Errorf("path component is a reserved Windows device name")
		}
	}
	return nil
}

// rejectCanonicalSeparators refuses the two bytes canonicalPackageMessage uses
// as structure ('=' between a path and its digest, '\n' between entries) plus
// every other control byte, so no signed field can smuggle framing into the
// message it is supposed to be described by.
func rejectCanonicalSeparators(what, value string) error {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '=' {
			return fmt.Errorf("%s contains the canonical field separator '='", what)
		}
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("%s contains a control byte 0x%02x", what, c)
		}
	}
	return nil
}

func windowsReservedPathComponent(component string) bool {
	stem := component
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.ToUpper(strings.TrimRight(stem, " ."))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return true
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9' {
		return true
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		suffix := strings.TrimPrefix(strings.TrimPrefix(stem, "COM"), "LPT")
		return suffix == "¹" || suffix == "²" || suffix == "³"
	}
	return false
}

func signedPathCollisionKey(name string) string {
	return strings.ToLower(strings.TrimRight(name, ". "))
}

// readZipEntryBounded returns a small entry's bytes and their SHA-256 hex.
func readZipEntryBounded(f *zip.File, maxBytes int64) ([]byte, string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > maxBytes || uint64(len(raw)) != f.UncompressedSize64 {
		return nil, "", fmt.Errorf("archive entry %q expanded size changed while hashing", f.Name)
	}
	digest := sha256.Sum256(raw)
	return raw, hex.EncodeToString(digest[:]), nil
}

func hashZipEntry(f *zip.File) (string, error) {
	if f.UncompressedSize64 > MaxContainerImageBytes {
		return "", fmt.Errorf("archive entry %q exceeds %d bytes", f.Name, MaxContainerImageBytes)
	}
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	h := sha256.New()
	written, err := io.Copy(h, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
	if err != nil {
		return "", err
	}
	if uint64(written) != f.UncompressedSize64 {
		return "", fmt.Errorf("archive entry %q expanded size changed while hashing", f.Name)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
