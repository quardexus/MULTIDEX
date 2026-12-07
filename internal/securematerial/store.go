// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// RootDirectoryEnv selects the portable security root prepared by the host.
// The stored secrets stay sealed (see keystore.go); this only changes where
// their files and related authority files live.
const RootDirectoryEnv = "MULTIDEX_SECURITY_DIRECTORY"

const portableInstallationDirectoryName = "install-v1-portable"

type envelope struct {
	Version   int    `json:"version"`
	Protected string `json:"protected"`
}

func InstallationDir(userRoot, baseDir string) (string, error) {
	if portableRoot := strings.TrimSpace(os.Getenv(RootDirectoryEnv)); portableRoot != "" &&
		filepath.IsAbs(portableRoot) && PathsEqual(userRoot, portableRoot) {
		return PortableInstallationDir(userRoot)
	}
	canonical, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve installation directory: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(canonical); resolveErr == nil {
		canonical = resolved
	}
	canonical = filepath.Clean(canonical)
	if runtime.GOOS == "windows" {
		canonical = strings.ToLower(canonical)
	}
	digest := sha256.Sum256([]byte("multidex-install-security-v1\x00" + canonical))
	return filepath.Join(userRoot, fmt.Sprintf("install-v1-%x", digest[:16])), nil
}

// PortableInstallationDir is stable when the installation directory is moved,
// renamed, or mounted under another drive letter. The portable security root
// already belongs to exactly one multistor tree, so hashing its absolute path
// would only strand state after a legitimate move.
func PortableInstallationDir(portableRoot string) (string, error) {
	if strings.TrimSpace(portableRoot) == "" || !filepath.IsAbs(portableRoot) {
		return "", errors.New("portable security root must be non-empty and absolute")
	}
	return filepath.Join(filepath.Clean(portableRoot), portableInstallationDirectoryName), nil
}

func DefaultDir() (string, error) {
	if portable := strings.TrimSpace(os.Getenv(RootDirectoryEnv)); portable != "" {
		if !filepath.IsAbs(portable) {
			return "", fmt.Errorf("%s must be an absolute path", RootDirectoryEnv)
		}
		return filepath.Clean(portable), nil
	}
	return LegacyDefaultDir()
}

// LegacyDefaultDir returns the pre-portable per-user location. New production
// processes set RootDirectoryEnv and use DefaultDir instead; this resolver is
// retained solely for bounded one-time imports from older releases.
func LegacyDefaultDir() (string, error) {
	root, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config directory: %w", err)
	}
	return filepath.Join(root, "Quardexus", "Multidex"), nil
}

// Seal protects one value in the current storage generation: keystore-v1
// once this installation's secrets are migrated (see migration.go), the 0.7
// format (DPAPI on Windows, user-file-v1 elsewhere) before, so that a
// rollback still reads it.
func Seal(plain []byte) (string, error) {
	if Upgraded() {
		return SealValue(plain)
	}
	return SealLegacy(plain)
}

// SealValue protects one value with the data key (keystore-v1). It never
// writes plaintext: without a usable key it returns a LockedError.
func SealValue(plain []byte) (string, error) { return currentProtector().seal(plain) }

// SealLegacy protects one value in the 0.7 format, for the old files that
// 0.7 reads after a rollback.
func SealLegacy(plain []byte) (string, error) { return sealLegacy(plain) }

// Open opens a value of any supported format: keystore-v1, dpapi-v1 and
// user-file-v1. Its errors tell a locked value (IsLocked) from a damaged one
// (IsCorrupt) and never wrap os.ErrNotExist.
func Open(encoded string) ([]byte, error) { return currentProtector().open(encoded) }

// IsNewFormat reports a value sealed with the data key.
func IsNewFormat(encoded string) bool { return strings.HasPrefix(encoded, keystorePrefix) }

func PathsEqual(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	left, leftErr := filepath.Abs(a)
	right, rightErr := filepath.Abs(b)
	return leftErr == nil && rightErr == nil && pathEqual(filepath.Clean(left), filepath.Clean(right))
}

func AtomicWrite(path string, data []byte, maxBytes int64) error {
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("protected material exceeds %d bytes", maxBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".multidex-secret-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replace(tmpPath, path); err != nil {
		return err
	}
	committed = true
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return syncParentDirectory(dir)
}

// SyncDirectory makes creation/removal of a security artifact durable before
// an external effect is allowed to depend on it.
func SyncDirectory(path string) error { return syncParentDirectory(path) }

func ReadBounded(path string, maxBytes int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("protected material is not a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("protected material exceeds %d bytes", maxBytes)
	}
	return data, nil
}

// Write stores plain as one sealed envelope in the current storage
// generation (see Seal).
func Write(path string, plain []byte, maxBytes int64) error {
	return writeProtected(path, plain, maxBytes, Seal)
}

// WriteLegacy stores plain as one envelope in the 0.7 format.
func WriteLegacy(path string, plain []byte, maxBytes int64) error {
	return writeProtected(path, plain, maxBytes, SealLegacy)
}

func writeProtected(path string, plain []byte, maxBytes int64, sealValue func([]byte) (string, error)) error {
	protected, err := sealValue(plain)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(envelope{Version: 1, Protected: protected})
	if err != nil {
		return err
	}
	return AtomicWrite(path, raw, maxBytes)
}

func Read(path string, maxBytes int64) ([]byte, error) {
	return readProtected(path, maxBytes, Open)
}

func readProtected(path string, maxBytes int64, openValue func(string) ([]byte, error)) ([]byte, error) {
	raw, err := ReadBounded(path, maxBytes)
	if err != nil {
		return nil, err
	}
	protected, err := decodeEnvelope(raw)
	if err != nil {
		return nil, err
	}
	return openValue(protected)
}

// OpenEnvelope opens the content of a file written by Write or WriteLegacy.
func OpenEnvelope(raw []byte) ([]byte, error) {
	protected, err := decodeEnvelope(raw)
	if err != nil {
		return nil, err
	}
	return Open(protected)
}

// decodeEnvelope returns the sealed value of {"version":1,"protected":...};
// every format error counts as damage.
func decodeEnvelope(raw []byte) (string, error) {
	var saved envelope
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil {
		return "", corruptf(err, "protected material is not a valid envelope")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", corrupt("protected material must contain one JSON object")
	}
	if saved.Version != 1 || saved.Protected == "" {
		return "", corrupt("unsupported protected material format")
	}
	return saved.Protected, nil
}
