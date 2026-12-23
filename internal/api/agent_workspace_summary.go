// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const maxWorkspaceSummaryBytes = 2400

func classifyInstalledModuleProvider(installRoot, name, command string) string {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return "multidex.web"
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(cmd)), ".exe")
	switch {
	case base == "node" || base == "nodejs":
		return "multidex.node"
	case base == "python" || base == "python3" || base == "py" || strings.HasPrefix(base, "python3."):
		return "multidex.python"
	case base == "php":
		return "multidex.php"
	case base == "dotnet":
		return "multidex.dotnet"
	case base == "java" || base == "javaw":
		return "multidex.jvm"
	}
	if installRoot == "" || name == "" {
		return ""
	}
	raw, err := securematerial.ReadBounded(filepath.Join(installRoot, name, "manifest.json"), 64<<10)
	if err != nil {
		return ""
	}
	var manifest struct {
		Stack struct {
			ProviderID string `json:"provider_id"`
		} `json:"stack"`
		BuildSpec struct {
			ProviderID string `json:"provider_id"`
		} `json:"build_spec"`
		Runtime struct {
			Kind string `json:"kind"`
		} `json:"runtime"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	if manifest.Stack.ProviderID != "" {
		return manifest.Stack.ProviderID
	}
	if manifest.BuildSpec.ProviderID != "" {
		return manifest.BuildSpec.ProviderID
	}
	switch manifest.Runtime.Kind {
	case "go":
		return "multidex.go"
	case "node":
		return "multidex.node"
	case "python":
		return "multidex.python"
	case "php":
		return "multidex.php"
	case "rust":
		return "multidex.rust"
	case "cpp":
		return "multidex.cpp"
	case "dotnet":
		return "multidex.dotnet"
	case "jvm":
		return "multidex.jvm"
	}
	return ""
}

func (s *Server) installedAppCountsByStack() map[string]int {
	counts := map[string]int{}
	if s.dexus == nil {
		return counts
	}
	installRoot := s.installedAppsDir()
	for _, mod := range s.dexus.ListModules() {
		if providerID := classifyInstalledModuleProvider(installRoot, mod.Name, mod.Command); providerID != "" {
			counts[providerID]++
		}
	}
	return counts
}

// agentWorkspaceSummary produces a compact, read-only snapshot of ready
// development stacks, usage statistics, host target and installed app aliases
// so the agent can rank stack recommendations in one turn without first
// calling apps.list or stacks.list.
func (s *Server) agentWorkspaceSummary() string {
	m, err := s.developmentStackManager()
	if err != nil || m == nil {
		return ""
	}
	catalog, err := m.Catalog(shellStackOwner)
	if err != nil {
		return ""
	}
	appCounts := s.installedAppCountsByStack()
	envByProvider := map[string][]stackmanager.Environment{}
	for _, e := range catalog.Environments {
		if e.Status == "ready" && e.Target == catalog.HostTarget {
			envByProvider[e.ProviderID] = append(envByProvider[e.ProviderID], e)
		}
	}
	for id := range envByProvider {
		sort.Slice(envByProvider[id], func(i, j int) bool { return envByProvider[id][i].ID < envByProvider[id][j].ID })
	}

	var readyLines []string
	var unreadyGroups []string
	providers := append([]stackmanager.Provider(nil), catalog.Providers...)
	sort.Slice(providers, func(i, j int) bool { return providers[i].ID < providers[j].ID })
	for _, provider := range providers {
		var unreadyProfiles []stackmanager.Profile
		for _, prof := range provider.Profiles {
			usage := catalog.Preferences.Usage[prof.ID]
			apps := appCounts[provider.ID]
			displayName := prof.Name
			if variant := stackmanager.ProfileVariantLabel(provider, prof); variant != "" {
				displayName = provider.Name + " · " + variant
			}
			if provider.ID == "multidex.web" {
				readyLines = append(readyLines, fmt.Sprintf("- %s | %s | built-in | builds=%d | apps=%d", prof.ID, displayName, usage, apps))
				continue
			}
			var matched []stackmanager.Environment
			for _, e := range envByProvider[provider.ID] {
				if stackmanager.ProfileEnvironmentReady(prof.ID, e) {
					matched = append(matched, e)
				}
			}
			if len(matched) == 0 {
				unreadyProfiles = append(unreadyProfiles, prof)
				continue
			}
			chosen := matched[0]
			if defID := catalog.Preferences.Defaults[provider.ID]; defID != "" {
				for _, e := range matched {
					if e.ID == defID {
						chosen = e
						break
					}
				}
			}
			readyLines = append(readyLines, fmt.Sprintf("- %s | %s | %s (%s) | builds=%d | apps=%d", prof.ID, displayName, chosen.Version, chosen.Source, usage, apps))
		}
		if len(unreadyProfiles) > 0 {
			if len(provider.Profiles) > 1 {
				parts := make([]string, 0, len(unreadyProfiles))
				for _, prof := range unreadyProfiles {
					if variant := stackmanager.ProfileVariantLabel(provider, prof); variant != "" {
						parts = append(parts, fmt.Sprintf("%s [%s]", prof.ID, variant))
					} else {
						parts = append(parts, prof.ID)
					}
				}
				unreadyGroups = append(unreadyGroups, fmt.Sprintf("%s (%s)", provider.Name, strings.Join(parts, ", ")))
			} else {
				unreadyGroups = append(unreadyGroups, unreadyProfiles[0].ID)
			}
		}
	}

	var aliases []string
	if s.dexus != nil {
		mods := s.dexus.ListModules()
		sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
		for _, mod := range mods {
			kind := "backend"
			if strings.TrimSpace(mod.Command) == "" {
				kind = "web"
			}
			aliases = append(aliases, mod.Name+" ("+kind+")")
		}
	}

	var b strings.Builder
	b.WriteString("Current Multidex environment snapshot (host-observed, read-only; use directly for new-app stack ranking and alias selection instead of calling apps.list or stacks.list first):\n")
	b.WriteString("Host target: " + catalog.HostTarget + "\n")
	b.WriteString(s.plexusSummary())
	if len(readyLines) > 0 {
		b.WriteString("Ready stacks (profile_id | name | environment | usage_builds | installed_apps):\n")
		for _, line := range readyLines {
			b.WriteString(line + "\n")
		}
	}
	if len(unreadyGroups) > 0 {
		b.WriteString("Other registered stacks (not ready on host): " + strings.Join(unreadyGroups, "; ") + "\n")
	}
	if len(aliases) > 0 {
		const maxAliases = 32
		shown := aliases
		extra := 0
		if len(shown) > maxAliases {
			extra = len(shown) - maxAliases
			shown = shown[:maxAliases]
		}
		b.WriteString("Installed app aliases (avoid collisions): " + strings.Join(shown, ", "))
		if extra > 0 {
			b.WriteString(fmt.Sprintf(" (+%d more)", extra))
		}
		b.WriteString("\n")
	}
	out := strings.TrimSpace(b.String())
	if len(out) > maxWorkspaceSummaryBytes {
		out = strings.TrimSpace(out[:maxWorkspaceSummaryBytes])
	}
	return out
}
