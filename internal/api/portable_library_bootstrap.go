// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	maxPortableLibraryBootstrapBytes int64 = 1 << 20
	maxPortableLegacyDexusBytes      int64 = 1 << 20
	maxPortableLibraryBootstrapItems       = 4096
	maxPortableLibraryAliasBytes           = 255
)

type portableLibraryBootstrapRecord struct {
	Schema        int               `json:"schema"`
	Phase         string            `json:"phase,omitempty"`
	Pending       []string          `json:"pending,omitempty"`
	Imported      []string          `json:"imported"`
	Blocked       []string          `json:"blocked,omitempty"`
	Autostart     []string          `json:"autostart_after_receipt,omitempty"`
	ReceiptBlocks map[string]string `json:"receipt_blocks,omitempty"`
}

const (
	portableLibraryBootstrapPending  = "pending"
	portableLibraryBootstrapComplete = "complete"
)

// bootstrapLegacyDexusLibrary performs the sole compatibility read of an
// executable-adjacent dexus.yml. It does not copy commands, arguments,
// environment, parameters, secrets, workdirs or consoles from that file.
// Those executable fields are reconstructed from each installed manifest;
// the legacy registry contributes only alias membership and an autostart hint.
// A protected completion record makes this a one-time import, not a permanent
// executable-adjacent trust path.
func bootstrapLegacyDexusLibrary(protected *dexussrv.Server, legacyPath, installedRoot, markerPath string) ([]string, error) {
	if protected == nil {
		return nil, fmt.Errorf("protected Dexus runtime is unavailable")
	}
	if record, err := readPortableLibraryBootstrapRecord(markerPath); err == nil {
		if record.Phase == portableLibraryBootstrapPending {
			return resumePortableLibraryBootstrap(protected, installedRoot, markerPath, record)
		}
		present := make(map[string]bool, len(protected.ListModules()))
		for _, module := range protected.ListModules() {
			present[module.Name] = true
		}
		kept := record.Imported[:0]
		missing := make([]string, 0)
		for _, name := range record.Imported {
			if present[name] {
				kept = append(kept, name)
				continue
			}
			missing = append(missing, name)
			delete(record.ReceiptBlocks, name)
		}
		if len(missing) != 0 {
			// The completed marker may have reached durable storage while a
			// preceding Dexus directory entry did not. Reopen only the immutable
			// sealed aliases, persist that state first, and never reread the share.
			record.Phase = portableLibraryBootstrapPending
			record.Imported = kept
			record.Pending = appendUniquePortableAliases(record.Pending, missing...)
			if err := savePortableLibraryBootstrapRecord(markerPath, record); err != nil {
				return nil, err
			}
			return resumePortableLibraryBootstrap(protected, installedRoot, markerPath, record)
		}
		// Retry receipt creation only for the immutable alias set captured by
		// the completed import. Never rediscover executable-adjacent entries.
		return append([]string(nil), record.Imported...), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	record := portableLibraryBootstrapRecord{Schema: 1, Phase: portableLibraryBootstrapComplete}
	if len(protected.ListModules()) != 0 {
		// A populated protected registry is authoritative. Never merge an
		// executable-adjacent registry into it: that would let a share writer
		// add aliases to an already-established installation.
		if err := savePortableLibraryBootstrapRecord(markerPath, record); err != nil {
			return nil, err
		}
		log.Printf("Compatibility: protected Library already populated; sealed legacy import without changes")
		return nil, nil
	}
	legacyInfo, err := os.Lstat(legacyPath)
	if errors.Is(err, os.ErrNotExist) {
		// Absence is also attacker-controllable for an executable-adjacent
		// share. Do not consume the one-time import opportunity; a cheap retry
		// on a later boot is safer than sealing a transient empty observation.
		log.Printf("Compatibility notice: legacy Dexus registry is absent; migration remains retryable")
		return nil, nil
	}
	if err != nil {
		// The executable-adjacent file is untrusted compatibility input. A
		// share writer must not be able to make the protected runtime fail to
		// start. Leave the marker absent so a legitimate file can retry later.
		log.Printf("Compatibility notice: skipped unreadable legacy Dexus registry: %v", err)
		return nil, nil
	}
	if !legacyInfo.Mode().IsRegular() || legacyInfo.Mode()&os.ModeSymlink != 0 {
		log.Printf("Compatibility notice: skipped legacy Dexus registry because it is not a real regular file")
		return nil, nil
	}
	legacy, err := readPortableLegacyDexusSnapshot(legacyPath, legacyInfo)
	if err != nil {
		log.Printf("Compatibility notice: skipped malformed legacy Dexus registry: %v", err)
		return nil, nil
	}

	modules := legacy.ListModules()
	sort.Slice(modules, func(i, j int) bool { return modules[i].Name < modules[j].Name })
	candidates := modules[:0]
	seen := make(map[string]struct{}, len(modules))
	autostartHints := 0
	for _, old := range modules {
		name := old.Name
		if len(name) > maxPortableLibraryAliasBytes {
			log.Printf("Compatibility notice: skipped legacy Dexus registry containing an oversized alias")
			return nil, nil
		}
		if !moduleNameRe.MatchString(name) {
			// Blocked is an alias-interpreted retry field. Never persist raw
			// attacker-controlled names that its protected reader must reject.
			log.Printf("Compatibility notice: skipped invalid legacy Library alias %q", name)
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			log.Printf("Compatibility notice: skipped legacy Dexus registry containing duplicate alias %q", name)
			return nil, nil
		}
		seen[name] = struct{}{}
		candidates = append(candidates, old)
		if old.Autostart {
			autostartHints++
		}
		// One alias occupies Pending/Imported/Blocked, can later occupy one
		// ReceiptBlocks entry, and an autostart hint can coexist with both.
		// Reject the whole untrusted snapshot before any installed-tree I/O if
		// its worst-case protected record cannot remain bounded.
		if 2*len(candidates)+autostartHints > maxPortableLibraryBootstrapItems {
			log.Printf("Compatibility notice: skipped unbounded legacy Dexus registry")
			return nil, nil
		}
	}
	for _, old := range candidates {
		name := old.Name
		record.Pending = append(record.Pending, name)
		// This is only an untrusted request bit. Resume rechecks the installed
		// manifest before retaining it, and Dexus stays disabled until a signed
		// protected receipt succeeds.
		if old.Autostart {
			record.Autostart = append(record.Autostart, name)
		}
	}
	if raw, err := json.Marshal(record); err != nil || int64(len(raw)) > maxPortableLibraryBootstrapBytes {
		log.Printf("Compatibility notice: skipped legacy Dexus registry whose sealed record is too large")
		return nil, nil
	}
	// Seal the complete candidate set before the first protected-registry
	// mutation. If Dexus persistence or the final marker write is interrupted,
	// the next start resumes this immutable set without rereading the share.
	record.Phase = portableLibraryBootstrapPending
	if err := savePortableLibraryBootstrapRecord(markerPath, record); err != nil {
		return nil, err
	}
	return resumePortableLibraryBootstrap(protected, installedRoot, markerPath, record)
}

func readPortableLegacyDexusSnapshot(path string, expected os.FileInfo) (*dexussrv.Server, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxPortableLegacyDexusBytes || !os.SameFile(expected, info) {
		return nil, fmt.Errorf("legacy Dexus registry is not the bounded regular file that was inspected")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxPortableLegacyDexusBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxPortableLegacyDexusBytes {
		return nil, fmt.Errorf("legacy Dexus registry exceeds %d bytes", maxPortableLegacyDexusBytes)
	}

	// Parse the immutable bounded bytes, not the share path. Besides bounding
	// memory, this closes the Lstat/open/parse replacement window.
	tmp, err := os.CreateTemp("", "multidex-legacy-dexus-*.yml")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	return dexussrv.NewFromFile(tmpPath)
}

func resumePortableLibraryBootstrap(protected *dexussrv.Server, installedRoot, markerPath string, record portableLibraryBootstrapRecord) ([]string, error) {
	imported := make([]string, 0, len(record.Pending))
	blocked := append([]string(nil), record.Blocked...)
	remaining := make([]string, 0)
	autostartEligible := make(map[string]bool, len(record.Autostart))
	for _, name := range record.Pending {
		installDir := filepath.Join(installedRoot, name)
		info, infoErr := os.Lstat(installDir)
		manifest, manifestErr := installer.ReadInstalledManifest(installDir)
		validInstall := infoErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && manifestErr == nil && manifest.Name == name
		if !validInstall {
			remaining = append(remaining, name)
			continue
		}
		command, _, commandErr := installer.InstalledCommand(manifest, installDir)
		if commandErr != nil {
			remaining = append(remaining, name)
			continue
		}
		if manifest.Autostart && portableAliasPresent(record.Autostart, name) {
			autostartEligible[name] = true
		}
		// A pending marker proves that the registry was empty before this sealed
		// set began. An existing candidate is therefore a persisted pre-crash
		// import (or a later authoritative local edit); preserve it verbatim.
		if current, err := protected.GetModuleConfig(name); err == nil && current != nil {
			imported = append(imported, name)
			continue
		}
		if err := protected.RegisterModuleWithConsole(name, manifest.Version, command, installDir, false, manifest.Frontend, manifest.Console); err != nil {
			// This is protected-state persistence, not rejected legacy input.
			// Keep the pending marker intact so a transient local failure cannot
			// permanently consume the remaining sealed candidates.
			return nil, fmt.Errorf("persist protected Library entry %q: %w", name, err)
		}
		imported = append(imported, name)
		if portableAliasPresent(record.Autostart, name) {
			log.Printf("Compatibility: imported Library entry %q with autostart deferred until its protected receipt", name)
		}
	}

	record.Imported = appendUniquePortableAliases(record.Imported, imported...)
	record.Blocked = blocked
	autostart := record.Autostart[:0]
	for _, name := range record.Autostart {
		switch {
		case portableAliasPresent(remaining, name):
			autostart = append(autostart, name)
		case autostartEligible[name]:
			autostart = append(autostart, name)
		case portableAliasPresent(record.Imported, name) && !portableAliasPresent(record.Pending, name):
			// This alias was validated and imported during an earlier pending
			// pass; it is absent from this pass's remaining candidate set.
			autostart = append(autostart, name)
		}
	}
	record.Autostart = autostart
	if len(remaining) != 0 {
		record.Phase = portableLibraryBootstrapPending
		record.Pending = remaining
		if err := savePortableLibraryBootstrapRecord(markerPath, record); err != nil {
			return nil, err
		}
		log.Printf("Compatibility: Library import remains pending (%d imported, %d awaiting installed package)", len(record.Imported), len(record.Pending))
		return append([]string(nil), record.Imported...), nil
	}

	record.Phase = portableLibraryBootstrapComplete
	record.Pending = nil
	if err := savePortableLibraryBootstrapRecord(markerPath, record); err != nil {
		return nil, err
	}
	log.Printf("Compatibility: sanitized one-time Library import completed (%d imported, %d blocked)", len(record.Imported), len(record.Blocked))
	return append([]string(nil), record.Imported...), nil
}

func appendUniquePortableAliases(names []string, additions ...string) []string {
	for _, name := range additions {
		if !portableAliasPresent(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func readPortableLibraryBootstrapRecord(path string) (portableLibraryBootstrapRecord, error) {
	raw, err := securematerial.ReadBounded(path, maxPortableLibraryBootstrapBytes)
	if err != nil {
		return portableLibraryBootstrapRecord{}, err
	}
	var record portableLibraryBootstrapRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return portableLibraryBootstrapRecord{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) || record.Schema != 1 {
		return portableLibraryBootstrapRecord{}, fmt.Errorf("portable Library bootstrap record is invalid")
	}
	if err := validatePortableLibraryBootstrapRecord(record); err != nil {
		return portableLibraryBootstrapRecord{}, err
	}
	return record, nil
}

func validatePortableLibraryBootstrapRecord(record portableLibraryBootstrapRecord) error {
	if record.Schema != 1 {
		return fmt.Errorf("portable Library bootstrap record is invalid")
	}
	if len(record.Pending)+len(record.Imported)+len(record.Blocked)+len(record.Autostart)+len(record.ReceiptBlocks) > maxPortableLibraryBootstrapItems {
		return fmt.Errorf("portable Library bootstrap record is unbounded")
	}
	if record.Phase != "" && record.Phase != portableLibraryBootstrapPending && record.Phase != portableLibraryBootstrapComplete {
		return fmt.Errorf("portable Library bootstrap record has an invalid phase")
	}
	if record.Phase != portableLibraryBootstrapPending && len(record.Pending) != 0 {
		return fmt.Errorf("portable Library bootstrap record has candidates outside a pending import")
	}
	primary := make(map[string]string, len(record.Pending)+len(record.Imported)+len(record.Blocked))
	for _, set := range []struct {
		name    string
		aliases []string
	}{{"pending", record.Pending}, {"imported", record.Imported}, {"blocked", record.Blocked}} {
		for _, name := range set.aliases {
			if len(name) > maxPortableLibraryAliasBytes || !moduleNameRe.MatchString(name) {
				return fmt.Errorf("portable Library bootstrap record contains an invalid alias")
			}
			if previous, exists := primary[name]; exists {
				return fmt.Errorf("portable Library bootstrap alias %q appears in both %s and %s", name, previous, set.name)
			}
			primary[name] = set.name
		}
	}
	autostart := make(map[string]struct{}, len(record.Autostart))
	for _, name := range record.Autostart {
		state, exists := primary[name]
		if !exists || state == "blocked" {
			return fmt.Errorf("portable Library bootstrap autostart alias is outside the retry set")
		}
		if _, duplicate := autostart[name]; duplicate {
			return fmt.Errorf("portable Library bootstrap record contains a duplicate autostart alias")
		}
		autostart[name] = struct{}{}
	}
	for name, digest := range record.ReceiptBlocks {
		decoded, err := hex.DecodeString(digest)
		if primary[name] != "imported" || err != nil || len(decoded) != 32 || digest != strings.ToLower(digest) {
			return fmt.Errorf("portable Library bootstrap record contains an invalid receipt block")
		}
	}
	return nil
}

func savePortableLibraryBootstrapRecord(path string, record portableLibraryBootstrapRecord) error {
	if err := validatePortableLibraryBootstrapRecord(record); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, maxPortableLibraryBootstrapBytes)
}

func (s *Server) readPortableLibraryBootstrapState() (portableLibraryBootstrapRecord, error) {
	s.portableBootstrapMu.Lock()
	defer s.portableBootstrapMu.Unlock()
	return readPortableLibraryBootstrapRecord(filepath.Join(s.securityDir, "portable-library-bootstrap-v1.json"))
}

func (s *Server) updatePortableLibraryBootstrapState(update func(*portableLibraryBootstrapRecord) bool) error {
	s.portableBootstrapMu.Lock()
	defer s.portableBootstrapMu.Unlock()
	path := filepath.Join(s.securityDir, "portable-library-bootstrap-v1.json")
	record, err := readPortableLibraryBootstrapRecord(path)
	if err != nil {
		return err
	}
	if !update(&record) {
		return nil
	}
	return savePortableLibraryBootstrapRecord(path, record)
}

// consumePortableRuntimeMigrationState makes an explicit local lifecycle
// decision authoritative over the one-time legacy autostart/cache hints. The
// caller holds moduleOps for name, so compatibility cannot race this update.
func (s *Server) consumePortableRuntimeMigrationState(name string) error {
	err := s.updatePortableLibraryBootstrapState(func(record *portableLibraryBootstrapRecord) bool {
		changed := portableAliasPresent(record.Autostart, name)
		if changed {
			record.Autostart = removePortableAlias(record.Autostart, name)
		}
		if _, exists := record.ReceiptBlocks[name]; exists {
			delete(record.ReceiptBlocks, name)
			changed = true
		}
		return changed
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// retirePortableRuntimeMigrationState removes an alias from the compatibility
// retry set after an authoritative normal install or uninstall completed.
func (s *Server) retirePortableRuntimeMigrationState(name string) error {
	err := s.updatePortableLibraryBootstrapState(func(record *portableLibraryBootstrapRecord) bool {
		changed := false
		if portableAliasPresent(record.Pending, name) {
			record.Pending = removePortableAlias(record.Pending, name)
			changed = true
		}
		if portableAliasPresent(record.Imported, name) {
			record.Imported = removePortableAlias(record.Imported, name)
			changed = true
		}
		if portableAliasPresent(record.Autostart, name) {
			record.Autostart = removePortableAlias(record.Autostart, name)
			changed = true
		}
		if portableAliasPresent(record.Blocked, name) {
			record.Blocked = removePortableAlias(record.Blocked, name)
			changed = true
		}
		if _, exists := record.ReceiptBlocks[name]; exists {
			delete(record.ReceiptBlocks, name)
			changed = true
		}
		if record.Phase == portableLibraryBootstrapPending && len(record.Pending) == 0 {
			record.Phase = portableLibraryBootstrapComplete
			changed = true
		}
		return changed
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
