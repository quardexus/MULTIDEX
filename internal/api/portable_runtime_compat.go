// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
)

// Domain-separated SHA-256 digests of the seven legacy pre-lineage bundle
// aliases whose exact installed+archived signed revision receives a one-time
// per-alias TOFU receipt during the protected Library import. This does not
// add their key to global author trust and cannot authorize another alias or
// later revision.
var portableLegacyLocalAliasHashes = map[string]bool{
	"91d5877ef3b72a7f7cd6e4495058b9379e0e63f259e604ffc53fe44f9d472e4a": true,
	"f0c03c8582629354d50a686d8eab4d8ba3ba62e320f9a028557efb1253220ad9": true,
	"c72d09dbdb52f1beea96a75e8a3d411241579da199eb84212ab978e535c6ba19": true,
	"64b5db909e9d7354ee1efb5fccb73591d50287a7dbe76db5441893c0a58494a9": true,
	"a648c88d31b2bdbb93e6001b8641880bab7eb45107954f352c0a5828de0cac15": true,
	"d0b22ff93690ca5248e464f1a0f02eecdd19a493e729e203764349f2a57a39ff": true,
	"99401f834899d2ea966923ee06d97912355f88e573a491c70d5c17f69ccee660": true,
}

func isPortableLegacyLocalAlias(name string) bool {
	sum := sha256.Sum256([]byte("portable-legacy-local-alias-v1:" + name))
	return portableLegacyLocalAliasHashes[hex.EncodeToString(sum[:])]
}

const portableLegacyLocalAuthorKey = "nF5SpolYsPnt4adS5o3fgBSkaqHOk9n7Pr3rvLY9Am4"

// The 0.5.99 installer moved live modules into the protected runtime before
// Media Manager declared runtime.state_files. On the 0.6.0 return to the
// portable catalog, preserve only its real SQLite database set. Test databases
// and every executable/script path remain deliberately outside this policy.
var portableProtectedRuntimeStateFiles = map[string][]string{
	"media-manager": {
		"bin/media.db",
		"bin/media.db-journal",
		"bin/media.db-shm",
		"bin/media.db-wal",
	},
}

var errPortableReceiptDeterministic = errors.New("portable receipt identity is deterministically blocked")

func deterministicPortableReceiptError(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", errPortableReceiptDeterministic, fmt.Sprintf(format, args...))
}

// extendPortableRuntimeCompatibilitySet recovers the exact 0.5.99 upgrade
// case where the protected Dexus registry and lineage already exist but still
// point at securityDir/runtime/installed. It never discovers aliases from the
// executable-adjacent registry: only an existing protected config+receipt pair
// at that one known old root can enter the retry set. This also heals an empty
// marker written by an intermediate compatibility build.
func (s *Server) extendPortableRuntimeCompatibilitySet(imported []string) ([]string, error) {
	known := make(map[string]bool, len(imported))
	for _, name := range imported {
		known[name] = true
	}
	candidates := make([]string, 0)
	for _, module := range s.dexus.ListModules() {
		name := module.Name
		if known[name] || !moduleNameRe.MatchString(name) {
			continue
		}
		lineage, ok := s.moduleLineages.entry(name)
		if !ok || lineage.Tombstoned || !portableRuntimeReceiptHasCore(name, lineage) {
			continue
		}
		oldRuntime := filepath.Join(s.securityDir, "runtime", "installed", name)
		if !securematerial.PathsEqual(lineage.WorkDir, oldRuntime) {
			continue
		}
		configured, configErr := s.dexus.GetModuleConfig(name)
		if configErr != nil || configured == nil {
			continue
		}
		portableRuntime := filepath.Join(s.installedAppsDir(), name)
		if !securematerial.PathsEqual(configured.WorkDir, oldRuntime) &&
			!securematerial.PathsEqual(configured.WorkDir, portableRuntime) {
			continue
		}
		known[name] = true
		candidates = append(candidates, name)
	}
	if len(candidates) == 0 {
		return append([]string(nil), imported...), nil
	}
	record, err := s.readPortableLibraryBootstrapState()
	if err != nil {
		return nil, err
	}
	if len(record.Imported)+len(record.Blocked)+len(record.Autostart)+len(record.ReceiptBlocks)+len(candidates) > 4096 {
		return nil, fmt.Errorf("portable Library compatibility set is unbounded")
	}
	sort.Strings(candidates)
	if err := s.updatePortableLibraryBootstrapState(func(current *portableLibraryBootstrapRecord) bool {
		present := make(map[string]bool, len(current.Imported))
		for _, name := range current.Imported {
			present[name] = true
		}
		changed := false
		for _, name := range candidates {
			if present[name] {
				continue
			}
			current.Imported = append(current.Imported, name)
			present[name] = true
			changed = true
		}
		if changed {
			sort.Strings(current.Imported)
		}
		return changed
	}); err != nil {
		return nil, err
	}
	updated, err := s.readPortableLibraryBootstrapState()
	if err != nil {
		return nil, err
	}
	return append([]string(nil), updated.Imported...), nil
}

// bootstrapPortableRuntimeReceipts restores the protected authorization
// receipts that releases predating per-install namespaces did not have. It
// never copies or executes the portable tree. A receipt is created only when
// the installed files, archived .qbox and Dexus launch profile all describe
// the same signed revision. One bad legacy app is diagnostic-only and cannot
// hide the rest of the Library.
func (s *Server) bootstrapPortableRuntimeReceipts(names []string) {
	if s == nil || s.dexus == nil || s.store == nil || s.moduleLineages == nil {
		return
	}
	for _, name := range names {
		_, release, err := s.moduleOps.acquire(context.Background(), name)
		if err != nil {
			log.Printf("Compatibility notice: could not queue Library receipt for %q: %v", name, err)
			continue
		}
		record, recordErr := s.readPortableLibraryBootstrapState()
		if recordErr != nil {
			log.Printf("Compatibility notice: receipt retry cache unavailable for %q: %v", name, recordErr)
		}
		wantsAutostart := recordErr == nil && portableAliasPresent(record.Autostart, name)
		installDir := filepath.Join(s.installedAppsDir(), name)
		current, hadCurrent := s.moduleLineages.entry(name)
		configured, configErr := s.dexus.GetModuleConfig(name)
		hasLiveReceipt := hadCurrent && !current.Tombstoned &&
			portableRuntimeReceiptHasCore(name, current) &&
			securematerial.PathsEqual(current.WorkDir, installDir) &&
			configErr == nil && configured != nil &&
			securematerial.PathsEqual(configured.WorkDir, installDir) &&
			subtle.ConstantTimeCompare([]byte(configured.Command), []byte(current.Command)) == 1
		hasReceiptBlock := recordErr == nil && record.ReceiptBlocks[name] != ""
		if hasLiveReceipt && recordErr == nil && !wantsAutostart && !hasReceiptBlock {
			if portableAliasPresent(record.Imported, name) {
				if updateErr := s.updatePortableLibraryBootstrapState(func(current *portableLibraryBootstrapRecord) bool {
					if !portableAliasPresent(current.Imported, name) {
						return false
					}
					current.Imported = removePortableAlias(current.Imported, name)
					return true
				}); updateErr != nil {
					log.Printf("Compatibility notice: could not retire completed Library receipt for %q: %v", name, updateErr)
				}
			}
			release()
			continue
		}
		signatureKey := ""
		if !hasLiveReceipt {
			if digest, digestErr := installer.InstalledSignatureDigest(installDir); digestErr == nil {
				signatureKey = fmt.Sprintf("%x", digest[:])
			}
		}
		if signatureKey != "" && recordErr == nil && record.ReceiptBlocks[name] == signatureKey {
			release()
			log.Printf("Compatibility notice: Library entry %q remains blocked for the unchanged signed revision until reinstalled", name)
			continue
		}
		_, receiptErr := s.bootstrapPortableRuntimeReceipt(name)
		if receiptErr == nil {
			autostartApplied := false
			if wantsAutostart {
				if autostartErr := s.dexus.SetModuleAutostart(name, true); autostartErr != nil {
					log.Printf("Compatibility notice: could not restore autostart for %q: %v", name, autostartErr)
				} else {
					autostartApplied = true
				}
			}
			if recordErr == nil {
				updateErr := s.updatePortableLibraryBootstrapState(func(current *portableLibraryBootstrapRecord) bool {
					changed := false
					if _, exists := current.ReceiptBlocks[name]; exists {
						delete(current.ReceiptBlocks, name)
						changed = true
					}
					if autostartApplied && portableAliasPresent(current.Autostart, name) {
						current.Autostart = removePortableAlias(current.Autostart, name)
						changed = true
					}
					if !portableAliasPresent(current.Autostart, name) && portableAliasPresent(current.Imported, name) {
						current.Imported = removePortableAlias(current.Imported, name)
						changed = true
					}
					return changed
				})
				if updateErr != nil {
					log.Printf("Compatibility notice: could not persist receipt retry state for %q: %v", name, updateErr)
					if autostartApplied {
						_ = s.dexus.SetModuleAutostart(name, false)
					}
				}
			}
		} else if signatureKey != "" && errors.Is(receiptErr, errPortableReceiptDeterministic) && recordErr == nil {
			if updateErr := s.updatePortableLibraryBootstrapState(func(current *portableLibraryBootstrapRecord) bool {
				if current.ReceiptBlocks == nil {
					current.ReceiptBlocks = make(map[string]string)
				}
				if current.ReceiptBlocks[name] == signatureKey {
					return false
				}
				current.ReceiptBlocks[name] = signatureKey
				return true
			}); updateErr != nil {
				log.Printf("Compatibility notice: could not persist receipt block for %q: %v", name, updateErr)
			}
		}
		release()
		if receiptErr != nil {
			log.Printf("Compatibility notice: Library entry %q remains visible but blocked until reinstalled: %v", name, receiptErr)
		}
	}
}

func portableAliasPresent(names []string, target string) bool {
	for _, name := range names {
		if name == target {
			return true
		}
	}
	return false
}

func removePortableAlias(names []string, target string) []string {
	filtered := names[:0]
	for _, name := range names {
		if name != target {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

// bootstrapPortableRuntimeReceipt returns true when it created a receipt or
// rebound the exact protected 0.5.99 receipt/config pair to the portable root.
// Existing portable receipts and tombstones are never rewritten.
func (s *Server) bootstrapPortableRuntimeReceipt(name string) (created bool, resultErr error) {
	if !moduleNameRe.MatchString(name) {
		return false, fmt.Errorf("invalid module alias")
	}
	current, hadCurrent := s.moduleLineages.entry(name)
	installDir := filepath.Join(s.installedAppsDir(), name)
	oldRuntime := filepath.Join(s.securityDir, "runtime", "installed", name)
	lineageAtPortable := false
	lineageAtLegacy := false
	if hadCurrent {
		if current.Tombstoned {
			return false, fmt.Errorf("protected uninstall tombstone is present")
		}
		if !portableRuntimeReceiptHasCore(name, current) {
			return false, fmt.Errorf("existing protected activation receipt is invalid")
		}
		lineageAtPortable = securematerial.PathsEqual(current.WorkDir, installDir)
		lineageAtLegacy = securematerial.PathsEqual(current.WorkDir, oldRuntime)
		if !lineageAtPortable && !lineageAtLegacy {
			return false, fmt.Errorf("existing activation workdir is not the known 0.5.99 protected-runtime location")
		}
		if lineageAtPortable {
			configured, configErr := s.dexus.GetModuleConfig(name)
			if configErr == nil && configured != nil &&
				securematerial.PathsEqual(configured.WorkDir, installDir) &&
				subtle.ConstantTimeCompare([]byte(configured.Command), []byte(current.Command)) == 1 {
				return false, nil
			}
		}
	}
	configured, err := s.dexus.GetModuleConfig(name)
	if err != nil || configured == nil {
		return false, fmt.Errorf("portable Dexus registry entry is missing")
	}
	runtimeSnapshot, err := s.captureModuleRuntime(name)
	if err != nil || runtimeSnapshot == nil {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("portable Dexus runtime snapshot is missing")
	}
	// Use the detached persistent snapshot from here on. The shared capture
	// path clones mutable fields and defensively strips any process-only
	// --<alias>-... suffix exposed by a compatible Dexus implementation.
	configured = &runtimeSnapshot.config

	var installedIdentity installer.SigResult
	var installedManifest *installer.Manifest
	var installedRevision [32]byte
	version := ""
	if hadCurrent {
		version = current.Version
	} else {
		installedIdentity, installedManifest, installedRevision, err = readPortableInstalledProof(installDir)
		if err != nil {
			return false, err
		}
		if !installedIdentity.Valid {
			return false, deterministicPortableReceiptError("installed package signature is invalid: %s", installedIdentity.Reason)
		}
		version = installedManifest.Version
	}

	archive, release, err := s.store.OpenRelease(name, version)
	if err != nil {
		return false, fmt.Errorf("open exact archived package: %w", err)
	}
	snapshot, snapshotErr := s.snapshotDexPackage(archive.Name())
	closeErr := archive.Close()
	if snapshotErr != nil {
		return false, fmt.Errorf("snapshot exact archived package: %w", snapshotErr)
	}
	defer snapshot.Close()
	if closeErr != nil {
		return false, fmt.Errorf("close archived package: %w", closeErr)
	}
	archivePath := snapshot.Path
	archiveManifest, err := installer.ReadManifestFromDex(archivePath)
	if err != nil || archiveManifest.Name != name || archiveManifest.Version != version || release.Version != version {
		if err != nil {
			return false, fmt.Errorf("read archived manifest: %w", err)
		}
		return false, deterministicPortableReceiptError("archived package identity differs from the installed alias/version")
	}
	expectedCommand, _, err := installer.InstalledCommand(archiveManifest, installDir)
	if err != nil {
		return false, fmt.Errorf("derive archived launch command: %w", err)
	}
	expectedOldCommand, _, err := installer.InstalledCommand(archiveManifest, oldRuntime)
	if err != nil {
		return false, fmt.Errorf("derive legacy protected-runtime command: %w", err)
	}
	if configured.Version != "" && configured.Version != archiveManifest.Version {
		return false, deterministicPortableReceiptError("registry version %q differs from signed version %q", configured.Version, archiveManifest.Version)
	}
	if configured.Frontend != archiveManifest.Frontend {
		return false, deterministicPortableReceiptError("registry frontend differs from the signed manifest")
	}
	configAtPortable := securematerial.PathsEqual(configured.WorkDir, installDir) &&
		subtle.ConstantTimeCompare([]byte(configured.Command), []byte(expectedCommand)) == 1
	configAtLegacy := securematerial.PathsEqual(configured.WorkDir, oldRuntime) &&
		subtle.ConstantTimeCompare([]byte(configured.Command), []byte(expectedOldCommand)) == 1
	switch {
	case lineageAtLegacy && (configAtLegacy || configAtPortable):
		// configAtPortable is the recoverable crash state after Dexus persisted
		// the rebind but before the protected lineage write completed.
	case lineageAtPortable && configAtPortable:
	case !hadCurrent && configAtPortable:
		if len(configured.Args) != 0 || len(configured.Env) != 0 || len(configured.SecretEnvKeys) != 0 || len(configured.Parameters) != 0 {
			return false, fmt.Errorf("registry contains launch fields outside the sanitized signed profile")
		}
	default:
		return false, deterministicPortableReceiptError("registry command/workdir does not match the protected lineage migration state")
	}
	if !reflect.DeepEqual(runtimeSnapshot.console, archiveManifest.Console) {
		return false, deterministicPortableReceiptError("registry console differs from the signed manifest")
	}
	archiveIdentity, err := verifyRequiredPackageSignature(archivePath)
	if err != nil {
		return false, fmt.Errorf("verify exact archived package: %w", err)
	}
	if s.authors == nil || !s.authors.trusted(archiveIdentity.Fingerprint, archiveIdentity.AuthorKey) {
		if !isPortableLegacyLocalAlias(name) || subtle.ConstantTimeCompare([]byte(archiveIdentity.AuthorKey), []byte(portableLegacyLocalAuthorKey)) != 1 {
			return false, deterministicPortableReceiptError("publisher is not trusted and alias is outside the one-time local compatibility set")
		}
		log.Printf("Compatibility: applying exact per-alias TOFU for legacy local Library entry %q", name)
	}
	archiveRevision, err := installer.DexSignatureDigest(archivePath)
	if err != nil {
		return false, fmt.Errorf("digest archived signature: %w", err)
	}
	packageDigest := fmt.Sprintf("%x", snapshot.SHA256[:])
	revision := base64.RawURLEncoding.EncodeToString(archiveRevision[:])
	if hadCurrent {
		expectedLineageCommand := expectedCommand
		if lineageAtLegacy {
			expectedLineageCommand = expectedOldCommand
		}
		exact := current.Publisher == archiveIdentity.Fingerprint &&
			subtle.ConstantTimeCompare([]byte(current.AuthorKey), []byte(archiveIdentity.AuthorKey)) == 1 &&
			current.Revision == revision && current.PackageDigest == strings.ToLower(packageDigest) &&
			current.Version == archiveManifest.Version && current.Command == expectedLineageCommand
		if !exact {
			return false, deterministicPortableReceiptError("existing protected activation lineage differs from the exact portable revision")
		}
	} else {
		if archiveIdentity.AuthorKey != installedIdentity.AuthorKey || archiveIdentity.Fingerprint != installedIdentity.Fingerprint ||
			subtle.ConstantTimeCompare(installedRevision[:], archiveRevision[:]) != 1 {
			return false, deterministicPortableReceiptError("archived signed revision differs from the installed tree")
		}
	}

	portableMatches, matchErr := portableInstalledMatchesArchive(installDir, archiveManifest, archiveIdentity, archiveRevision)
	if matchErr != nil {
		return false, matchErr
	}
	if !lineageAtLegacy && !portableMatches {
		return false, deterministicPortableReceiptError("portable installed tree differs from the protected archived revision")
	}

	stateFiles := portableProtectedRuntimeStateFiles[name]
	copyProtectedState := false
	if lineageAtLegacy && len(stateFiles) > 0 {
		oldInfo, oldErr := os.Lstat(oldRuntime)
		switch {
		case oldErr == nil:
			if !oldInfo.IsDir() || oldInfo.Mode()&os.ModeSymlink != 0 {
				return false, fmt.Errorf("protected runtime state source is not a real directory")
			}
			copyProtectedState = true
		case errors.Is(oldErr, os.ErrNotExist):
		default:
			return false, fmt.Errorf("inspect protected runtime state source: %w", oldErr)
		}
	}

	var installTx *installer.InstallTransaction
	if lineageAtLegacy && (!portableMatches || copyProtectedState) {
		installTx, err = installer.StageInstallVerified(archivePath, s.installedAppsDir(), archiveIdentity, strings.ToLower(packageDigest))
		if err != nil {
			return false, fmt.Errorf("stage protected archived revision into portable runtime: %w", err)
		}
		defer func() {
			if rollbackErr := installTx.Rollback(); rollbackErr != nil && resultErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("rollback portable runtime recovery: %w", rollbackErr))
			}
		}()
		stagedIdentity, stagedErr := installer.VerifyInstalledIdentity(installTx.Result.InstallDir)
		if stagedErr != nil || !stagedIdentity.Valid ||
			stagedIdentity.Fingerprint != archiveIdentity.Fingerprint ||
			subtle.ConstantTimeCompare([]byte(stagedIdentity.AuthorKey), []byte(archiveIdentity.AuthorKey)) != 1 {
			if stagedErr != nil {
				return false, fmt.Errorf("verify staged portable package identity: %w", stagedErr)
			}
			return false, fmt.Errorf("staged portable package identity differs from the protected archive")
		}
		stagedRevision, stagedErr := installer.InstalledSignatureDigest(installTx.Result.InstallDir)
		if stagedErr != nil || subtle.ConstantTimeCompare(stagedRevision[:], archiveRevision[:]) != 1 {
			if stagedErr != nil {
				return false, fmt.Errorf("digest staged portable package revision: %w", stagedErr)
			}
			return false, fmt.Errorf("staged portable package revision differs from the protected archive")
		}
		if copyProtectedState {
			if err := installTx.PreserveRuntimeStateFrom(oldRuntime, stateFiles, archiveIdentity, archiveRevision); err != nil {
				return false, fmt.Errorf("preserve protected runtime state: %w", err)
			}
		}
		if err := installTx.Activate(); err != nil {
			return false, fmt.Errorf("activate recovered portable package: %w", err)
		}
		if !securematerial.PathsEqual(installTx.Result.InstallDir, installDir) ||
			subtle.ConstantTimeCompare([]byte(installTx.Result.Command), []byte(expectedCommand)) != 1 {
			return false, fmt.Errorf("recovered portable package launch profile differs from the signed archive")
		}
	}

	var previousRuntime *moduleRuntimeSnapshot
	if lineageAtLegacy && configAtLegacy {
		previousRuntime = runtimeSnapshot
		next := runtimeSnapshot.config
		next.Command = expectedCommand
		next.WorkDir = installDir
		if err := s.dexus.SetModuleConfig(name, next); err != nil {
			return false, fmt.Errorf("persist portable Dexus launch profile: %w", err)
		}
	}
	rollback, err := s.moduleLineages.prepareInstall(
		name,
		archiveIdentity.Fingerprint,
		archiveIdentity.AuthorKey,
		revision,
		strings.ToLower(packageDigest),
		archiveManifest.Version,
		expectedCommand,
		installDir,
	)
	if err != nil {
		if previousRuntime != nil {
			if restoreErr := s.restoreModuleRuntime(name, previousRuntime); restoreErr != nil {
				return false, errors.Join(
					fmt.Errorf("persist compatibility activation receipt: %w", err),
					fmt.Errorf("restore protected Dexus launch profile: %w", restoreErr),
				)
			}
		}
		return false, fmt.Errorf("persist compatibility activation receipt: %w", err)
	}
	_ = rollback // the receipt is the successful compatibility transaction
	if installTx != nil {
		installTx.Commit()
		if s.appRegistry != nil {
			entry := s.appRegistry.RegisterManifest(*archiveManifest)
			if s.bus != nil {
				s.bus.Publish("bus_registry_changed", map[string]interface{}{
					"name": name, "revision": s.appRegistry.Revision(), "api_error": entry.APIError,
				})
			}
			s.notifyMCPListChanged()
		}
		if s.moduleTypes != nil {
			s.setModuleType(name, archiveManifest.Type)
		}
	}
	if lineageAtLegacy {
		log.Printf("Compatibility: rebound protected 0.5.99 runtime for Library entry %q v%s to the portable installation", name, archiveManifest.Version)
	} else {
		log.Printf("Compatibility: restored protected activation receipt for Library entry %q v%s", name, archiveManifest.Version)
	}
	return true, nil
}

func readPortableInstalledProof(installDir string) (installer.SigResult, *installer.Manifest, [32]byte, error) {
	info, err := os.Lstat(installDir)
	if err != nil {
		return installer.SigResult{}, nil, [32]byte{}, fmt.Errorf("inspect portable installed root: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return installer.SigResult{}, nil, [32]byte{}, fmt.Errorf("portable installed root is not a real directory")
	}
	identity, err := installer.VerifyInstalledIdentity(installDir)
	if err != nil {
		return installer.SigResult{}, nil, [32]byte{}, fmt.Errorf("verify portable installed signature: %w", err)
	}
	if !identity.Valid {
		return identity, nil, [32]byte{}, nil
	}
	manifest, err := installer.ReadInstalledManifest(installDir)
	if err != nil {
		return installer.SigResult{}, nil, [32]byte{}, fmt.Errorf("read portable installed manifest: %w", err)
	}
	revision, err := installer.InstalledSignatureDigest(installDir)
	if err != nil {
		return installer.SigResult{}, nil, [32]byte{}, fmt.Errorf("digest portable installed signature: %w", err)
	}
	return identity, manifest, revision, nil
}

func portableInstalledMatchesArchive(installDir string, manifest *installer.Manifest, identity installer.SigResult, revision [32]byte) (bool, error) {
	installedIdentity, installedManifest, installedRevision, err := readPortableInstalledProof(installDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !installedIdentity.Valid || installedManifest == nil {
		return false, nil
	}
	return installedManifest.Name == manifest.Name && installedManifest.Version == manifest.Version &&
		installedIdentity.Fingerprint == identity.Fingerprint &&
		subtle.ConstantTimeCompare([]byte(installedIdentity.AuthorKey), []byte(identity.AuthorKey)) == 1 &&
		subtle.ConstantTimeCompare(installedRevision[:], revision[:]) == 1, nil
}

func portableRuntimeReceiptHasCore(name string, receipt moduleLineage) bool {
	origin, err := base64.RawURLEncoding.DecodeString(receipt.OriginID)
	return receipt.Alias == name && err == nil && len(origin) == 24 &&
		strings.TrimSpace(receipt.Publisher) != "" && strings.TrimSpace(receipt.AuthorKey) != "" &&
		strings.TrimSpace(receipt.Revision) != "" && strings.TrimSpace(receipt.PackageDigest) != "" &&
		strings.TrimSpace(receipt.Version) != "" && strings.TrimSpace(receipt.WorkDir) != ""
}
