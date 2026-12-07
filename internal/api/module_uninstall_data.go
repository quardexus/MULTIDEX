// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/securematerial"
)

// Omission keeps data, including calls from older clients. Only an explicit
// boolean can authorize removal; repeated/ambiguous query values are rejected
// before any lifecycle mutation.
func moduleUninstallDeleteData(r *http.Request) (bool, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, errors.New("invalid uninstall query")
	}
	values, exists := query["delete_data"]
	if !exists {
		return false, nil
	}
	if len(values) != 1 || values[0] != "true" && values[0] != "false" {
		return false, errors.New("delete_data must be true or false")
	}
	return values[0] == "true", nil
}

func (r *moduleRemoval) authorizeDataDeletion() error {
	if r == nil || r.markerPath == "" {
		return errors.New("protected uninstall marker is required")
	}
	raw, err := securematerial.ReadRecord(r.markerPath, maxModuleRemovalMarkerBytes)
	if err != nil {
		return err
	}
	var marker moduleRemovalMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return err
	}
	marker.DeleteData = true
	raw, err = json.Marshal(marker)
	if err != nil {
		return err
	}
	return securematerial.WriteRecord(r.markerPath, raw, maxModuleRemovalMarkerBytes)
}

// The marker survives a partial deletion and blocks reinstall until recovery
// finishes. Data is touched only after durable unregister; rollback never
// deletes it. No caller-supplied path is accepted.
func (s *Server) finalizeModuleDataDeletion(name string) error {
	entry, err := readStagedModuleRemoval(s.installedAppsDir(), s.securityDir, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !entry.deleteData {
		return nil
	}
	for _, dir := range []string{s.moduleDataDir(name), s.moduleRuntimeDir(name)} {
		if err := removeOwnedModuleData(dir, name); err != nil {
			return fmt.Errorf("remove module data: %w", err)
		}
	}
	return nil
}

func removeOwnedModuleData(dir, name string) error {
	if !validModuleAlias(name) || filepath.Base(dir) != name {
		return errors.New("invalid module data namespace")
	}
	parent := filepath.Dir(dir)
	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isPortableDexusReparsePoint(info) {
		return errors.New("module data parent is not a real directory")
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("module data parent changed during removal")
	}
	// Root confines recursive deletion; symlinks inside the namespace are
	// removed as links, never traversed into another module or user's files.
	if err := root.RemoveAll(name); err != nil {
		return err
	}
	return securematerial.SyncDirectory(parent)
}
