// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/quardexus/agentkit"
)

type nativeCatalogCache struct {
	sync.Mutex
	entries map[string]nativeCatalogEntry
}
type nativeCatalogEntry struct {
	signature string
	archive   agentkit.NativeArchive
}

func (r *Registry) cachedLocalNativeArchive(installation agentkit.Installation) (agentkit.NativeArchive, error) {
	options, err := agentkit.DefaultNativeArchiveOptions(installation)
	if err != nil {
		return nil, err
	}
	for i := range options {
		if resolved, err := filepath.EvalSymlinks(options[i].Root); err == nil {
			options[i].Root = resolved
		}
	}
	raw, _ := json.Marshal(options)
	signature := string(raw)
	r.nativeCatalogs.Lock()
	defer r.nativeCatalogs.Unlock()
	key := installation.ID
	if entry, ok := r.nativeCatalogs.entries[key]; ok && entry.signature == signature {
		return entry.archive, nil
	}
	var archives []agentkit.NativeArchive
	for _, option := range options {
		archive, err := agentkit.OpenNativeArchive(option)
		if err != nil {
			return nil, err
		}
		archives = append(archives, archive)
	}
	archive, err := agentkit.JoinNativeArchives(archives)
	if err != nil {
		return nil, err
	}
	if r.nativeCatalogs.entries == nil {
		r.nativeCatalogs.entries = map[string]nativeCatalogEntry{}
	}
	r.nativeCatalogs.entries[key] = nativeCatalogEntry{signature: signature, archive: archive}
	return archive, nil
}

// OpenNativeArchive selects only configured host installations. API clients
// can never supply a store path, executable or arbitrary environment profile.
func (r *Registry) OpenNativeArchive(ctx context.Context, provider string) (agentkit.NativeArchive, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(provider, "cli:") {
		return nil, agentkit.ErrNotSupported
	}
	id := strings.TrimPrefix(provider, "cli:")
	for _, installed := range r.cliAgents(ctx) {
		if installed.ID != id {
			continue
		}
		if !installed.Detected || !installed.Supported {
			return nil, fmt.Errorf("native provider %s is not available", id)
		}
		if !supportsLocalCLI(id) {
			return nil, agentkit.ErrNotSupported
		}
		return r.cachedLocalNativeArchive(agentkit.Installation{ID: installed.ID, Kind: installed.Kind, Surface: installed.Surface, Protocol: installed.Protocol, Path: installed.Path, Version: installed.Version, Detected: installed.Detected})
	}
	return nil, agentkit.ErrNotSupported
}
