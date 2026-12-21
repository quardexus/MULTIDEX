// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// attestation_carrier.go carries the publisher attestation inside a package:
// a compact EdDSA JWS statement signed by Quardexus ID (IAM) binding the
// package's author key to an account.
// This file only moves the token and proves it is covered by the package
// signature; whether the token is genuine is decided by the host, which holds
// the attestation keys built into Multidex.
//
// Why an extra signed file and not a member of signature.json: every verifier
// released so far decodes signature.json with DisallowUnknownFields and refuses
// any schema version but 1, so a new member or a version 2 would make those
// releases refuse the package. An extra file listed in the files map is an
// ordinary signed payload file to them: the archive stays content-complete,
// the installed copy keeps verifying, and nothing reads it. QBOX2 is the
// exception: its verifier (dexus qdex.VerifyPackageArtifacts) refuses any file
// the manifest does not declare as an artifact, so the signer never adds the
// file to a QBOX2 package (see AttachesAttestation).
package installer

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/qsign"
)

// AttestationName is the reserved package entry carrying the attestation.
const AttestationName = "publisher-attestation.json"

// QBOX2AttestationExtension is the namespaced package.extensions entry carrying
// the Quardexus ID attestation inside a QBOX 2.0 manifest.json.
const QBOX2AttestationExtension = "multidex.publisher-attestation"

const (
	attestationFileVersion = 1
	// maxAttestationFileBytes bounds the carrier; a token is under 1 KiB.
	maxAttestationFileBytes int64 = 16 << 10
	// MaxAttestationTokenBytes bounds one compact JWS.
	MaxAttestationTokenBytes = 8 << 10
)

type attestationFile struct {
	Version     int    `json:"version"`
	Attestation string `json:"attestation"`
}

// EncodeAttestationExtension returns compact JSON for package.extensions in QBOX 2.0.
func EncodeAttestationExtension(token string) (json.RawMessage, error) {
	if err := checkAttestationTokenShape(token); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(attestationFile{Version: attestationFileVersion, Attestation: token})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// EncodeAttestationFile returns the bytes of the carrier for one compact JWS.
func EncodeAttestationFile(token string) ([]byte, error) {
	if err := checkAttestationTokenShape(token); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(attestationFile{Version: attestationFileVersion, Attestation: token}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// DecodeAttestationFile returns the compact JWS a carrier holds. Members a
// later version may add are ignored; the version and the token are required.
func DecodeAttestationFile(raw []byte) (string, error) {
	if int64(len(raw)) > maxAttestationFileBytes {
		return "", fmt.Errorf("%s is larger than %d bytes", AttestationName, maxAttestationFileBytes)
	}
	var file attestationFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&file); err != nil {
		return "", fmt.Errorf("parse %s: %w", AttestationName, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("%s must hold one JSON object", AttestationName)
	}
	if file.Version != attestationFileVersion {
		return "", fmt.Errorf("unsupported %s version %d", AttestationName, file.Version)
	}
	if err := checkAttestationTokenShape(file.Attestation); err != nil {
		return "", err
	}
	return file.Attestation, nil
}

// checkAttestationTokenShape accepts one compact JWS: three base64url parts,
// nothing else. The host verifies the content.
func checkAttestationTokenShape(token string) error {
	if token == "" || len(token) > MaxAttestationTokenBytes {
		return fmt.Errorf("attestation must be a compact JWS of at most %d bytes", MaxAttestationTokenBytes)
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return errors.New("attestation is not a compact JWS")
		}
	}
	if strings.Count(token, ".") != 2 {
		return errors.New("attestation is not a compact JWS")
	}
	return nil
}

func manifestFormatKind(raw []byte) (isV1, isV2 bool, err error) {
	var manifest struct {
		FormatVersion string          `json:"format_version"`
		Package       json.RawMessage `json:"package"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false, false, fmt.Errorf("parse manifest.json: %w", err)
	}
	pkg := strings.TrimSpace(string(manifest.Package))
	if (manifest.FormatVersion == "" || manifest.FormatVersion == "1.0") && (pkg == "" || pkg == "null") {
		return true, false, nil
	}
	if manifest.FormatVersion == "2.0" && strings.HasPrefix(pkg, "{") {
		var pkgObj map[string]json.RawMessage
		if err := json.Unmarshal(manifest.Package, &pkgObj); err == nil && pkgObj != nil {
			return false, true, nil
		}
	}
	return false, false, nil
}

func decodeManifestAttestationExtension(manifestRaw []byte) string {
	if len(manifestRaw) == 0 {
		return ""
	}
	var manifest struct {
		FormatVersion string `json:"format_version"`
		Package       *struct {
			Extensions map[string]json.RawMessage `json:"extensions"`
		} `json:"package"`
	}
	if json.Unmarshal(manifestRaw, &manifest) != nil || manifest.FormatVersion != "2.0" || manifest.Package == nil {
		return ""
	}
	ext, ok := manifest.Package.Extensions[QBOX2AttestationExtension]
	if !ok || len(ext) == 0 {
		return ""
	}
	token, err := DecodeAttestationFile(ext)
	if err != nil {
		return ""
	}
	return token
}

// settleQBOX2ManifestAttestation writes or removes package.extensions[QBOX2AttestationExtension]
// in manifestPath without dropping unrelated manifest fields. It returns whether
// the file already held or now holds the requested token, and the original bytes
// if the file was rewritten (so signing failure can restore it).
func settleQBOX2ManifestAttestation(manifestPath, token string) (attached bool, changed bool, original []byte, err error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return false, false, nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, false, nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	pkgRaw, hasPkg := doc["package"]
	if !hasPkg {
		return false, false, nil, nil
	}
	var pkg map[string]json.RawMessage
	if err := json.Unmarshal(pkgRaw, &pkg); err != nil || pkg == nil {
		return false, false, nil, nil
	}
	var exts map[string]json.RawMessage
	if extRaw, hasExt := pkg["extensions"]; hasExt && strings.TrimSpace(string(extRaw)) != "" && strings.TrimSpace(string(extRaw)) != "null" {
		if err := json.Unmarshal(extRaw, &exts); err != nil || exts == nil {
			return false, false, nil, fmt.Errorf("parse manifest package.extensions: %w", err)
		}
	}
	existingToken := ""
	existingRaw, hadEntry := exts[QBOX2AttestationExtension]
	if hadEntry {
		if decoded, decErr := DecodeAttestationFile(existingRaw); decErr == nil {
			existingToken = decoded
		}
	}
	if token == "" {
		if !hadEntry {
			return false, false, nil, nil
		}
		delete(exts, QBOX2AttestationExtension)
		if len(exts) == 0 {
			delete(pkg, "extensions")
		} else {
			extBytes, err := json.Marshal(exts)
			if err != nil {
				return false, false, nil, err
			}
			pkg["extensions"] = extBytes
		}
	} else {
		if hadEntry && existingToken == token {
			return true, false, nil, nil
		}
		extBytes, err := EncodeAttestationExtension(token)
		if err != nil {
			return false, false, nil, err
		}
		if exts == nil {
			exts = make(map[string]json.RawMessage, 1)
		}
		exts[QBOX2AttestationExtension] = extBytes
		encodedExts, err := json.Marshal(exts)
		if err != nil {
			return false, false, nil, err
		}
		pkg["extensions"] = encodedExts
	}
	encodedPkg, err := json.Marshal(pkg)
	if err != nil {
		return false, false, nil, err
	}
	doc["package"] = encodedPkg
	updated, err := json.Marshal(doc)
	if err != nil {
		return false, false, nil, err
	}
	if err := os.WriteFile(manifestPath, updated, 0o644); err != nil {
		return false, false, nil, fmt.Errorf("update manifest.json attestation: %w", err)
	}
	return token != "", true, raw, nil
}

// AttachesAttestation reports whether a package built from dir can carry the
// attestation: QBOX1 (format 1.0 or unset, via publisher-attestation.json) and
// QBOX2 (format 2.0 with a package object, via package.extensions).
func AttachesAttestation(dir string) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return false, err
	}
	isV1, isV2, err := manifestFormatKind(raw)
	if err != nil {
		return false, err
	}
	return isV1 || isV2, nil
}

// SignDirWithAttestation signs dir like SignDir after settling the reserved
// carrier: a carrier already in dir (an edited package of another publisher,
// a planted file) is removed, and the given token is written as
// publisher-attestation.json for QBOX1 or as package.extensions for QBOX2.
// attached reports whether the package carries it.
func SignDirWithAttestation(dir, authorName string, priv ed25519.PrivateKey, token string) (attached bool, err error) {
	if len(priv) == 0 {
		return false, errors.New("signing key is unavailable")
	}
	carrier := filepath.Join(dir, AttestationName)
	if info, statErr := os.Lstat(carrier); statErr == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("%s in the package tree is not a regular file", AttestationName)
		}
		if err := os.Remove(carrier); err != nil {
			return false, fmt.Errorf("remove the previous %s: %w", AttestationName, err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, statErr
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	manifestRaw, readErr := os.ReadFile(manifestPath)
	if readErr != nil {
		if token != "" {
			return false, readErr
		}
		if err := SignDir(dir, authorName, priv); err != nil {
			return false, err
		}
		return false, nil
	}
	isV1, isV2, fmtErr := manifestFormatKind(manifestRaw)
	if fmtErr != nil {
		if token != "" {
			return false, fmtErr
		}
		if err := SignDir(dir, authorName, priv); err != nil {
			return false, err
		}
		return false, nil
	}
	var originalManifest []byte
	manifestChanged := false
	wroteCarrier := false
	if isV2 {
		attached, manifestChanged, originalManifest, err = settleQBOX2ManifestAttestation(manifestPath, token)
		if err != nil {
			return false, err
		}
	} else if token != "" && isV1 {
		raw, err := EncodeAttestationFile(token)
		if err != nil {
			return false, err
		}
		if err := os.WriteFile(carrier, raw, 0o644); err != nil {
			return false, fmt.Errorf("write %s: %w", AttestationName, err)
		}
		attached = true
		wroteCarrier = true
	}
	if err := SignDir(dir, authorName, priv); err != nil {
		if wroteCarrier {
			_ = os.Remove(carrier)
		}
		if manifestChanged {
			_ = os.WriteFile(manifestPath, originalManifest, 0o644)
		}
		return false, err
	}
	return attached, nil
}

// PackSignedWithAttestation is PackSigned with the attestation carrier settled
// first (SignDirWithAttestation). The self-check also proves that a carried
// token is covered by the package signature.
func PackSignedWithAttestation(srcDir, outPath, authorName string, priv ed25519.PrivateKey, token string) (SigResult, bool, error) {
	attached, err := SignDirWithAttestation(srcDir, authorName, priv, token)
	if err != nil {
		return SigResult{}, false, err
	}
	if err := PackDir(srcDir, outPath); err != nil {
		return SigResult{}, false, err
	}
	res, carried, err := VerifySignatureAndAttestation(outPath)
	if err != nil {
		return res, false, fmt.Errorf("self-verify: %w", err)
	}
	if !res.Present || !res.Valid {
		return res, false, fmt.Errorf("self-verify failed: %s", res.Reason)
	}
	if attached && carried != token {
		return res, false, errors.New("self-verify: the package does not carry the attestation it was signed with")
	}
	return res, attached, nil
}

// VerifySignatureAndAttestation verifies the package like VerifySignature and
// also returns the attestation token it carries, read from the same verified
// archive pass. The token is "" when the package carries none, its signature
// is invalid, or the carrier cannot be decoded: a carrier never makes an
// otherwise valid package fail.
func VerifySignatureAndAttestation(dexPath string) (SigResult, string, error) {
	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return SigResult{}, "", fmt.Errorf("preflight .qbox: %w", err)
	}
	r, err := zip.OpenReader(dexPath)
	if err != nil {
		return SigResult{}, "", fmt.Errorf("open .qbox: %w", err)
	}
	defer r.Close()
	var carrier, manifestBytes []byte
	res, err := verifySignatureArchiveCapturingManifest(&r.Reader, &carrier, &manifestBytes)
	if err != nil || !res.Present || !res.Valid {
		return res, "", err
	}
	if carrier != nil {
		token, decodeErr := DecodeAttestationFile(carrier)
		if decodeErr != nil {
			return res, "", nil
		}
		return res, token, nil
	}
	return res, decodeManifestAttestationExtension(manifestBytes), nil
}

// ReadPackageAttestation returns the attestation token a package carries,
// after checking that its signature.json names expectedAuthorKey, that the
// signature verifies and that it covers the carrier's exact bytes. The other
// entries are not hashed again: callers use it on a package they verified
// already, such as an install snapshot. "" means the package carries none.
func ReadPackageAttestation(dexPath, expectedAuthorKey string) (string, error) {
	if strings.TrimSpace(expectedAuthorKey) == "" {
		return "", errors.New("expected package author identity is missing")
	}
	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return "", fmt.Errorf("preflight .qbox: %w", err)
	}
	reader, err := zip.OpenReader(dexPath)
	if err != nil {
		return "", fmt.Errorf("open .qbox: %w", err)
	}
	defer reader.Close()
	if err := validateArchiveExpansion(reader.File); err != nil {
		return "", err
	}
	var signatureEntry, carrierEntry, manifestEntry *zip.File
	for _, file := range reader.File {
		switch {
		case file.Name == SignatureName:
			if signatureEntry != nil {
				return "", fmt.Errorf("duplicate %s", SignatureName)
			}
			signatureEntry = file
		case strings.EqualFold(strings.ReplaceAll(file.Name, "\\", "/"), AttestationName):
			if carrierEntry != nil || file.Name != AttestationName {
				return "", fmt.Errorf("ambiguous %s entries", AttestationName)
			}
			carrierEntry = file
		case file.Name == "manifest.json":
			if manifestEntry != nil {
				return "", errors.New("duplicate manifest.json")
			}
			manifestEntry = file
		}
	}
	if carrierEntry == nil && manifestEntry == nil {
		return "", nil
	}
	if signatureEntry == nil {
		if carrierEntry != nil {
			return "", fmt.Errorf("%s is not covered by a package signature", AttestationName)
		}
		return "", nil
	}
	sig, err := readSignatureEntry(signatureEntry)
	if err != nil {
		return "", err
	}
	if reason := validateSignatureSchema(sig); reason != "" {
		return "", fmt.Errorf("invalid package signature: %s", reason)
	}
	if sig.AuthorKey != expectedAuthorKey {
		return "", errors.New("package author differs from the verified signature")
	}
	if !qsign.Verify(sig.AuthorKey, canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files), sig.Signature) {
		return "", errors.New("package author signature does not verify")
	}
	if carrierEntry == nil {
		want, carried := sig.Files["manifest.json"]
		if !carried || manifestEntry.UncompressedSize64 > uint64(MaxManifestBytes) {
			return "", nil
		}
		raw, digest, err := readZipEntryBounded(manifestEntry, MaxManifestBytes)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(digest, want) {
			return "", errors.New("manifest.json does not match the package signature")
		}
		return decodeManifestAttestationExtension(raw), nil
	}
	want, carried := sig.Files[AttestationName]
	if !carried {
		return "", fmt.Errorf("%s is not covered by the package signature", AttestationName)
	}
	if carrierEntry.UncompressedSize64 > uint64(maxAttestationFileBytes) {
		return "", fmt.Errorf("%s is larger than %d bytes", AttestationName, maxAttestationFileBytes)
	}
	raw, digest, err := readZipEntryBounded(carrierEntry, maxAttestationFileBytes)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(digest, want) {
		return "", fmt.Errorf("%s does not match the package signature", AttestationName)
	}
	token, err := DecodeAttestationFile(raw)
	if err != nil {
		return "", nil
	}
	return token, nil
}

// ReadInstalledAttestation returns the attestation token an installed package
// carries, bound to the protected activation receipt: the signature revision
// and the author key the host admitted. "" means the package carries none.
func ReadInstalledAttestation(installDir string, expectedSignatureDigest [sha256.Size]byte, expectedAuthorKey string) (string, error) {
	if strings.TrimSpace(expectedAuthorKey) == "" {
		return "", errors.New("expected installed author identity is missing")
	}
	rootInfo, err := os.Lstat(installDir)
	if err != nil {
		return "", fmt.Errorf("inspect installed root: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("installed root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return "", fmt.Errorf("open installed root: %w", err)
	}
	defer root.Close()
	signatureRaw, err := readRootRegularFileBounded(root, SignatureName, maxSignatureBytes)
	if err != nil {
		return "", fmt.Errorf("read installed signature: %w", err)
	}
	actual := sha256.Sum256(signatureRaw)
	if !bytes.Equal(actual[:], expectedSignatureDigest[:]) {
		return "", errors.New("installed signature revision differs from the protected activation receipt")
	}
	sig, err := decodeSignature(bytes.NewReader(signatureRaw))
	if err != nil {
		return "", fmt.Errorf("parse installed signature: %w", err)
	}
	if reason := validateSignatureSchema(sig); reason != "" {
		return "", fmt.Errorf("invalid installed signature: %s", reason)
	}
	if sig.AuthorKey != expectedAuthorKey {
		return "", errors.New("installed author differs from the protected activation receipt")
	}
	if !qsign.Verify(sig.AuthorKey, canonicalPackageMessage(sig.AuthorName, sig.CreatedAt, sig.Files), sig.Signature) {
		return "", errors.New("installed author signature does not verify")
	}
	want, carried := sig.Files[AttestationName]
	if !carried {
		wantManifest, hasManifest := sig.Files["manifest.json"]
		if !hasManifest {
			return "", nil
		}
		manifestRaw, err := readRootRegularFileBounded(root, "manifest.json", MaxManifestBytes)
		if err != nil {
			return "", nil
		}
		digest := sha256.Sum256(manifestRaw)
		if !strings.EqualFold(hex.EncodeToString(digest[:]), wantManifest) {
			return "", errors.New("installed manifest.json does not match the supplier signature")
		}
		return decodeManifestAttestationExtension(manifestRaw), nil
	}
	raw, err := readRootRegularFileBounded(root, AttestationName, maxAttestationFileBytes)
	if err != nil {
		return "", fmt.Errorf("read installed %s: %w", AttestationName, err)
	}
	digest := sha256.Sum256(raw)
	if !strings.EqualFold(hex.EncodeToString(digest[:]), want) {
		return "", fmt.Errorf("installed %s does not match the supplier signature", AttestationName)
	}
	token, err := DecodeAttestationFile(raw)
	if err != nil {
		return "", nil
	}
	return token, nil
}
