// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	moduleDatesLimit       = 4 << 20
	maxModuleInstallsNoted = 100
)

// moduleDateStore remembers when each package was installed here. It only
// informs: a lost or damaged file costs the dates and nothing else.
type moduleDateStore struct {
	mu        sync.Mutex
	path      string
	installed map[string]map[string]string // module, package SHA-256, time in UTC
}

func openModuleDateStore(path string) *moduleDateStore {
	store := &moduleDateStore{path: path, installed: map[string]map[string]string{}}
	raw, err := securematerial.ReadBounded(path, moduleDatesLimit)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Warning: module install dates are unreadable: %v", err)
		}
		return store
	}
	var saved map[string]map[string]string
	if err := json.Unmarshal(raw, &saved); err != nil {
		log.Printf("Warning: module install dates are damaged and start again: %v", err)
		return store
	}
	for name, dates := range saved {
		if dates != nil {
			store.installed[name] = dates
		}
	}
	return store
}

func (store *moduleDateStore) record(name, digest string, at time.Time) {
	digest = strings.ToLower(digest)
	if store == nil || name == "" || digest == "" {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	dates := store.installed[name]
	if dates == nil {
		dates = map[string]string{}
		store.installed[name] = dates
	}
	dates[digest] = at.UTC().Format(time.RFC3339)
	for len(dates) > maxModuleInstallsNoted {
		oldest := ""
		for candidate, when := range dates {
			if candidate != digest && (oldest == "" || when < dates[oldest]) {
				oldest = candidate
			}
		}
		delete(dates, oldest)
	}
	store.save()
}

func (store *moduleDateStore) forget(name string) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, known := store.installed[name]; known {
		delete(store.installed, name)
		store.save()
	}
}

func (store *moduleDateStore) installedAt(name, digest string) string {
	if store == nil {
		return ""
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.installed[name][strings.ToLower(digest)]
}

func (store *moduleDateStore) save() {
	raw, err := json.Marshal(store.installed)
	if err == nil {
		err = securematerial.AtomicWrite(store.path, raw, moduleDatesLimit)
	}
	if err != nil {
		log.Printf("Warning: module install dates were not saved: %v", err)
	}
}

// installedModuleDates tells when the active version was built and installed here.
func (s *Server) installedModuleDates(name, version string) (built, installed string) {
	if file, err := os.Open(filepath.Join(s.installedAppsDir(), name, installer.SignatureName)); err == nil {
		built = qdex.SignedBuildTime(file)
		file.Close()
	}
	return built, s.moduleDates.installedAt(name, s.activeModulePackageDigest(name, version))
}
