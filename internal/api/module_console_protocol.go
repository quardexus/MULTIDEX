// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/appcontract"
)

const (
	defaultConsoleProbePath  = "/_dexus/console"
	maxConsoleProbeBytes     = 16 << 10
	consoleProbeTimeout      = 1500 * time.Millisecond
	consoleProbeCacheSuccess = 60 * time.Second
)

// ModuleConsoleCapability describes whether a module supports native console
// mode under Multidex protocol 1.1 (or legacy consolekit declaration), and
// whether the running instance confirmed it at /_dexus/console.
type ModuleConsoleCapability struct {
	Module          string   `json:"module"`
	ProtocolVersion string   `json:"protocol_version"`
	Supported       bool     `json:"supported"`
	Declared        bool     `json:"declared"`
	Probed          bool     `json:"probed"`
	Running         bool     `json:"running"`
	Mode            string   `json:"mode,omitempty"`
	Renderer        string   `json:"renderer,omitempty"`
	Features        []string `json:"features,omitempty"`
}

type consoleProbeCacheKey struct {
	module string
	pid    int
	port   int
}

type consoleProbeCacheEntry struct {
	cap     ModuleConsoleCapability
	expires time.Time
}

var (
	consoleProbeMu    sync.Mutex
	consoleProbeCache = map[consoleProbeCacheKey]consoleProbeCacheEntry{}
)

func (s *Server) handleModuleConsoleCapability(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	info, found := s.moduleConsoleCapability(r.Context(), name, true)
	if !found {
		jsonErr(w, fmt.Sprintf("module %q not found", name), http.StatusNotFound)
		return
	}
	jsonOK(w, info)
}

func (s *Server) moduleConsoleCapability(ctx context.Context, name string, allowProbe bool) (ModuleConsoleCapability, bool) {
	var mod dexussrv.ModuleInfo
	found := false
	for _, candidate := range s.dexus.ListModules() {
		if candidate.Name == name {
			mod = candidate
			found = true
			break
		}
	}
	if !found {
		return ModuleConsoleCapability{}, false
	}

	out := ModuleConsoleCapability{
		Module:          name,
		ProtocolVersion: appcontract.StandardVersion,
		Running:         mod.Status == "running",
	}
	probePath := defaultConsoleProbePath
	if mod.Console != nil && mod.Console.Interactive() {
		out.Declared = true
		out.Supported = true
		out.Mode = mod.Console.Mode
		out.Renderer = mod.Console.Renderer
	}
	if s.appRegistry != nil {
		if app, ok := s.appRegistry.Describe(name); ok {
			if app.ProtocolVersion != "" {
				out.ProtocolVersion = app.ProtocolVersion
			}
			if app.ConsoleContract != nil {
				out.Declared = true
				out.Supported = app.ConsoleContract.Supported && mod.Console != nil && mod.Console.Interactive()
				if app.ConsoleContract.Mode != "" {
					out.Mode = app.ConsoleContract.Mode
				}
				if app.ConsoleContract.Renderer != "" {
					out.Renderer = app.ConsoleContract.Renderer
				}
				if app.ConsoleContract.Endpoint != "" {
					probePath = app.ConsoleContract.Endpoint
				}
				out.Features = append([]string(nil), app.ConsoleContract.Features...)
			}
		}
	}
	if !allowProbe || !out.Running || mod.Port <= 0 || !strings.HasPrefix(probePath, "/") {
		return out, true
	}

	key := consoleProbeCacheKey{module: name, pid: mod.PID, port: mod.Port}
	consoleProbeMu.Lock()
	if cached, ok := consoleProbeCache[key]; ok && time.Now().Before(cached.expires) {
		consoleProbeMu.Unlock()
		return cached.cap, true
	}
	consoleProbeMu.Unlock()

	if probed, ok := probeModuleConsoleEndpoint(ctx, mod.Port, probePath); ok {
		out.Probed = true
		if probed.ProtocolVersion != "" {
			out.ProtocolVersion = probed.ProtocolVersion
		}
		if probed.Mode != "" {
			out.Mode = probed.Mode
		}
		if probed.Renderer != "" {
			out.Renderer = probed.Renderer
		}
		if len(probed.Features) > 0 {
			out.Features = append([]string(nil), probed.Features...)
		}
		// Live endpoint cannot claim console support without a declared native launch.
		if !out.Declared {
			out.Supported = false
		} else {
			out.Supported = out.Supported && probed.Supported
		}
		consoleProbeMu.Lock()
		maps.DeleteFunc(consoleProbeCache, func(_ consoleProbeCacheKey, old consoleProbeCacheEntry) bool { return time.Now().After(old.expires) })
		consoleProbeCache[key] = consoleProbeCacheEntry{cap: out, expires: time.Now().Add(consoleProbeCacheSuccess)}
		consoleProbeMu.Unlock()
	}
	return out, true
}

func probeModuleConsoleEndpoint(ctx context.Context, port int, path string) (ModuleConsoleCapability, bool) {
	pctx, cancel := context.WithTimeout(ctx, consoleProbeTimeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return ModuleConsoleCapability{}, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ModuleConsoleCapability{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ModuleConsoleCapability{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConsoleProbeBytes+1))
	if err != nil || len(body) > maxConsoleProbeBytes {
		return ModuleConsoleCapability{}, false
	}
	var payload struct {
		ProtocolVersion string   `json:"protocol_version"`
		Supported       bool     `json:"supported"`
		Mode            string   `json:"mode"`
		Renderer        string   `json:"renderer"`
		Features        []string `json:"features"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ModuleConsoleCapability{}, false
	}
	return ModuleConsoleCapability{
		ProtocolVersion: payload.ProtocolVersion,
		Supported:       payload.Supported,
		Mode:            payload.Mode,
		Renderer:        payload.Renderer,
		Features:        payload.Features,
	}, true
}
