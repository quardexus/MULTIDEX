// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
)

const maxModuleLineageStoreBytes int64 = 1 << 20

type moduleLineage struct {
	ExecutionRevision   uint64   `json:"execution_revision,omitempty"`
	LaunchSHA256        string   `json:"launch_sha256,omitempty"`
	RuntimeEnvironments []string `json:"runtime_environments,omitempty"`
	ExecutionTarget     string   `json:"execution_target,omitempty"`
	Alias               string   `json:"alias"`
	OriginID            string   `json:"origin_id"`
	Publisher           string   `json:"publisher,omitempty"`
	AuthorKey           string   `json:"author_key,omitempty"`
	Revision            string   `json:"revision,omitempty"`
	PackageDigest       string   `json:"package_digest,omitempty"`
	Version             string   `json:"version,omitempty"`
	Command             string   `json:"command,omitempty"`
	CommandArgs         []string `json:"command_args,omitempty"`
	LaunchWorkDir       string   `json:"launch_work_dir,omitempty"`
	PackageFormat       string   `json:"package_format,omitempty"`
	WorkDir             string   `json:"work_dir,omitempty"`
	Tombstoned          bool     `json:"tombstoned,omitempty"`
}

type moduleLineageStore struct {
	mu      sync.RWMutex
	path    string
	entries map[string]moduleLineage
}

func openModuleLineageStore(path string) (*moduleLineageStore, error) {
	store := &moduleLineageStore{path: path, entries: make(map[string]moduleLineage)}
	raw, err := securematerial.ReadBounded(path, maxModuleLineageStoreBytes)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var saved []moduleLineage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("module lineage store must contain one JSON array")
	}
	if len(saved) > 4096 {
		return nil, fmt.Errorf("module lineage store has too many entries")
	}
	for _, entry := range saved {
		if entry.ExecutionTarget != "" && !qdex.ValidTarget(entry.ExecutionTarget) || len(entry.RuntimeEnvironments) > 64 {
			return nil, fmt.Errorf("module lineage has invalid execution bindings")
		}
		decoded, decodeErr := base64.RawURLEncoding.DecodeString(entry.OriginID)
		if !moduleNameRe.MatchString(entry.Alias) || decodeErr != nil || len(decoded) != 24 ||
			(!entry.Tombstoned && (strings.TrimSpace(entry.Publisher) == "" || strings.TrimSpace(entry.AuthorKey) == "" || strings.TrimSpace(entry.Revision) == "" || strings.TrimSpace(entry.PackageDigest) == "" || strings.TrimSpace(entry.WorkDir) == "")) {
			return nil, fmt.Errorf("module lineage store contains an invalid entry")
		}
		if _, exists := store.entries[entry.Alias]; exists {
			return nil, fmt.Errorf("module lineage store contains duplicate aliases")
		}
		store.entries[entry.Alias] = entry
	}
	return store, nil
}

func newModuleOriginID() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func cloneModuleLineages(source map[string]moduleLineage) map[string]moduleLineage {
	clone := make(map[string]moduleLineage, len(source)+1)
	for alias, entry := range source {
		entry.CommandArgs = append([]string(nil), entry.CommandArgs...)
		entry.RuntimeEnvironments = slices.Clone(entry.RuntimeEnvironments)
		clone[alias] = entry
	}
	return clone
}

func (store *moduleLineageStore) save(entries map[string]moduleLineage) error {
	saved := make([]moduleLineage, 0, len(entries))
	for _, entry := range entries {
		saved = append(saved, entry)
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].Alias < saved[j].Alias })
	raw, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(store.path, raw, maxModuleLineageStoreBytes)
}

func (store *moduleLineageStore) originID(alias string) (string, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry, ok := store.entries[alias]
	return entry.OriginID, ok && entry.OriginID != ""
}

func (store *moduleLineageStore) entry(alias string) (moduleLineage, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry, ok := store.entries[alias]
	entry.CommandArgs = append([]string(nil), entry.CommandArgs...)
	entry.RuntimeEnvironments = slices.Clone(entry.RuntimeEnvironments)
	return entry, ok
}

func (s *Server) appAuthorizationLineage(alias string) string {
	if s != nil && s.moduleLineages != nil {
		if lineage, ok := s.moduleLineages.originID(alias); ok {
			return "l1-" + lineage
		}
	}
	// Source modules are not package lineages, but their decisions still live
	// in this installation's namespaced stores and never collide with a managed
	// lineage introduced by install/activation.
	return "source-v1"
}

// prepareInstall persists an origin lineage before package activation and
// returns a rollback closure. Same-publisher updates preserve storage;
// publisher takeover rotates. A successful uninstall already rotated to a
// tombstone, so reinstall consumes that isolated origin without seeing the
// previous app's storage.
func (store *moduleLineageStore) prepareInstall(alias, publisher, authorKey, revision, packageDigest, version, command, workDir string) (func() error, error) {
	return store.prepareInstallWithLaunch(alias, publisher, authorKey, revision, packageDigest, version, command, workDir, nil, "")
}

type moduleExecutionBinding struct {
	Target       string
	Environments []string
}

func (store *moduleLineageStore) prepareInstallWithLaunch(alias, publisher, authorKey, revision, packageDigest, version, command, workDir string, launch *installer.ResolvedLaunch, packageFormat string, bindings ...moduleExecutionBinding) (func() error, error) {
	return store.prepareInstallEntry("", alias, publisher, authorKey, revision, packageDigest, version, command, workDir, launch, packageFormat, bindings...)
}

// prepareAccountInstallWithLaunch is prepareInstallWithLaunch for an update
// signed by another key of the Quardexus ID account the alias is pinned to.
// It is not a takeover: the origin stays, and with
// it the app's storage and the decisions keyed by its lineage. The origin is
// kept only while the receipt still names previousAuthorKey, the key the host
// checked the account against; otherwise it rotates as for any other key.
func (store *moduleLineageStore) prepareAccountInstallWithLaunch(previousAuthorKey, alias, publisher, authorKey, revision, packageDigest, version, command, workDir string, launch *installer.ResolvedLaunch, packageFormat string, bindings ...moduleExecutionBinding) (func() error, error) {
	if strings.TrimSpace(previousAuthorKey) == "" {
		return nil, fmt.Errorf("account continuity needs the previous author key")
	}
	return store.prepareInstallEntry(previousAuthorKey, alias, publisher, authorKey, revision, packageDigest, version, command, workDir, launch, packageFormat, bindings...)
}

func (store *moduleLineageStore) prepareInstallEntry(keepOriginFrom, alias, publisher, authorKey, revision, packageDigest, version, command, workDir string, launch *installer.ResolvedLaunch, packageFormat string, bindings ...moduleExecutionBinding) (func() error, error) {
	var commandArgs []string
	executionTarget := ""
	var environments []string
	if len(bindings) > 0 {
		executionTarget = bindings[0].Target
		environments = slices.Clone(bindings[0].Environments)
		slices.Sort(environments)
		environments = slices.Compact(environments)
	}
	if executionTarget != "" && !qdex.ValidTarget(executionTarget) || len(environments) > 64 {
		return nil, fmt.Errorf("invalid execution bindings")
	}
	launchWorkDir := ""
	launchDigest := ""
	if launch != nil {
		if launch.Target != "" {
			executionTarget = launch.Target
		}
		commandArgs = launch.Argv()
		launchWorkDir = launch.WorkDir
		if launch.Executable != command || launchWorkDir == "" {
			return nil, fmt.Errorf("invalid structured activation launch")
		}
	}
	if !moduleNameRe.MatchString(alias) || strings.TrimSpace(publisher) == "" || strings.TrimSpace(authorKey) == "" || strings.TrimSpace(revision) == "" || strings.TrimSpace(packageDigest) == "" || strings.TrimSpace(workDir) == "" {
		return nil, fmt.Errorf("invalid module lineage identity")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	previous, existed := store.entries[alias]
	entry := previous
	accountContinuity := keepOriginFrom != "" && existed && !previous.Tombstoned && previous.AuthorKey == keepOriginFrom
	if !existed || !previous.Tombstoned && (previous.Publisher != publisher || previous.AuthorKey != authorKey) && !accountContinuity {
		originID, err := newModuleOriginID()
		if err != nil {
			return nil, err
		}
		entry.OriginID = originID
	}
	if launch != nil {
		if launch.Container != nil {
			launch.Container.DataIdentity = entry.OriginID
		}
		launchDigest = resolvedLaunchDigest(launch)
	}
	if existed && !previous.Tombstoned && previous.Publisher == publisher && previous.AuthorKey == authorKey && previous.Revision == revision &&
		previous.PackageDigest == packageDigest && previous.Version == version && previous.Command == command && previous.WorkDir == workDir && previous.LaunchWorkDir == launchWorkDir && previous.PackageFormat == packageFormat && previous.ExecutionTarget == executionTarget && previous.LaunchSHA256 == launchDigest && slices.Equal(previous.CommandArgs, commandArgs) && slices.Equal(previous.RuntimeEnvironments, environments) {
		return nil, nil
	}
	next := cloneModuleLineages(store.entries)
	if entry.ExecutionRevision == ^uint64(0) {
		return nil, fmt.Errorf("execution revision exhausted")
	}
	entry.ExecutionRevision++
	entry.LaunchSHA256 = launchDigest
	entry.Alias, entry.Publisher, entry.AuthorKey, entry.Revision, entry.PackageDigest, entry.Version, entry.Command, entry.WorkDir, entry.Tombstoned =
		alias, publisher, authorKey, revision, packageDigest, version, command, workDir, false
	entry.CommandArgs, entry.LaunchWorkDir = commandArgs, launchWorkDir
	entry.PackageFormat = packageFormat
	entry.ExecutionTarget = executionTarget
	entry.RuntimeEnvironments = environments
	next[alias] = entry
	if err := store.save(next); err != nil {
		return nil, err
	}
	store.entries = next
	return func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		restored := cloneModuleLineages(store.entries)
		if existed {
			restored[alias] = previous
		} else {
			delete(restored, alias)
		}
		if err := store.save(restored); err != nil {
			return err
		}
		store.entries = restored
		return nil
	}, nil
}

func resolvedLaunchDigest(launch *installer.ResolvedLaunch) string {
	if launch == nil {
		return ""
	}
	raw, _ := json.Marshal(launch)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (store *moduleLineageStore) rotateForUninstall(alias string) (func() error, error) {
	if !moduleNameRe.MatchString(alias) {
		return nil, fmt.Errorf("invalid module alias")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	previous, existed := store.entries[alias]
	if existed && previous.Tombstoned {
		return nil, nil
	}
	originID, err := newModuleOriginID()
	if err != nil {
		return nil, err
	}
	next := cloneModuleLineages(store.entries)
	next[alias] = moduleLineage{Alias: alias, OriginID: originID, Tombstoned: true}
	if err := store.save(next); err != nil {
		return nil, err
	}
	store.entries = next
	return func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		restored := cloneModuleLineages(store.entries)
		if existed {
			restored[alias] = previous
		} else {
			delete(restored, alias)
		}
		if err := store.save(restored); err != nil {
			return err
		}
		store.entries = restored
		return nil
	}, nil
}
