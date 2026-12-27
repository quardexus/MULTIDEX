// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build ignore

// Signs a staged module with the same author as its previous published
// package, so installed copies keep accepting the update. The candidate key
// is chosen by matching public keys; private material is unwrapped only in
// memory and never printed.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
)

func main() {
	stage := flag.String("stage", "", "verified module staging directory")
	output := flag.String("output", "", "new QBox archive")
	like := flag.String("like", "", "previous published QBox whose author must sign this one")
	keyPath := flag.String("key", "", "explicit author key file path")
	flag.Parse()
	if err := run(*stage, *output, *like, *keyPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// keySource is one place an author key may be kept; dir is where an
// installation keeps that key's attestation (author-attestation.json), empty
// for the organisation's release keys, which are not account keys.
type keySource struct {
	read func() ([]byte, error)
	dir  string
}

func authorKeys(explicit string) []keySource {
	appData := os.Getenv("APPDATA")
	var sources []keySource
	var candidatePaths []string
	if strings.TrimSpace(explicit) != "" {
		candidatePaths = append(candidatePaths, strings.TrimSpace(explicit))
	}
	if envPath := strings.TrimSpace(os.Getenv("MULTIDEX_AUTHOR_KEY_PATH")); envPath != "" {
		candidatePaths = append(candidatePaths, envPath)
	}
	if defDir, err := securematerial.DefaultDir(); err == nil && defDir != "" {
		candidatePaths = append(candidatePaths, filepath.Join(defDir, "author-key.v2.json"))
	}
	if appData != "" {
		candidatePaths = append(candidatePaths, filepath.Join(appData, "Quardexus", "Multidex", "author-key.v2.json"))
	}
	// Desktop author keys of a portable or user-profile installation:
	// author-key.v2.json, sealed with the data key of this OS user.
	for _, path := range candidatePaths {
		sources = append(sources, keySource{read: func() ([]byte, error) {
			plain, _, err := securematerial.ReadSecretFile(path, "author-key", 256<<10)
			return plain, err
		}, dir: filepath.Dir(path)})
	}
	// Release author keys kept by the local publisher (the "quardexus" identity).
	matches, _ := filepath.Glob(filepath.Join(appData, "Quardexus", "Multidex", "release-keys", "*.pem"))
	for _, path := range matches {
		sources = append(sources, keySource{read: func() ([]byte, error) { return os.ReadFile(path) }})
	}
	return sources
}

func findAccountSignerKey(dir, publicKey string) (ed25519.PrivateKey, string, bool) {
	if dir == "" {
		return nil, "", false
	}
	raw, _, err := securematerial.ReadSecretFile(filepath.Join(dir, "publisher-account-signers.json"), "publisher-account-signers", 2<<20)
	if err != nil {
		return nil, "", false
	}
	var doc struct {
		Version int `json:"version"`
		Records map[string]struct {
			Key         string `json:"key"`
			Attestation string `json:"attestation"`
			Revoked     bool   `json:"revoked"`
		} `json:"records"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Version != 1 {
		clear(raw)
		return nil, "", false
	}
	clear(raw)
	for pub, record := range doc.Records {
		if pub == publicKey && record.Revoked {
			return nil, "", true
		}
		if record.Key == "" {
			continue
		}
		key, err := installer.ParseAuthorKey([]byte(record.Key))
		if err != nil {
			continue
		}
		if installer.AuthorPublicBase64(key) == publicKey {
			if record.Revoked {
				clear(key)
				return nil, "", true
			}
			return key, record.Attestation, false
		}
		clear(key)
	}
	return nil, "", false
}

func findKey(publicKey, explicit string) (ed25519.PrivateKey, string, string, error) {
	for _, source := range authorKeys(explicit) {
		if source.dir != "" {
			key, att, revoked := findAccountSignerKey(source.dir, publicKey)
			if revoked {
				return nil, "", "", fmt.Errorf("author key %s is revoked; refusing to sign", publicKey)
			}
			if key != nil {
				if att == "" {
					att = keyAttestation(source.dir, publicKey)
				}
				return key, source.dir, att, nil
			}
		}
		plain, err := source.read()
		if err != nil {
			continue
		}
		key, err := installer.ParseAuthorKey(plain)
		clear(plain)
		if err != nil {
			continue
		}
		if installer.AuthorPublicBase64(key) == publicKey {
			return key, source.dir, keyAttestation(source.dir, publicKey), nil
		}
		clear(key)
	}
	return nil, "", "", fmt.Errorf("no local author key matches the previous package")
}

// keyAttestation returns the attestation the installation that keeps the key
// stored for it, when its payload names this key;
// installing hosts verify it with the attestation keys built into Multidex.
func keyAttestation(dir, publicKey string) string {
	if dir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, "author-attestation.json"))
	if err != nil {
		return ""
	}
	var stored struct {
		Attestation string `json:"attestation"`
	}
	if json.Unmarshal(raw, &stored) != nil {
		return ""
	}
	parts := strings.Split(stored.Attestation, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claim struct {
		Pubkey string `json:"pubkey"`
	}
	if json.Unmarshal(payload, &claim) != nil || claim.Pubkey != publicKey {
		return ""
	}
	return stored.Attestation
}

// checkInstallableManifest refuses a package the installer itself would
// reject (strict schema, Go build recipe, executable paths) before anything
// is signed. The installer reads a descriptor from a directory named after
// the module, so the staged manifest is checked from such a directory.
func checkInstallableManifest(stage string) error {
	raw, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
	if err != nil {
		return err
	}
	var named struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &named); err != nil || named.Name == "" || filepath.Base(named.Name) != named.Name {
		return fmt.Errorf("staged manifest has no valid name")
	}
	scratch, err := os.MkdirTemp("", "module-sign-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	dir := filepath.Join(scratch, named.Name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600); err != nil {
		return err
	}
	if _, err := installer.ReadInstalledManifest(dir); err != nil {
		return fmt.Errorf("staged manifest would not install: %w", err)
	}
	return nil
}

func run(stage, output, like, keyPath string) error {
	if stage == "" || output == "" || like == "" {
		return fmt.Errorf("stage, output and like are required")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		return fmt.Errorf("output must be new")
	}
	if err := checkInstallableManifest(stage); err != nil {
		return err
	}
	previous, err := installer.VerifySignature(like)
	if err != nil || !previous.Valid || previous.AuthorKey == "" {
		return fmt.Errorf("previous package signature is invalid")
	}
	key, _, att, err := findKey(previous.AuthorKey, keyPath)
	if err != nil {
		return err
	}
	defer clear(key)
	// The package carries the key's attestation when the installation that
	// keeps the key has one (QBOX1 and QBOX2).
	attested, err := installer.SignDirWithAttestation(stage, previous.AuthorName, key, att)
	if err != nil {
		return err
	}
	if err := installer.PackDir(stage, output); err != nil {
		return err
	}
	result, err := installer.VerifySignature(output)
	if err != nil || !result.Valid || result.AuthorKey != previous.AuthorKey {
		os.Remove(output)
		return fmt.Errorf("signed archive verification failed")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"signed": true, "author": result.AuthorName, "author_key": result.AuthorKey, "archive": output, "attested": attested,
	})
}
