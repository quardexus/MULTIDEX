// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qsign"
	"github.com/quardexus/multidex/internal/securematerial"
)

const maxPrivateIdentityBytes int64 = 256 << 10

func securityDirectory(override string) (string, error) {
	if override != "" {
		return filepath.Clean(override), nil
	}
	return securematerial.DefaultDir()
}

func installationSecurityDirectory(userRoot, baseDir string) (string, error) {
	return securematerial.InstallationDir(userRoot, baseDir)
}

func migrateBoundedFile(destination, legacy string, maxBytes int64, validate func(string) error) error {
	if securematerial.PathsEqual(destination, legacy) {
		return validate(destination)
	}
	destinationRaw, destinationErr := securematerial.ReadBounded(destination, maxBytes)
	legacyRaw, legacyErr := securematerial.ReadBounded(legacy, maxBytes)
	if destinationErr == nil {
		if err := validate(destination); err != nil {
			return err
		}
		if legacyErr == nil {
			if !bytes.Equal(destinationRaw, legacyRaw) {
				return fmt.Errorf("namespaced and legacy security files differ; refusing destructive migration")
			}
			if err := os.Remove(legacy); err != nil {
				return err
			}
		} else if !errors.Is(legacyErr, os.ErrNotExist) {
			return legacyErr
		}
		return nil
	}
	if !errors.Is(destinationErr, os.ErrNotExist) {
		return destinationErr
	}
	if errors.Is(legacyErr, os.ErrNotExist) {
		return nil
	}
	if legacyErr != nil {
		return legacyErr
	}
	if err := validate(legacy); err != nil {
		return err
	}
	if err := securematerial.AtomicWrite(destination, legacyRaw, maxBytes); err != nil {
		return err
	}
	verified, err := securematerial.ReadBounded(destination, maxBytes)
	if err != nil || !bytes.Equal(legacyRaw, verified) {
		return fmt.Errorf("verify namespaced security-file migration")
	}
	if err := validate(destination); err != nil {
		return err
	}
	return os.Remove(legacy)
}

// Kinds of the private keys in the migration journal and the security status.
const (
	authorKeyKind    = "author-key"
	nodeIdentityKind = "node-identity"
	dexusP2PKind     = "dexus-p2p-identity"
)

// keyState is what loading one private key found, for the security status.
type keyState struct {
	Kind string `json:"kind"`
	// State is "ok", "created", "regenerated" (the key could not be opened
	// on this computer, a new one was made and the old file kept aside),
	// "locked" (its data key is not available) or "damaged".
	State       string `json:"state"`
	Fingerprint string `json:"fingerprint,omitempty"`
	File        string `json:"file,omitempty"`
	Aside       string `json:"aside,omitempty"`
	// AnotherComputer: the key store answered without the key that sealed it.
	AnotherComputer bool   `json:"another_computer,omitempty"`
	Reason          string `json:"reason,omitempty"`
	err             error
}

func (k keyState) usable() bool {
	return k.State == "ok" || k.State == "created" || k.State == "regenerated"
}

// keyMaterial is one private key: the sealed 0.7 file and, after the
// migration, the open-outside file of the new generation next to it.
type keyMaterial struct {
	kind     string
	oldPath  string
	create   func() ([]byte, error)
	validate func([]byte) error
	// info is the open part of the new file for a valid key.
	info func([]byte) (securematerial.SecretFileInfo, error)
	// replaceOnAnotherComputer allows a new key when the old one was sealed
	// on another computer or for another OS user (the node key).
	replaceOnAnotherComputer bool
	// plainOld: the old file is plaintext, not a sealed envelope (the Dexus
	// P2P key of 0.7).
	plainOld bool
}

func (m keyMaterial) newPath() string { return securematerial.NewFilePath(m.oldPath) }

func authorKeyMaterial(securityDir string) keyMaterial {
	return keyMaterial{
		kind:    authorKeyKind,
		oldPath: filepath.Join(securityDir, "author-key.protected.json"),
		create: func() ([]byte, error) {
			key, err := installer.GenerateAuthorKey()
			if err != nil {
				return nil, err
			}
			return installer.MarshalAuthorKey(key)
		},
		validate: func(raw []byte) error {
			_, err := installer.ParseAuthorKey(raw)
			return err
		},
		info: func(raw []byte) (securematerial.SecretFileInfo, error) {
			key, err := installer.ParseAuthorKey(raw)
			if err != nil {
				return securematerial.SecretFileInfo{}, err
			}
			return securematerial.SecretFileInfo{
				Kind: authorKeyKind, PublicKey: installer.AuthorPublicBase64(key),
				Fingerprint: qsign.Fingerprint(key.Public().(ed25519.PublicKey)),
			}, nil
		},
	}
}

func loadProtectedAuthorKey(securityDir, _ string) (ed25519.PrivateKey, error) {
	key, state := loadAuthorKey(securityDir)
	if !state.usable() {
		return nil, state.err
	}
	return key, nil
}

// loadAuthorKey never replaces a key it cannot open: another key would make
// every app this installation signed look captured. Signing waits for the
// key (a secrets transfer, or the publisher restored through Quardexus ID).
func loadAuthorKey(securityDir string) (ed25519.PrivateKey, keyState) {
	plain, state := loadKeyMaterial(authorKeyMaterial(securityDir))
	if !state.usable() {
		return nil, state
	}
	key, err := installer.ParseAuthorKey(plain)
	if err != nil {
		return nil, keyState{Kind: authorKeyKind, State: "damaged", Reason: err.Error(), err: err}
	}
	return key, state
}

// loadKeyMaterial reads, creates or (for the node key) replaces one private
// key in the current storage generation. It intentionally never promotes a
// key discovered beside the executable: portable installations commonly live
// on writable SMB shares, and a planted legacy author.pem/identity.json would
// otherwise become a trusted signing identity on the first upgraded start.
// Legacy material is left untouched for explicit fingerprint-confirmed
// recovery. A key that cannot be read is never overwritten.
func loadKeyMaterial(m keyMaterial) ([]byte, keyState) {
	var plain []byte
	var state keyState
	_ = securematerial.AccessSecretFiles(m.kind, func(upgraded bool) error {
		plain, state = loadKeyMaterialIn(m, upgraded)
		return nil
	})
	if !state.usable() {
		log.Printf("Protected material: the %s is %s (%s)", m.kind, state.State, state.Reason)
	} else if state.State == "regenerated" && state.Aside != "" {
		log.Printf("Protected material: the %s could not be opened on this computer; a new one was created and the old file kept as %s", m.kind, state.Aside)
	} else if state.State == "regenerated" {
		log.Printf("Protected material: the %s could not be opened on this computer; a new one was created in the new file and the old file stays as it is", m.kind)
	}
	return plain, state
}

func loadKeyMaterialIn(m keyMaterial, upgraded bool) ([]byte, keyState) {
	path := m.oldPath
	read := func() ([]byte, error) { return securematerial.Read(m.oldPath, maxPrivateIdentityBytes) }
	if upgraded {
		path = m.newPath()
		read = func() ([]byte, error) {
			plain, _, err := securematerial.ReadSecretFile(path, m.kind, maxPrivateIdentityBytes)
			return plain, err
		}
	}
	state := keyState{Kind: m.kind, File: filepath.Base(path)}
	plain, err := read()
	if upgraded && securematerial.IsMissing(err) {
		// The new file was never written: the old one was kept by the
		// migration (it could not be opened then) or was not there.
		if oldPlain, oldErr := securematerial.Read(m.oldPath, maxPrivateIdentityBytes); !securematerial.IsMissing(oldErr) {
			plain, err = oldPlain, oldErr
			if err == nil {
				// Readable now: carry it into the new file.
				if writeErr := m.writeNew(plain); writeErr != nil {
					return nil, failedKeyState(state, writeErr)
				}
			} else {
				state.File = filepath.Base(m.oldPath)
			}
		}
	}
	switch {
	case err == nil:
		if err := m.validate(plain); err != nil {
			return nil, failedKeyState(state, fmt.Errorf("validate protected material: %w", err))
		}
		state.State = "ok"
		state.Fingerprint = m.fingerprint(plain)
		return plain, state
	case securematerial.IsMissing(err):
		created, err := m.createIn(upgraded)
		if err != nil {
			return nil, failedKeyState(state, err)
		}
		state.State, state.Fingerprint = "created", m.fingerprint(created)
		return created, state
	case securematerial.IsAnotherComputer(err) && m.replaceOnAnotherComputer:
		unreadable := m.oldPath
		if upgraded && state.File == filepath.Base(m.newPath()) {
			unreadable = m.newPath()
		}
		aside := ""
		// In the new generation a kept old file stays where it is (the
		// rollback cushion); a new file that cannot be opened is set aside.
		if !upgraded || unreadable == m.newPath() {
			moved, moveErr := securematerial.MoveAside(unreadable)
			if moveErr != nil {
				return nil, failedKeyState(state, fmt.Errorf("keep the unreadable %s aside: %w", m.kind, moveErr))
			}
			aside = filepath.Base(moved)
		}
		created, createErr := m.createIn(upgraded)
		if createErr != nil {
			return nil, failedKeyState(state, createErr)
		}
		state.State, state.Aside, state.AnotherComputer = "regenerated", aside, true
		state.Fingerprint = m.fingerprint(created)
		state.Reason = oneLineError(err)
		return created, state
	default:
		return nil, failedKeyState(state, err)
	}
}

func failedKeyState(state keyState, err error) keyState {
	state.err = err
	state.Reason = oneLineError(err)
	switch {
	case securematerial.IsLocked(err):
		state.State = "locked"
		state.AnotherComputer = securematerial.IsAnotherComputer(err)
	default:
		state.State = "damaged"
	}
	return state
}

func (m keyMaterial) fingerprint(plain []byte) string {
	if m.info == nil {
		return ""
	}
	info, err := m.info(plain)
	if err != nil {
		return ""
	}
	return info.Fingerprint
}

// createIn makes a new key and writes it in the current generation, then
// reads it back.
func (m keyMaterial) createIn(upgraded bool) ([]byte, error) {
	plain, err := m.create()
	if err != nil {
		return nil, err
	}
	if err := m.validate(plain); err != nil {
		return nil, err
	}
	if upgraded {
		return plain, m.writeNew(plain)
	}
	if err := securematerial.WriteLegacy(m.oldPath, plain, maxPrivateIdentityBytes); err != nil {
		return nil, err
	}
	verified, err := securematerial.Read(m.oldPath, maxPrivateIdentityBytes)
	if err != nil || !bytes.Equal(plain, verified) {
		return nil, fmt.Errorf("verify protected material round-trip")
	}
	return plain, nil
}

// writeNew writes the open-outside file of the new generation and reads it
// back.
func (m keyMaterial) writeNew(plain []byte) error {
	info, err := m.info(plain)
	if err != nil {
		return err
	}
	if info.CreatedAt == "" {
		info.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := securematerial.WriteSecretFile(m.newPath(), info, plain, maxPrivateIdentityBytes); err != nil {
		return err
	}
	verified, _, err := securematerial.ReadSecretFile(m.newPath(), m.kind, maxPrivateIdentityBytes)
	if err != nil || !bytes.Equal(plain, verified) {
		return fmt.Errorf("verify the new %s file", m.kind)
	}
	return nil
}

// migrationStep converts the key for the one-time migration.
func (m keyMaterial) migrationStep() securematerial.MigrationStep {
	return securematerial.MigrationStep{Kind: m.kind, OldPath: m.oldPath, Convert: func(oldRaw []byte) (securematerial.MigrationOutcome, error) {
		plain := oldRaw
		if !m.plainOld {
			opened, err := securematerial.OpenEnvelope(oldRaw)
			if err != nil {
				if securematerial.IsLocked(err) || securematerial.IsCorrupt(err) {
					return securematerial.OutcomeKept, nil
				}
				return "", err
			}
			plain = opened
		}
		if err := m.validate(plain); err != nil {
			return securematerial.OutcomeKept, nil
		}
		if err := m.writeNew(plain); err != nil {
			return "", err
		}
		return securematerial.OutcomeConverted, nil
	}}
}

func oneLineError(err error) string {
	if err == nil {
		return ""
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

func identityFromBytes(securityDir string, raw []byte) (*qsign.Identity, error) {
	var identity *qsign.Identity
	err := withIdentityBridge(securityDir, raw, func(path string) error {
		loaded, err := qsign.LoadOrCreate(path)
		identity = loaded
		return err
	})
	if err != nil {
		return nil, err
	}
	probe := []byte("multidex identity integrity probe")
	if !qsign.Verify(identity.PublicString(), probe, identity.Sign(probe)) {
		return nil, fmt.Errorf("node identity public/private keys do not match")
	}
	return identity, nil
}

func createIdentityBytes(securityDir string) ([]byte, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	persisted := struct {
		PublicKey  string `json:"public_key"`
		PrivateKey string `json:"private_key"`
		CreatedAt  string `json:"created_at"`
	}{
		PublicKey: base64.RawURLEncoding.EncodeToString(public), PrivateKey: base64.RawURLEncoding.EncodeToString(private),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	return json.MarshalIndent(persisted, "", "  ")
}

func nodeIdentityMaterial(securityDir string) keyMaterial {
	identityInfo := func(raw []byte) (securematerial.SecretFileInfo, error) {
		identity, err := identityFromBytes(securityDir, raw)
		if err != nil {
			return securematerial.SecretFileInfo{}, err
		}
		return securematerial.SecretFileInfo{Kind: nodeIdentityKind, PublicKey: identity.PublicString(), Fingerprint: identity.Fingerprint()}, nil
	}
	return keyMaterial{
		kind:    nodeIdentityKind,
		oldPath: filepath.Join(securityDir, "node-identity.protected.json"),
		create:  func() ([]byte, error) { return createIdentityBytes(securityDir) },
		validate: func(raw []byte) error {
			_, err := identityFromBytes(securityDir, raw)
			return err
		},
		info: identityInfo,
		// The node key of another computer is replaced: paired computers
		// confirm the new one.
		replaceOnAnotherComputer: true,
	}
}

func loadProtectedNodeIdentity(securityDir, _ string) (*qsign.Identity, error) {
	identity, state := loadNodeIdentity(securityDir)
	if !state.usable() {
		return nil, state.err
	}
	return identity, nil
}

func loadNodeIdentity(securityDir string) (*qsign.Identity, keyState) {
	if err := purgeIdentityBridgeFiles(securityDir); err != nil {
		err = fmt.Errorf("purge stale identity bridge: %w", err)
		return nil, keyState{Kind: nodeIdentityKind, State: "damaged", Reason: err.Error(), err: err}
	}
	plain, state := loadKeyMaterial(nodeIdentityMaterial(securityDir))
	if !state.usable() {
		return nil, state
	}
	identity, err := identityFromBytes(securityDir, plain)
	if err != nil {
		return nil, keyState{Kind: nodeIdentityKind, State: "damaged", Reason: err.Error(), err: err}
	}
	return identity, state
}
