// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// sign.go is the packaging counterpart of signature.go: it stages nothing and
// invents no formats — it writes the standard signature.json and zip layout
// checked by VerifySignature using the same canonicalPackageMessage, so a
// package signed here always verifies here. The author key uses standard
// PKCS#8 Ed25519 PEM encoding so external QBOX packagers and the Go signer
// share one publisher identity.
package installer

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/atomicfile"
	"github.com/quardexus/multidex/internal/qdex"
)

// LoadOrCreateAuthorKey loads the Ed25519 author signing key at path (PKCS#8
// PEM format), generating and persisting a new one (0600) on first use. A .pub
// SPKI PEM is written next to it for convenience.
func LoadOrCreateAuthorKey(path string) (ed25519.PrivateKey, error) {
	if data, err := os.ReadFile(path); err == nil {
		priv, err := ParseAuthorKey(data)
		if err != nil {
			return nil, fmt.Errorf("author key %s: %w", path, err)
		}
		return priv, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	priv, err := GenerateAuthorKey()
	if err != nil {
		return nil, err
	}
	pemData, err := MarshalAuthorKey(priv)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	if err := atomicfile.CreatePrivate(path, pemData); err != nil {
		if os.IsExist(err) {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			return ParseAuthorKey(data)
		}
		return nil, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	if spki, err := x509.MarshalPKIXPublicKey(pub); err == nil {
		pubPem := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki})
		_ = atomicfile.Replace(strings.TrimSuffix(path, ".pem")+".pub", pubPem, 0644)
	}
	return priv, nil
}

// ParseAuthorKey decodes the shared PKCS#8 PEM format without touching disk.
func ParseAuthorKey(data []byte) (ed25519.PrivateKey, error) {
	block, rest := pem.Decode(data)
	if block == nil || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, fmt.Errorf("not one PEM object")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok || len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("not an Ed25519 key")
	}
	return priv, nil
}

func MarshalAuthorKey(priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 private key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func GenerateAuthorKey() (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return priv, err
}

// AuthorPublicBase64 returns the raw public key in base64url (no padding) —
// the encoding qsign and signature.json use on the wire.
func AuthorPublicBase64(priv ed25519.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
}

// SignDir writes signature.json into dir covering every file under it.
func SignDir(dir, authorName string, priv ed25519.PrivateKey) error {
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == SignatureName {
			return nil
		}
		// Refuse at signing time what verification refuses: a path carrying the
		// canonical framing bytes would make the signed message ambiguous about
		// which file set it describes.
		if err := rejectCanonicalSeparators("path", rel); err != nil {
			return fmt.Errorf("cannot sign %q: %w", rel, err)
		}
		digest, err := hashFile(p)
		if err != nil {
			return err
		}
		files[rel] = digest
		return nil
	})
	if err != nil {
		return fmt.Errorf("hash package files: %w", err)
	}
	if err := rejectCanonicalSeparators("author_name", authorName); err != nil {
		return fmt.Errorf("cannot sign as %q: %w", authorName, err)
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	msg := canonicalPackageMessage(authorName, createdAt, files)
	sig := SignatureFile{
		Version:    1,
		AuthorName: authorName,
		AuthorKey:  AuthorPublicBase64(priv),
		CreatedAt:  createdAt,
		Files:      files,
		Signature:  base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg)),
	}
	data, err := json.MarshalIndent(sig, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Replace(filepath.Join(dir, SignatureName), data, 0644)
}

// PackDir zips the contents of srcDir (not the dir itself) into a package at
// outPath, storing forward-slash paths so extraction is cross-platform.
func PackDir(srcDir, outPath string) error {
	if !qdex.IsPackage(outPath) {
		return fmt.Errorf("package must have a .qbox extension")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return err
	}
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	zw := zip.NewWriter(out)
	err = filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: filepath.ToSlash(rel), Method: zip.Deflate}
		// Commands may name packaged scripts or native files directly. Keep
		// ordinary permission bits so their Unix execute bit survives packing.
		header.SetMode(info.Mode().Perm())
		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		zw.Close()
		return fmt.Errorf("zip %s: %w", srcDir, err)
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return out.Close()
}

// PackSigned signs srcDir in place, zips it to outPath, and self-verifies the
// result with the exact verifier installs run, failing closed on any mismatch.
func PackSigned(srcDir, outPath, authorName string, priv ed25519.PrivateKey) (SigResult, error) {
	if !qdex.IsPackage(outPath) {
		return SigResult{}, fmt.Errorf("package must have a .qbox extension")
	}
	if err := SignDir(srcDir, authorName, priv); err != nil {
		return SigResult{}, err
	}
	if err := PackDir(srcDir, outPath); err != nil {
		return SigResult{}, err
	}
	res, err := VerifySignature(outPath)
	if err != nil {
		return res, fmt.Errorf("self-verify: %w", err)
	}
	if !res.Present || !res.Valid {
		return res, fmt.Errorf("self-verify failed: %s", res.Reason)
	}
	return res, nil
}

func hashFile(path string) (string, error) {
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
