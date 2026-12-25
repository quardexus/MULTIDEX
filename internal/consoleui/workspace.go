// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Workspace is an optional host extension for the shared module console.
// Dexus itself only needs the module screen. Embedders such as Multidex can
// expose their provider settings and package transactions without
// coupling the reusable renderer to host-internal packages.
type Workspace interface {
	Snapshot(context.Context) (WorkspaceSnapshot, error)
	SaveProvider(context.Context, Provider) (Provider, error)
	DeleteProvider(context.Context, string) error
	ControlProvider(context.Context, string, string) error
	SetAuthorName(context.Context, string) error
	SaveHostSettings(context.Context, HostSettingsPatch) error
	SaveSharingSettings(context.Context, SharingSettingsPatch) error
	SetSharedApp(context.Context, string, bool) error
	LoadRemoteCatalog(context.Context, string) ([]RemotePackage, error)
	// The last text of the next three is the chosen way to run, empty at first:
	// ExecutionChoiceRequiredError then offers the ways.
	InstallRemotePackage(context.Context, RemotePackage, RemoteSourceDecision, string) error
	InstallPackage(context.Context, string, string) error
	TrustAndInstallPackage(context.Context, string, PackageTrust, string) error
	UninstallModule(context.Context, string) error
}

// ModuleManagementWorkspace is the optional Multidex extension behind the
// Library management panes. Keeping it separate from Workspace is deliberate:
// the standalone Dexus console remains a small lifecycle/log viewer, while an
// embedding Multidex host can route every mutation through its compiled HTTP
// handlers and per-module operation queue.
type ModuleManagementWorkspace interface {
	ModuleManagement(context.Context, string) (ModuleManagement, error)
	ControlModule(context.Context, string, string) error
	SetModuleAutostart(context.Context, string, bool) error
	SaveModuleConfig(context.Context, string, ModuleConfig) error
	SetModuleGroup(context.Context, string, string) error
	ActivateModuleVersion(context.Context, string, string) error
	DecideModuleConsent(context.Context, ModuleConsent, bool) error
}

// VersionExportWorkspace exports one archived Library version through the
// backend's authenticated download contract. destination must not already
// exist; the backend owns validation and atomic publication.
type VersionExportWorkspace interface {
	ExportModuleVersion(context.Context, string, string, string) (string, error)
}

// ChannelVersionActivationWorkspace selects one exact archive channel without
// changing the legacy ModuleManagementWorkspace contract for older embedders.
type ChannelVersionActivationWorkspace interface {
	ActivateModuleVersionChannel(ctx context.Context, name, version, channel string) error
}

// ChannelVersionExportWorkspace exports the selected channel of an archive.
// The destination and overwrite guarantees match VersionExportWorkspace.
type ChannelVersionExportWorkspace interface {
	ExportModuleVersionChannel(ctx context.Context, name, version, channel, destination string) (string, error)
}

// ModuleActionsWorkspace describes the modules in the words of their authors
// and runs the functions they declare, with the rights of the person at this
// terminal.
type ModuleActionsWorkspace interface {
	ModuleSummaries(context.Context) (map[string]ModuleSummary, error)
	ModuleActions(ctx context.Context, module string) ([]ModuleAction, error)
	RunModuleAction(ctx context.Context, call ModuleActionCall) (ModuleActionResult, error)
	DecideModuleAction(ctx context.Context, planID string, allow bool) error
}

// ModuleSummary holds what an installed module says about itself.
type ModuleSummary struct {
	Title       string
	Description string
	Type        string // app, tool or skill
	Version     string
	BuiltAt     string // RFC 3339, empty when unknown
	InstalledAt string
	Actions     int
}

// ModuleAction is one function of a module's API.
type ModuleAction struct {
	Name        string
	Title       string
	Description string
	Effects     string // read, write or destructive
	Input       map[string]any
	// NeedsWindow: the function runs in the module's page, and no window shows it.
	NeedsWindow bool
}

type ModuleActionCall struct {
	Module string
	Action string
	Args   map[string]any
	PlanID string // of an approved plan, for exactly these arguments
}

// ModuleActionResult is the answer of the module, or a plan the host wants the
// operator to approve first.
type ModuleActionResult struct {
	Value       any
	PlanID      string
	Consequence string
	Elapsed     time.Duration
}

// PackageTrustRequiredError is returned by a host only after it has verified
// a package signature but found that the signer is not trusted on this device.
// The TUI displays these immutable identity details before asking the operator
// to persist trust and retry through TrustAndInstallPackage.
type PackageTrustRequiredError struct {
	Trust PackageTrust
}

func (err *PackageTrustRequiredError) Error() string {
	return fmt.Sprintf("package author %q (%s) is not trusted", err.Trust.AuthorName, err.Trust.Fingerprint)
}

// ExecutionChoiceRequiredError is returned for a package that can run on this
// computer in several ways.
type ExecutionChoiceRequiredError struct {
	Options []ExecutionOption
}

type ExecutionOption struct {
	Target    string
	Container bool
}

func (err *ExecutionChoiceRequiredError) Error() string {
	return "choose how the package should run"
}

// PackageTrust binds an approval to the exact verified signing identity shown
// to the operator. The host must revalidate it against the package before it
// persists trust or mutates the installed module set.
type PackageTrust struct {
	AuthorName  string
	PublicKey   string
	Fingerprint string
	// AccountLabel is "@name" when the package carries a valid attestation of
	// its key; display only, never part of the approval.
	AccountLabel string
}

// plainPublisherName is a signed publisher name as the console shows it. Only
// an attested account reads with "@", and whoever
// signs a package chooses its name, so a leading "@" (also the full-width and
// small forms) and spaces or invisible characters before it are dropped.
func plainPublisherName(name string) string {
	return strings.TrimLeftFunc(name, func(r rune) bool {
		return r == '@' || r == '\uFF20' || r == '\uFE6B' || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	})
}

// WorkspaceSnapshot is a secret-free view of host configuration. API keys
// are write-only: HasKey tells the TUI whether one is already stored.
type WorkspaceSnapshot struct {
	Providers            []Provider
	AllLocalCLIProviders []Provider
	Scanning             bool // local servers and agents are still being looked for
	Identity             IdentitySettings
	Host                 HostSettings
	Sharing              SharingSettings
}

// IdentitySettings contains the publisher name used when signing packages and,
// once Quardexus ID attested this host's key, the account as people read it
// ("@name"; empty for a local publisher).
type IdentitySettings struct {
	AuthorName string
	Account    string
}

// HostSettings is the compiled host configuration shared by graphical and
// terminal frontends. ExposureWarning is derived by the backend.
type HostSettings struct {
	AutostartModules bool
	OpenBrowser      bool
	OnlyLocalhost    bool
	BusPolicyMode    string
	Port             int
	ExposureWarning  bool
	AdminTokenSet    bool // the network has to present it
}

// HostSettingsPatch and SharingSettingsPatch name only what the person changed:
// the rest may have been changed in a window since the screen was read.
type HostSettingsPatch struct {
	AutostartModules *bool
	OpenBrowser      *bool
	OnlyLocalhost    *bool
	BusPolicyMode    *string
}

type SharingSettingsPatch struct {
	Enabled         *bool
	DefaultStoreURL *string
}

// SharingSettings is a snapshot of the shared catalog's publication settings.
type SharingSettings struct {
	Enabled         bool
	ArchivePath     string
	LocalStoreURL   string
	DefaultStoreURL string
	Apps            []SharedApp
}

type SharedApp struct {
	Name        string
	DisplayName string
	Version     string
	Archived    bool
	Shared      bool
}

type RemotePackage struct {
	Name        string
	DisplayName string
	Version     string
	DownloadURL string
	SHA256      string
	Installed   bool
}

type RemoteSourceDecision struct {
	Action          string
	Pubkey          string
	Fingerprint     string
	CandidateSHA256 string
}

type RemoteSourceTrust struct {
	Name              string
	Pubkey            string
	Fingerprint       string
	KeyChanged        bool
	CandidateSHA256   string
	AuthorName        string
	AuthorFingerprint string
	// AuthorAccountLabel is "@name" for an attested publisher.
	AuthorAccountLabel string
}

type RemoteTrustRequiredError struct {
	Package RemotePackage
	Trust   RemoteSourceTrust
}

func (err *RemoteTrustRequiredError) Error() string {
	return fmt.Sprintf("software source %q (%s) is not trusted", err.Trust.Name, err.Trust.Fingerprint)
}

// Provider is one selectable agent transport or one editable API-provider
// configuration. Managed is false for discovered CLI/local/built-in entries.
type Provider struct {
	ID   string
	Type string
	// Surface is "cli", "api", "local", or "builtin". It distinguishes
	// the provider transport from the concrete API type.
	Surface string
	Name    string
	BaseURL string
	Model   string
	APIKey  string
	// ExtraHeaders contains only values entered during the current provider
	// edit. Snapshot implementations must leave it nil so stored header values
	// remain write-only. HeaderKeys may expose their non-secret names.
	ExtraHeaders   map[string]string
	HeaderKeys     []string
	MaxTokens      int
	TimeoutSeconds int
	HasKey         bool
	Managed        bool
	Available      bool
	Note           string
	Progress       float64
	Downloaded     bool
	Active         bool
}

// ModuleManagement is a secret-free, read-only snapshot used to render the
// Config, Group, Versions, and API access panes. SecretEnvKeys contains names
// only. Secret values are never returned to either frontend.
type ModuleManagement struct {
	Config     ModuleConfig    `json:"config"`
	GroupID    string          `json:"group_id"`
	Groups     []ModuleGroup   `json:"groups"`
	Versions   []ModuleVersion `json:"versions"`
	Consents   []ModuleConsent `json:"consents"`
	PolicyMode string          `json:"policy_mode"`
}

type ModuleConfig struct {
	Command       string                 `json:"command"`
	Args          []string               `json:"args"`
	Env           map[string]string      `json:"env"`
	SecretEnvKeys []string               `json:"secret_env_keys,omitempty"`
	WorkDir       string                 `json:"workdir"`
	Version       string                 `json:"version"`
	Autostart     bool                   `json:"autostart"`
	Frontend      bool                   `json:"frontend"`
	Parameters    map[string]interface{} `json:"parameters"`
}

type ModuleGroup struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Order       int    `json:"order"`
	System      bool   `json:"system"`
	ModuleCount int    `json:"module_count"`
}

type ModuleVersion struct {
	Version     string `json:"version"`
	BasedOn     string `json:"based_on"`
	Channel     string `json:"channel"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	PublishedAt string `json:"published_at"`
	Active      bool   `json:"active"`
	Latest      bool   `json:"latest"`
}

type ModuleConsent struct {
	Caller         string `json:"caller"`
	App            string `json:"app"`
	Tool           string `json:"tool"`
	GrantPrincipal string `json:"grant_principal,omitempty"`
	GrantTarget    string `json:"grant_target,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	Effects        string `json:"side_effects"`
	Why            string `json:"why,omitempty"`
	ProviderID     string `json:"provider_id,omitempty"`
	ProviderName   string `json:"provider_name,omitempty"`
	ProviderType   string `json:"provider_type,omitempty"`
	Destination    string `json:"destination,omitempty"`
	Model          string `json:"model,omitempty"`
	Limits         string `json:"limits,omitempty"`
	Budget         string `json:"budget,omitempty"`
	Allowed        bool   `json:"allowed"`
	Decided        bool   `json:"decided"`
	Pending        bool   `json:"pending"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}
