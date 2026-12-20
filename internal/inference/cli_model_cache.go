// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
)

// Discovery is shared by the picker, admission and each tool continuation.
// Cache only successful read-only facts, bound to the exact installation and
// requested model. In particular, the native default is its own cache entry.
type cliModelInstallationKey struct {
	ID       string
	Kind     agentkit.Kind
	Surface  agentkit.Surface
	Protocol agentkit.Protocol
	Path     string
	Version  string
	Detected bool
}

func toCLIModelInstallationKey(inst agentkit.Installation) cliModelInstallationKey {
	return cliModelInstallationKey{
		ID: inst.ID, Kind: inst.Kind, Surface: inst.Surface,
		Protocol: inst.Protocol, Path: inst.Path, Version: inst.Version,
		Detected: inst.Detected,
	}
}

func (k cliModelInstallationKey) installation() agentkit.Installation {
	return agentkit.Installation{
		ID: k.ID, Kind: k.Kind, Surface: k.Surface,
		Protocol: k.Protocol, Path: k.Path, Version: k.Version,
		Detected: k.Detected,
	}
}

type cliModelKey struct {
	installation cliModelInstallationKey
	model        string
	details      bool
}

type cliModelEntry struct {
	catalog agentkit.ModelCatalog
	until   time.Time // fresh for every caller until then
	saved   time.Time // when discovery produced it
}

type cliModelFlight struct {
	done    chan struct{}
	catalog agentkit.ModelCatalog
	err     error
}

const (
	cliModelTTL = time.Minute
	// AGY discovery starts the CLI three times (models, /model, /effort), about
	// ten seconds in all. Its model list and each named model's efforts change
	// with a CLI update, which changes the installation version in the key.
	// The native default's entry (model "") is the exception: which model that
	// is follows the user's own /model, /effort and settings.json, so it keeps
	// cliModelTTL and its persisted copy only serves the picker's preview.
	agyModelTTL = 30 * time.Minute
	// A picker may show a stale AGY catalog this old while it refreshes.
	cliModelMaxStale       = 7 * 24 * time.Hour
	cliModelRefreshTimeout = 2 * time.Minute
	cliModelDiskLimit      = 1 << 20
	cliModelDiskSchema     = "mdx-cli-model-catalogs/1"
)

type cliModelCache struct {
	mu      sync.Mutex
	entries map[cliModelKey]cliModelEntry
	pending map[cliModelKey]*cliModelFlight
	// path persists AGY entries across restarts; empty keeps them in memory.
	path    string
	loaded  bool
	writeMu sync.Mutex
}

func cliModelTTLFor(key cliModelKey) time.Duration {
	if key.installation.Kind == agentkit.KindAgyCLI && !(key.details && key.model == "") {
		return agyModelTTL
	}
	return cliModelTTL
}

func cliModelPersisted(key cliModelKey) bool {
	return key.installation.Kind == agentkit.KindAgyCLI
}

func cloneCLIModelCatalog(catalog agentkit.ModelCatalog) agentkit.ModelCatalog {
	catalog.Models = append([]agentkit.Model(nil), catalog.Models...)
	for i := range catalog.Models {
		item := &catalog.Models[i]
		item.SupportedEfforts = append([]agentkit.EffortOption(nil), item.SupportedEfforts...)
		if item.SupportsEffort != nil {
			value := *item.SupportsEffort
			item.SupportsEffort = &value
		}
	}
	return catalog
}

// load returns fresh facts or runs one shared discovery. It never serves an
// expired entry: admission and continuations validate against it.
func (c *cliModelCache) load(ctx context.Context, key cliModelKey, read func(context.Context) (agentkit.ModelCatalog, error)) (agentkit.ModelCatalog, error) {
	for {
		if err := ctx.Err(); err != nil {
			return agentkit.ModelCatalog{}, err
		}
		c.mu.Lock()
		c.loadDiskLocked()
		if entry, ok := c.entries[key]; ok && time.Now().Before(entry.until) {
			catalog := cloneCLIModelCatalog(entry.catalog)
			c.mu.Unlock()
			return catalog, nil
		}
		if flight := c.pending[key]; flight != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return agentkit.ModelCatalog{}, ctx.Err()
			case <-flight.done:
				// A cancelled picker must not cancel an independent admission.
				if errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded) {
					continue
				}
				return cloneCLIModelCatalog(flight.catalog), flight.err
			}
		}
		flight := c.startFlightLocked(key)
		c.mu.Unlock()

		catalog, err := read(ctx)
		abandoned := ctx.Err() != nil
		if abandoned {
			err = ctx.Err()
		}
		c.finishFlight(key, flight, catalog, err, abandoned)
		return cloneCLIModelCatalog(catalog), err
	}
}

// preview serves the model picker: fresh facts, else a stale entry within
// cliModelMaxStale while one shared discovery refreshes it in the background,
// else an ordinary load. A failed refresh drops the stale entry, so old facts
// are never revived after their source stopped confirming them.
func (c *cliModelCache) preview(ctx context.Context, key cliModelKey, read func(context.Context) (agentkit.ModelCatalog, error)) (agentkit.ModelCatalog, error) {
	if err := ctx.Err(); err != nil {
		return agentkit.ModelCatalog{}, err
	}
	c.mu.Lock()
	c.loadDiskLocked()
	entry, ok := c.entries[key]
	now := time.Now()
	if ok && !now.Before(entry.until) && now.Sub(entry.saved) < cliModelMaxStale {
		catalog := cloneCLIModelCatalog(entry.catalog)
		if c.pending[key] == nil {
			flight := c.startFlightLocked(key)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), cliModelRefreshTimeout)
				defer cancel()
				fresh, err := read(ctx)
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				c.finishFlight(key, flight, fresh, err, false)
			}()
		}
		c.mu.Unlock()
		return catalog, nil
	}
	c.mu.Unlock()
	return c.load(ctx, key, read)
}

// Called with mu held.
func (c *cliModelCache) startFlightLocked(key cliModelKey) *cliModelFlight {
	flight := &cliModelFlight{done: make(chan struct{})}
	if c.pending == nil {
		c.pending = make(map[cliModelKey]*cliModelFlight)
	}
	c.pending[key] = flight
	return flight
}

// finishFlight stores a successful discovery, or drops an expired entry whose
// source failed to confirm it. A flight abandoned by its caller's cancellation
// says nothing about the facts: it leaves a stale entry, in memory and on disk,
// to the picker's preview.
func (c *cliModelCache) finishFlight(key cliModelKey, flight *cliModelFlight, catalog agentkit.ModelCatalog, err error, abandoned bool) {
	c.mu.Lock()
	persist := false
	if err == nil {
		if c.entries == nil {
			c.entries = make(map[cliModelKey]cliModelEntry)
		}
		if _, exists := c.entries[key]; !exists && len(c.entries) >= 64 {
			for old := range c.entries {
				delete(c.entries, old)
				break
			}
		}
		now := time.Now()
		c.entries[key] = cliModelEntry{catalog: cloneCLIModelCatalog(catalog), until: now.Add(cliModelTTLFor(key)), saved: now}
		persist = cliModelPersisted(key)
	} else if entry, ok := c.entries[key]; ok && !abandoned && !time.Now().Before(entry.until) {
		delete(c.entries, key)
		persist = cliModelPersisted(key)
	}
	flight.catalog, flight.err = cloneCLIModelCatalog(catalog), err
	delete(c.pending, key)
	close(flight.done)
	c.mu.Unlock()
	if persist && c.path != "" {
		c.saveDisk()
	}
}

type cliModelDiskEntry struct {
	Installation agentkit.Installation `json:"installation"`
	Model        string                `json:"model,omitempty"`
	Details      bool                  `json:"details,omitempty"`
	Catalog      agentkit.ModelCatalog `json:"catalog"`
	Saved        time.Time             `json:"saved"`
}

type cliModelDiskFile struct {
	Schema  string              `json:"schema"`
	Entries []cliModelDiskEntry `json:"entries"`
}

// loadDiskLocked restores persisted AGY entries once. Their freshness counts
// from discovery, so a restart within the TTL needs no new CLI launches.
// Called with mu held.
func (c *cliModelCache) loadDiskLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.path == "" {
		return
	}
	file, err := os.Open(c.path)
	if err != nil {
		return
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, cliModelDiskLimit+1))
	if err != nil || len(raw) > cliModelDiskLimit {
		return
	}
	var stored cliModelDiskFile
	if json.Unmarshal(raw, &stored) != nil || stored.Schema != cliModelDiskSchema {
		return
	}
	now := time.Now()
	for _, item := range stored.Entries {
		key := cliModelKey{installation: toCLIModelInstallationKey(item.Installation), model: item.Model, details: item.Details}
		if !cliModelPersisted(key) || item.Saved.IsZero() || item.Saved.After(now) || now.Sub(item.Saved) >= cliModelMaxStale || len(item.Catalog.Models) == 0 {
			continue
		}
		if c.entries == nil {
			c.entries = make(map[cliModelKey]cliModelEntry)
		}
		if len(c.entries) >= 64 {
			break
		}
		c.entries[key] = cliModelEntry{catalog: cloneCLIModelCatalog(item.Catalog), until: item.Saved.Add(cliModelTTLFor(key)), saved: item.Saved}
	}
}

// Called with mu held.
func (c *cliModelCache) diskSnapshotLocked() []cliModelDiskEntry {
	snapshot := []cliModelDiskEntry{}
	for key, entry := range c.entries {
		if cliModelPersisted(key) {
			snapshot = append(snapshot, cliModelDiskEntry{Installation: key.installation.installation(), Model: key.model, Details: key.details,
				Catalog: cloneCLIModelCatalog(entry.catalog), Saved: entry.saved})
		}
	}
	return snapshot
}

// saveDisk replaces the file atomically with the entries current at write
// time, so serialized writers always leave the latest state. The cache is an
// accelerator: a write failure only means the next start discovers again.
func (c *cliModelCache) saveDisk() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	entries := c.diskSnapshotLocked()
	c.mu.Unlock()
	raw, err := json.Marshal(cliModelDiskFile{Schema: cliModelDiskSchema, Entries: entries})
	if err != nil || len(raw) > cliModelDiskLimit {
		return
	}
	dir := filepath.Dir(c.path)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	temp, err := os.CreateTemp(dir, filepath.Base(c.path)+".*.tmp")
	if err != nil {
		return
	}
	name := temp.Name()
	_, writeErr := temp.Write(raw)
	if errors.Join(writeErr, temp.Close()) != nil || os.Rename(name, c.path) != nil {
		_ = os.Remove(name)
	}
}
