// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package config loads/persists multidex.json and runs one-time upgrade migrations.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

// Config holds Multidex application-level settings.
type Config struct {
	AppName           string          `json:"app_name,omitempty"`
	Port              int             `json:"port"`
	DexusConfigPath   string          `json:"dexus_config_path"`
	OpenBrowser       bool            `json:"open_browser"`
	CloseToTray       bool            `json:"close_to_tray"` // desktop close hides the window while background tasks continue
	OnlyLocalhost     bool            `json:"only_localhost"`
	AdminToken        string          `json:"-"`
	ProviderStorePath string          `json:"-"` // tests/embedders; empty selects the per-user protected store
	SecurityDir       string          `json:"-"` // tests/embedders; empty selects the per-user protected directory
	AutostartModules  bool            `json:"autostart_modules"`
	Version           string          `json:"version,omitempty"`
	UpdateProduct     string          `json:"update_product,omitempty"` // update channel (default "multidex")
	SharingEnabled    bool            `json:"sharing_enabled"`
	DexArchivePath    string          `json:"qbox_archive_path"`
	DefaultStoreURL   string          `json:"default_store_url,omitempty"`
	SharedApps        map[string]bool `json:"shared_apps,omitempty"`
	// AllowLoopbackStore permits store/catalog fetches from 127.0.0.1 addresses.
	// DEV ONLY: it weakens SSRF protection, needed to run a local development
	// environment (local qbox-store + several instances on one machine). Keep false in prod.
	AllowLoopbackStore bool `json:"allow_loopback_store,omitempty"`
	// BuiltinEngineDir points at the built Bonsai WebGPU engine (the patched
	// dist/ payload). Empty = auto-discover "builtin-engine" next to the
	// executable (when not already embedded in the binary).
	BuiltinEngineDir string `json:"builtin_engine_dir,omitempty"`
	// BuiltinContextSize overrides the built-in model context (default 163840).
	// Lower it on machines with little RAM/GPU memory: the q4_0 KV cache costs
	// ~3 GB at 160k, ~0.6 GB at 32k. Values above 262144 are rejected by the
	// engine at load time (INVALID_CONTEXT_SIZE); values <= 0 use the default.
	BuiltinContextSize int `json:"builtin_context_size,omitempty"`
	// MCPPort opens the optional MCP development listener. Zero (the default)
	// disables external MCP access; this is independent of debug. It binds
	// 127.0.0.1 when OnlyLocalhost is enabled (or on managed test
	// installations) and 0.0.0.0 otherwise.
	MCPPort int `json:"mcp_port,omitempty"`
	// DebugPort opens a diagnostic control port when non-zero (0 = disabled,
	// the default). It binds 127.0.0.1 when OnlyLocalhost or DebugOnlyLocalhost
	// is enabled (or this is a managed test installation); otherwise 0.0.0.0. It
	// exposes full read/write access to the
	// agent flow — version, host logs, an in-RAM flow trace, live SSE, session
	// injection and self-update — with NO authentication, so it must only be
	// enabled on a trusted network for live debugging. It is applied and torn
	// down hot from settings; while off, the flow trace records nothing.
	DebugPort int `json:"debug_port,omitempty"`
	// DebugOnlyLocalhost binds the optional diagnostic listener to 127.0.0.1.
	// It defaults to false; the global OnlyLocalhost restriction still applies.
	// Managed test installations bind loopback
	// automatically when their identity is encoded in app_name, without
	// serializing this newer key into configs consumed by older releases.
	DebugOnlyLocalhost bool `json:"debug_only_localhost,omitempty"`
	// RequireTrustedPeer rejects P2P catalog pulls from peers that are not paired
	// (see trusted_peers.json). Off by default so first contact still works;
	// turn on to require an explicit pairing before any peer is consulted.
	RequireTrustedPeer bool `json:"require_trusted_peer,omitempty"`
	// SignaturePolicy is retained for backward-compatible config decoding.
	// Every value is normalized to "enforce"; legacy "off" and "warn" values
	// cannot weaken package admission.
	SignaturePolicy string `json:"signature_policy,omitempty"`
	// SessionCLIArgs carries the raw command-line arguments of this process so
	// the API server can route --<alias>-<flag> values to that app for this
	// run only. Set at startup, never persisted.
	SessionCLIArgs []string  `json:"-"`
	Bus            BusConfig `json:"bus"`
	MCP            MCPConfig `json:"mcp"`

	persistencePath      string      `json:"-"`
	protectedPersistence bool        `json:"-"`
	persist              persistence `json:"-"`
}

type BusConfig struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	PolicyMode      string `json:"policy_mode,omitempty"`
	JournalFile     bool   `json:"journal_file,omitempty"`
	JournalPayloads bool   `json:"journal_payloads,omitempty"`
	// Decode old protected settings without rejecting the entire configuration.
	// This retired option has no runtime effect and is removed on the next save.
	LegacyAgentWritePolicy string `json:"agent_write_policy,omitempty"`
	// App bus calls are no longer rate limited; the old quota is decoded and dropped.
	LegacyRateLimitPerMin int `json:"rate_limit_per_min,omitempty"`
}

type MCPConfig struct {
	Enabled           *bool           `json:"enabled,omitempty"`
	PublishFrameTools *bool           `json:"publish_frame_tools,omitempty"` // legacy alias for permissions.app_api
	Permissions       *MCPPermissions `json:"permissions,omitempty"`
}

const configFile = "multidex.json"
const DefaultDexArchivePath = "multistor/apps"

// Default returns a reasonable default configuration.
func Default() *Config {
	busEnabled, mcpEnabled, mcpFrameTools := true, true, true
	return &Config{
		AppName:          "Multidex",
		Port:             8000,
		DexusConfigPath:  "dexus.yml",
		OpenBrowser:      true,
		CloseToTray:      true,
		OnlyLocalhost:    true,
		AdminToken:       strings.TrimSpace(os.Getenv("MULTIDEX_ADMIN_TOKEN")),
		AutostartModules: true,
		Version:          AppVersion,
		UpdateProduct:    "multidex",
		DexArchivePath:   DefaultDexArchivePath,
		DefaultStoreURL:  "https://multidex.quardexus.com",
		SharedApps:       map[string]bool{},
		SignaturePolicy:  "enforce",
		Bus: BusConfig{
			Enabled: &busEnabled, PolicyMode: "declared",
		},
		MCP: MCPConfig{Enabled: &mcpEnabled, PublishFrameTools: &mcpFrameTools},
	}
}

// Load reads this installation's settings (see persistence.go). A missing
// file is not an error: defaults are returned. On every failure Load still
// returns a usable configuration that carries the persistence path; when the
// saved settings could not be read at all, its Save refuses until the user
// confirms the reset.
func Load() (*Config, error) {
	cfg := Default()
	baseDir, err := os.Getwd()
	if err != nil {
		return cfg, err
	}
	userRoot, err := securematerial.DefaultDir()
	if err != nil {
		return cfg, err
	}
	installDir, err := securematerial.InstallationDir(userRoot, baseDir)
	if err != nil {
		return cfg, err
	}
	protectedPath := filepath.Join(installDir, "multidex-config.protected.json")
	cfg.SetProtectedPersistencePath(protectedPath)
	return loadPersisted(protectedPath)
}

// Save persists the settings: the sealed 0.7 file and the plain file (see
// persistence.go). It refuses while the saved settings could not be read and
// the reset was not confirmed.
func (c *Config) Save() error {
	c.normalize()
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if c.protectedPersistence {
		return c.persist.saveBoth(c.persistencePath, data)
	}
	path := c.persistencePath
	if path == "" {
		path = configFile
	}
	return os.WriteFile(path, data, 0600)
}

// SetProtectedPersistencePath selects the sealed settings file of this
// installation; the plain file lives next to it. Saving starts out allowed.
func (c *Config) SetProtectedPersistencePath(path string) {
	c.persistencePath = filepath.Clean(path)
	c.protectedPersistence = true
	c.persist = persistence{plainPath: PlainPersistencePath(c.persistencePath), writeLegacy: true}
}

// PersistencePath is the sealed settings file of this installation.
func (c *Config) PersistencePath() string { return c.persistencePath }

func (c *Config) normalize() {
	c.AdminToken = strings.TrimSpace(os.Getenv("MULTIDEX_ADMIN_TOKEN"))
	c.SignaturePolicy = "enforce"
	if c.MCPPort < 0 || c.MCPPort > 65535 {
		c.MCPPort = 0
	}
	if c.DebugPort < 0 || c.DebugPort > 65535 {
		c.DebugPort = 0
	}
	if c.AppName == "" {
		c.AppName = "Multidex"
	}
	if portableSecurity := strings.TrimSpace(os.Getenv(securematerial.RootDirectoryEnv)); portableSecurity != "" && filepath.IsAbs(portableSecurity) {
		c.DexArchivePath = filepath.Join(filepath.Dir(filepath.Clean(portableSecurity)), "apps")
	} else if c.DexArchivePath == "" || c.DexArchivePath == "qbox-store" || c.DexArchivePath == "qdex-store" || c.DexArchivePath == "dex-store" {
		c.DexArchivePath = DefaultDexArchivePath
	}
	// Point every install — fresh, or previously pinned to the legacy
	// update-host path — at the central store's own domain. A URL the user
	// set to something else is left untouched.
	switch c.DefaultStoreURL {
	case "", "https://update.quardexus.com/dex-store", "https://update.quardexus.com/qdex-store", "https://update.quardexus.com/qbox-store":
		c.DefaultStoreURL = "https://multidex.quardexus.com"
	}
	if c.SharedApps == nil {
		c.SharedApps = map[string]bool{}
	}
	if c.UpdateProduct == "" {
		c.UpdateProduct = "multidex"
	}
	if c.Bus.Enabled == nil {
		enabled := true
		c.Bus.Enabled = &enabled
	}
	switch c.Bus.PolicyMode {
	case "open", "declared", "grants":
	default:
		c.Bus.PolicyMode = "declared"
	}
	c.Bus.LegacyAgentWritePolicy = ""
	c.Bus.LegacyRateLimitPerMin = 0
	if c.MCP.Enabled == nil {
		enabled := true
		c.MCP.Enabled = &enabled
	}
	if c.MCP.PublishFrameTools == nil {
		enabled := true
		c.MCP.PublishFrameTools = &enabled
	}
}

func (c *Config) BusEnabled() bool {
	return c.Bus.Enabled == nil || *c.Bus.Enabled
}

func (c *Config) MCPEnabled() bool {
	return c.MCP.Enabled == nil || *c.MCP.Enabled
}

func (c *Config) MCPPublishesFrameTools() bool {
	return c.MCPPermissions().AppAPI
}

// ValidateExposure checks that the exposure configuration itself is usable.
// Anonymous LAN exposure is an explicit supported mode: callers should surface
// ExposureIsUnauthenticated as a prominent warning rather than refusing to
// start or silently changing the user's saved setting.
func (c *Config) ValidateExposure() error {
	if c == nil {
		return errors.New("configuration is required")
	}
	return nil
}

// ExposureIsUnauthenticated reports that the API is configured to bind beyond
// loopback without an admin token. This supported mode requires a visible
// security warning because every peer on the trusted LAN can reach the API.
func (c *Config) ExposureIsUnauthenticated() bool {
	return !c.OnlyLocalhost && strings.TrimSpace(c.AdminToken) == ""
}
