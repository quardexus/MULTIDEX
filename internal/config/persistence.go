// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

// The installation settings hold no secret, so they move to a plain file
// that travels with the installation:
// multidex-config.v2.json next to the sealed multidex-config.protected.json
// of 0.7. During 0.8 every save writes both (section 4): first the sealed
// file in the 0.7 format, which a rollback reads, then the plain file, which
// records the hash of the sealed file it was saved with. A sealed file that
// no longer matches that hash was written by someone else since (0.7 after a
// rollback, a test harness), so it is the newer copy.
//
// Settings that cannot be read are never overwritten (3.4): when neither file
// can be read, Multidex runs with the defaults and refuses to save until the
// user confirms the reset (ConfirmReset); a sealed file that cannot be opened
// here and was changed by someone else stays untouched next to the plain one.

const (
	plainConfigFormat = "multidex-config-v2"
	maxConfigBytes    = 2 << 20
)

// ErrSettingsUnreadable is Save's refusal while the saved settings could not
// be read and the reset was not confirmed.
var ErrSettingsUnreadable = errors.New("the saved settings could not be read and are kept unchanged; confirm resetting them to save new settings")

type plainConfigDoc struct {
	Format       string          `json:"format"`
	LegacySHA256 string          `json:"legacy_sha256,omitempty"`
	Settings     json.RawMessage `json:"settings"`
}

// persistence is where and how a Config is saved.
type persistence struct {
	plainPath string
	// legacyHash is what the plain file says about the sealed file: the
	// hash of the sealed file this process (or an earlier 0.8 run) wrote.
	legacyHash string
	// writeLegacy: the sealed file may be written (it is missing, readable,
	// or exactly the one 0.8 wrote last).
	writeLegacy bool
	// problem says why the saved settings could not be read (fully).
	problem string
	// blocked: neither file could be read; saving waits for ConfirmReset.
	blocked bool
	// unreadable lists the files that could not be read; ConfirmReset keeps
	// them aside.
	unreadable []string
}

// PlainPersistencePath is the plain settings file of the protected one.
func PlainPersistencePath(protectedPath string) string {
	return securematerial.NewFilePath(protectedPath)
}

func loadPersisted(protectedPath string) (*Config, error) {
	plainPath := PlainPersistencePath(protectedPath)
	oldRaw, oldErr := securematerial.ReadBounded(protectedPath, maxConfigBytes)
	plainRaw, plainErr := securematerial.ReadBounded(plainPath, maxConfigBytes)
	oldMissing, plainMissing := securematerial.IsMissing(oldErr), securematerial.IsMissing(plainErr)
	if oldMissing && plainMissing {
		if _, legacyErr := os.Lstat(configFile); legacyErr == nil {
			log.Printf("Security notice: ignored executable-adjacent %s; re-enter security-sensitive settings in this installation", configFile)
		}
		fresh := Default()
		fresh.SetProtectedPersistencePath(protectedPath)
		return fresh, nil
	}

	var plain plainConfigDoc
	var plainProblem error
	plainReadable := false
	switch {
	case plainErr == nil:
		plain, plainProblem = decodePlainConfig(plainRaw)
		plainReadable = plainProblem == nil
	case !plainMissing:
		plainProblem = plainErr
	}
	oldHash := ""
	if oldErr == nil {
		oldHash = sha256Hex(oldRaw)
	}
	// The sealed file is exactly the one saved with the plain file.
	inSync := plainReadable && oldErr == nil && oldHash == plain.LegacySHA256

	if plainReadable && (oldMissing || inSync) {
		loaded, err := decodeSettings(plain.Settings, protectedPath)
		if err == nil {
			loaded.persist.legacyHash, loaded.persist.writeLegacy = plain.LegacySHA256, true
			return loaded, nil
		}
		plainReadable, plainProblem = false, fmt.Errorf("decode %s: %w", filepath.Base(plainPath), err)
	}

	var oldProblem error
	switch {
	case oldErr == nil:
		data, err := openSealedConfig(oldRaw)
		if err == nil {
			loaded, decodeErr := decodeSettings(data, protectedPath)
			if decodeErr == nil {
				if plainReadable {
					loaded.persist.legacyHash = plain.LegacySHA256
				}
				loaded.persist.writeLegacy = true
				return loaded, nil
			}
			err = decodeErr
		}
		oldProblem = fmt.Errorf("read %s: %w", filepath.Base(protectedPath), err)
	case !oldMissing:
		oldProblem = fmt.Errorf("read %s: %w", filepath.Base(protectedPath), oldErr)
	}

	// The sealed file cannot be read here: the plain copy is the best one.
	if plainReadable {
		loaded, err := decodeSettings(plain.Settings, protectedPath)
		if err == nil {
			loaded.persist.legacyHash = plain.LegacySHA256
			// The sealed file changed since 0.8 wrote it and cannot be read
			// here: it may hold newer settings, so it stays as it is.
			loaded.persist.writeLegacy = oldMissing
			if !oldMissing {
				loaded.persist.problem = oneLine(oldProblem) + "; it is left unchanged and the plain settings file is used"
				log.Printf("Settings: %s", loaded.persist.problem)
			}
			return loaded, nil
		}
		plainProblem = fmt.Errorf("decode %s: %w", filepath.Base(plainPath), err)
	}

	// Neither file can be read: defaults, and nothing is saved over them.
	clean := Default()
	clean.SetProtectedPersistencePath(protectedPath)
	clean.persist.blocked = true
	var problems []string
	for _, file := range []struct {
		path    string
		problem error
	}{{protectedPath, oldProblem}, {plainPath, plainProblem}} {
		if file.problem != nil {
			problems = append(problems, oneLine(file.problem))
			clean.persist.unreadable = append(clean.persist.unreadable, file.path)
		}
	}
	clean.persist.problem = strings.Join(problems, "; ")
	return clean, fmt.Errorf("%w: %s", ErrSettingsUnreadable, clean.persist.problem)
}

func decodePlainConfig(raw []byte) (plainConfigDoc, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	var doc plainConfigDoc
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return plainConfigDoc{}, fmt.Errorf("plain settings file is damaged: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return plainConfigDoc{}, errors.New("plain settings file must contain one JSON object")
	}
	if doc.Format != plainConfigFormat || len(bytes.TrimSpace(doc.Settings)) == 0 {
		return plainConfigDoc{}, errors.New("plain settings file has an unknown format")
	}
	return doc, nil
}

// openSealedConfig opens the 0.7 sealed settings file.
func openSealedConfig(raw []byte) ([]byte, error) {
	return securematerial.OpenEnvelope(raw)
}

// decodeSettings decodes one settings document strictly. A malformed
// document contributes no field: half a config is not a config, and one of
// those fields is the admin token.
func decodeSettings(data []byte, protectedPath string) (*Config, error) {
	cfg := Default()
	// Tolerate a UTF-8 BOM: Windows editors and PowerShell 5.1 add one, and
	// encoding/json rejects it.
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	// Accept the keys of removed built-in integrations only while reading old
	// settings. They are never part of Config, returned to callers or saved
	// again. Keep strict decoding for every other unknown key.
	legacyCompatible := struct {
		*Config
		RetiredTunnelToken      string  `json:"ngrok_authtoken,omitempty"`
		RetiredCollaborationURL string  `json:"collaboration_url,omitempty"`
		ArchivePath             *string `json:"qbox_archive_path"`
		LegacyArchivePath       *string `json:"qdex_archive_path"`
	}{Config: cfg}
	if err := decoder.Decode(&legacyCompatible); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("protected config must contain exactly one JSON object")
	}
	if legacyCompatible.ArchivePath != nil {
		cfg.DexArchivePath = *legacyCompatible.ArchivePath
	} else if legacyCompatible.LegacyArchivePath != nil {
		cfg.DexArchivePath = *legacyCompatible.LegacyArchivePath
	}
	cfg.SetProtectedPersistencePath(protectedPath)
	// The file may carry a stale "version" key; release truth is AppVersion.
	// This lives in Load (not normalize) so Save never clobbers a runtime
	// override — single-app builds set cfg.Version to the wrapped product's
	// version after loading.
	cfg.Version = AppVersion
	cfg.normalize()
	return cfg, nil
}

// saveBoth writes the sealed 0.7 file (when it may be written) and then the
// plain file with the hash of the sealed file.
func (p *persistence) saveBoth(protectedPath string, data []byte) error {
	if p.blocked {
		return fmt.Errorf("%w (%s)", ErrSettingsUnreadable, p.problem)
	}
	hash := p.legacyHash
	if p.writeLegacy {
		if err := securematerial.WriteLegacy(protectedPath, data, maxConfigBytes); err != nil {
			return err
		}
		raw, err := securematerial.ReadBounded(protectedPath, maxConfigBytes)
		if err != nil {
			return err
		}
		hash = sha256Hex(raw)
	}
	doc, err := json.MarshalIndent(plainConfigDoc{Format: plainConfigFormat, LegacySHA256: hash, Settings: data}, "", "  ")
	if err != nil {
		return err
	}
	if err := securematerial.AtomicWrite(p.plainPath, append(doc, '\n'), 2*maxConfigBytes); err != nil {
		return err
	}
	p.legacyHash = hash
	return nil
}

// SettingsProblem reports why the saved settings could not be read, and
// whether saving waits for ConfirmReset.
func (c *Config) SettingsProblem() (problem string, saveBlocked bool) {
	return c.persist.problem, c.persist.blocked
}

// ConfirmReset accepts that the settings that could not be read are replaced
// by the current ones. The unreadable files are kept aside, then both files
// are written.
func (c *Config) ConfirmReset() error {
	if !c.persist.blocked {
		return c.Save()
	}
	for _, path := range c.persist.unreadable {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		aside, err := securematerial.MoveAside(path)
		if err != nil {
			return fmt.Errorf("keep the unreadable settings aside: %w", err)
		}
		log.Printf("Settings: kept the unreadable %s as %s", filepath.Base(path), filepath.Base(aside))
	}
	c.persist.blocked, c.persist.unreadable, c.persist.problem = false, nil, ""
	c.persist.writeLegacy, c.persist.legacyHash = true, ""
	return c.Save()
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func oneLine(err error) string {
	if err == nil {
		return ""
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}
