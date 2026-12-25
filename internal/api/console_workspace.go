// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/consoleui"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qdex"
)

// ConsoleWorkspace exposes the same compiled backend transactions used by the
// web UI to the optional pseudographic frontend. It deliberately returns the
// narrow Dexus consoleui interface rather than Multidex-internal types.
func (s *Server) ConsoleWorkspace() consoleui.Workspace { return &consoleWorkspace{server: s} }

type consoleWorkspace struct {
	server     *Server
	settingsMu sync.Mutex
}

func (workspace *consoleWorkspace) Snapshot(ctx context.Context) (consoleui.WorkspaceSnapshot, error) {
	s := workspace.server
	settings := s.providers.Store().Load()
	out := consoleui.WorkspaceSnapshot{Identity: consoleui.IdentitySettings{AuthorName: settings.AuthorName}}
	if view := s.publisherAttestation.view(); view.State == publisherStateAttested && view.Username != "" {
		out.Identity.Account = "@" + view.Username
	}
	s.cfgMu.RLock()
	out.Host = consoleui.HostSettings{
		AutostartModules: s.cfg.AutostartModules,
		OpenBrowser:      s.cfg.OpenBrowser,
		OnlyLocalhost:    s.cfg.OnlyLocalhost,
		BusPolicyMode:    s.cfg.Bus.PolicyMode,
		Port:             s.cfg.Port,
		ExposureWarning:  s.cfg.ExposureIsUnauthenticated(),
	}
	out.Sharing = consoleui.SharingSettings{
		Enabled:         s.cfg.SharingEnabled,
		ArchivePath:     s.store.Root(),
		LocalStoreURL:   fmt.Sprintf("http://127.0.0.1:%d", s.apiPort()),
		DefaultStoreURL: s.cfg.DefaultStoreURL,
	}
	shared := make(map[string]bool, len(s.cfg.SharedApps))
	for name, enabled := range s.cfg.SharedApps {
		shared[name] = enabled
	}
	s.cfgMu.RUnlock()
	products, _ := s.cachedProducts()
	archived := make(map[string]qboxstore.Product, len(products))
	for _, product := range products {
		archived[product.Name] = product
	}
	for _, module := range s.dexus.ListModules() {
		product := s.sharingProduct(module, archived[module.Name])
		item := consoleui.SharedApp{
			Name: product.Name, DisplayName: product.DisplayName, Version: product.Version,
			Archived: product.Archived, Shared: shared[module.Name],
		}
		out.Sharing.Apps = append(out.Sharing.Apps, item)
	}
	slices.SortStableFunc(out.Sharing.Apps, func(a, b consoleui.SharedApp) int {
		return strings.Compare(strings.ToLower(a.DisplayName), strings.ToLower(b.DisplayName))
	})
	for _, provider := range settings.Providers {
		out.Providers = append(out.Providers, consoleui.Provider{
			ID: "api:" + provider.ID, Type: provider.Type, Surface: "api", Name: provider.Name,
			BaseURL: provider.BaseURL, Model: provider.Model, MaxTokens: provider.MaxTokens,
			TimeoutSeconds: provider.TimeoutSeconds, HasKey: provider.APIKey != "", HeaderKeys: providerHeaderKeys(provider.ExtraHeaders),
			Managed: true, Available: true,
		})
	}
	locals, localsKnown := inference.LocalServersFound()
	for _, local := range locals {
		out.AllLocalCLIProviders = append(out.AllLocalCLIProviders, consoleui.Provider{
			ID: "local:" + local.ID, Type: "local", Surface: "local", Name: local.Name,
			BaseURL: local.BaseURL, Available: local.Alive,
		})
		if local.Alive {
			out.Providers = append(out.Providers, consoleui.Provider{
				ID: "local:" + local.ID, Type: "local", Surface: "local", Name: local.Name,
				BaseURL: local.BaseURL, Available: true,
			})
		}
	}
	builtin := inference.BuiltinCombinedStatus(ctx)
	if len(builtin.Variants) > 0 {
		for _, variant := range builtin.Variants {
			available := variant.State == "loaded"
			out.Providers = append(out.Providers, consoleui.Provider{
				ID: "builtin:" + variant.ID, Type: "builtin", Surface: "builtin", Name: builtin.Name + " " + variant.Label,
				Model: builtin.Model, Available: available, Note: variant.State,
				Progress: variant.Progress, Downloaded: variant.Downloaded, Active: variant.Active,
			})
		}
	} else if builtin.Alive {
		out.Providers = append(out.Providers, consoleui.Provider{
			ID: "builtin:" + builtin.ID, Type: "builtin", Surface: "builtin", Name: builtin.Name,
			Model: builtin.Model, Available: builtin.State == "loaded", Note: builtin.State,
		})
	}
	agents, agentsKnown := inference.CLIAgentsFound()
	if agentsKnown {
		agents = inference.DetectCLIAgentsCached(ctx)
	}
	out.Scanning = !localsKnown || !agentsKnown
	for _, cli := range agents {
		if cli.ID == "gemini" {
			continue
		}
		out.AllLocalCLIProviders = append(out.AllLocalCLIProviders, consoleui.Provider{
			ID: "cli:" + cli.ID, Type: "cli", Surface: string(cli.Surface), Name: cli.Name,
			Available: cli.Detected && cli.Supported, Note: cli.Note,
		})
		if !cli.Detected {
			continue
		}
		out.Providers = append(out.Providers, consoleui.Provider{
			ID: "cli:" + cli.ID, Type: "cli", Surface: string(cli.Surface), Name: cli.Name, Available: cli.Supported,
			Note: cli.Note,
		})
	}
	return out, nil
}

func (workspace *consoleWorkspace) SaveProvider(_ context.Context, provider consoleui.Provider) (consoleui.Provider, error) {
	id := strings.TrimPrefix(provider.ID, "api:")
	saved, err := workspace.server.providers.Store().Upsert(inference.ProviderConfig{
		ID: id, Type: provider.Type, Name: provider.Name, BaseURL: provider.BaseURL,
		Model: provider.Model, APIKey: provider.APIKey, MaxTokens: provider.MaxTokens,
		TimeoutSeconds: provider.TimeoutSeconds, ExtraHeaders: provider.ExtraHeaders,
	})
	if err != nil {
		return consoleui.Provider{}, err
	}
	return consoleui.Provider{
		ID: "api:" + saved.ID, Type: saved.Type, Surface: "api", Name: saved.Name, BaseURL: saved.BaseURL,
		Model: saved.Model, MaxTokens: saved.MaxTokens, TimeoutSeconds: saved.TimeoutSeconds,
		HasKey: saved.APIKey != "", HeaderKeys: providerHeaderKeys(saved.ExtraHeaders), Managed: true, Available: true,
	}, nil
}

func providerHeaderKeys(headers map[string]string) []string {
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (workspace *consoleWorkspace) DeleteProvider(_ context.Context, id string) error {
	return workspace.server.providers.Store().Delete(strings.TrimPrefix(id, "api:"))
}

func (workspace *consoleWorkspace) ControlProvider(ctx context.Context, id, action string) error {
	if !strings.HasPrefix(id, "builtin:") {
		return fmt.Errorf("provider %q has no runtime controls", id)
	}
	variant := strings.TrimPrefix(id, "builtin:")
	switch action {
	case "activate":
		return invokeConsoleHandler(ctx, http.MethodPost, "/api/v1/agent/builtin/download",
			map[string]interface{}{"variant": variant}, nil, workspace.server.handleAgentBuiltinDownload)
	case "unload":
		return invokeConsoleHandler(ctx, http.MethodPost, "/api/v1/agent/builtin/unload",
			map[string]interface{}{}, nil, workspace.server.handleAgentBuiltinUnload)
	default:
		return fmt.Errorf("unsupported provider action %q", action)
	}
}

// ControlModule enters through the same compiled lifecycle handlers as the
// graphical UI. In particular this preserves verification and moduleOps queue
// admission; the terminal is only another frontend, never an alternate policy
// implementation.
func (workspace *consoleWorkspace) ControlModule(ctx context.Context, name, action string) error {
	var handler http.HandlerFunc
	var path string
	switch action {
	case "start":
		handler, path = workspace.server.handleStartModule, "/api/v1/modules/"+name+"/start"
	case "stop":
		handler, path = workspace.server.handleStopModule, "/api/v1/modules/"+name+"/stop"
	default:
		return fmt.Errorf("unsupported module action %q", action)
	}
	return invokeConsoleHandler(ctx, http.MethodPost, path, map[string]interface{}{}, func(request *http.Request) {
		request.SetPathValue("name", name)
	}, handler)
}

func (workspace *consoleWorkspace) SetModuleAutostart(ctx context.Context, name string, autostart bool) error {
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/modules/"+name+"/autostart",
		map[string]interface{}{"autostart": autostart}, func(request *http.Request) {
			request.SetPathValue("name", name)
		}, workspace.server.handleModuleAutostart)
}

func (workspace *consoleWorkspace) ModuleManagement(ctx context.Context, name string) (consoleui.ModuleManagement, error) {
	var configResponse struct {
		consoleui.ModuleConfig
		GroupID string                  `json:"group_id"`
		Groups  []consoleui.ModuleGroup `json:"groups"`
	}
	prepareName := func(request *http.Request) { request.SetPathValue("name", name) }
	path := "/api/v1/modules/" + name + "/config"
	if err := invokeConsoleRead(ctx, path, prepareName, workspace.server.handleGetModuleConfig, &configResponse); err != nil {
		return consoleui.ModuleManagement{}, err
	}
	config := configResponse.ModuleConfig
	// Defence in depth: Dexus already returns secret names without values, but
	// a future config implementation cannot accidentally surface a value under
	// a key explicitly classified as secret.
	for _, key := range config.SecretEnvKeys {
		delete(config.Env, key)
	}

	var versions struct {
		Versions []consoleui.ModuleVersion `json:"versions"`
	}
	versionPath := "/api/v1/modules/" + name + "/versions"
	if err := invokeConsoleRead(ctx, versionPath, prepareName, workspace.server.handleListModuleVersions, &versions); err != nil {
		return consoleui.ModuleManagement{}, err
	}

	var consents struct {
		PolicyMode string                    `json:"policy_mode"`
		Consents   []consoleui.ModuleConsent `json:"consents"`
	}
	if workspace.server.appBus == nil {
		consents.PolicyMode = "disabled"
	} else {
		if err := invokeConsoleRead(ctx, "/api/v1/bus/consents?app="+name, nil, workspace.server.handleBusConsents, &consents); err != nil {
			return consoleui.ModuleManagement{}, err
		}
	}
	consents.Consents = append(consents.Consents, workspace.busGrantConsents(name)...)
	consents.Consents = append(consents.Consents, workspace.providerGrantConsents(name)...)
	return consoleui.ModuleManagement{
		Config: config, GroupID: configResponse.GroupID, Groups: configResponse.Groups,
		Versions: versions.Versions, Consents: consents.Consents, PolicyMode: consents.PolicyMode,
	}, nil
}

func (workspace *consoleWorkspace) busGrantConsents(name string) []consoleui.ModuleConsent {
	server := workspace.server
	if server == nil || server.appBus == nil {
		return nil
	}
	type grantKey struct{ principal, app, tool string }
	index := map[grantKey]int{}
	out := make([]consoleui.ModuleConsent, 0)
	addOrUpdate := func(entry consoleui.ModuleConsent) {
		key := grantKey{entry.GrantPrincipal, entry.GrantTarget, entry.Tool}
		if pos, exists := index[key]; exists {
			existing := &out[pos]
			if entry.RequestID != "" {
				existing.RequestID = entry.RequestID
			}
			if entry.Why != "" && existing.Why == "" {
				existing.Why = entry.Why
			}
			if entry.Effects != "" && existing.Effects == "" {
				existing.Effects = entry.Effects
			}
			if entry.Decided {
				existing.Allowed = entry.Allowed
				existing.Decided = true
				existing.Pending = false
				if entry.UpdatedAt != "" {
					existing.UpdatedAt = entry.UpdatedAt
				}
			}
			return
		}
		index[key] = len(out)
		out = append(out, entry)
	}
	policyMode := server.appBus.PolicyMode()
	ownPrincipal := server.appBus.GrantPrincipal(name)
	// 1. Declared app-to-app capabilities requiring explicit grant.
	if server.appRegistry != nil {
		if callerDesc, ok := server.appRegistry.Describe(name); ok && callerDesc.API != nil {
			for _, use := range callerDesc.API.Uses {
				if use.App == "providers" || use.App == name {
					continue
				}
				targetDesc, exists := server.appRegistry.Describe(use.App)
				if !exists || targetDesc.API == nil {
					continue
				}
				for _, tool := range targetDesc.API.Tools {
					if !server.appRegistry.AllowedByDeclaration(name, use.App, tool.Name) {
						continue
					}
					if policyMode != "grants" && !tool.RequireGrant {
						continue
					}
					addOrUpdate(consoleui.ModuleConsent{
						Caller:         name,
						App:            use.App,
						Tool:           tool.Name,
						GrantPrincipal: ownPrincipal,
						GrantTarget:    use.App,
						Effects:        tool.SideEffects,
						Why:            tool.Description,
						Pending:        true,
					})
				}
			}
		}
	}
	// 2. Saved grants belonging to this module (outbound app:<name>@... or inbound peer:*).
	for _, grant := range server.appBus.Grants().List() {
		if strings.HasPrefix(grant.App, "providers:") {
			continue
		}
		if appbus.PermissionModule(grant.Principal, grant.App) != name {
			continue
		}
		effects := ""
		if server.appRegistry != nil {
			if capView, ok := server.appRegistry.Capability(grant.App, grant.Tool); ok {
				effects = capView.Tool.SideEffects
			}
		}
		caller := grant.Principal
		if strings.HasPrefix(caller, "app:") {
			caller = name
		}
		addOrUpdate(consoleui.ModuleConsent{
			Caller:         caller,
			App:            grant.App,
			Tool:           grant.Tool,
			GrantPrincipal: grant.Principal,
			GrantTarget:    grant.App,
			Effects:        effects,
			Allowed:        grant.Allowed,
			Decided:        true,
			Pending:        false,
			UpdatedAt:      grant.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	// 3. Active unexpired grant requests belonging to this module.
	now := time.Now()
	for _, req := range server.appBus.GrantRequests() {
		if !now.Before(req.ExpiresAt) || strings.HasPrefix(req.App, "providers:") {
			continue
		}
		if appbus.PermissionModule(req.Principal, req.App) != name {
			continue
		}
		caller := req.Principal
		if strings.HasPrefix(caller, "app:") {
			caller = name
		}
		why := req.Title
		if desc, ok := req.Details["description"].(string); ok && desc != "" {
			why = desc
		}
		addOrUpdate(consoleui.ModuleConsent{
			Caller:         caller,
			App:            req.App,
			Tool:           req.Tool,
			GrantPrincipal: req.Principal,
			GrantTarget:    req.App,
			RequestID:      req.RequestID,
			Effects:        req.SideEffects,
			Why:            why,
			Allowed:        false,
			Decided:        false,
			Pending:        true,
		})
	}
	return out
}

func (workspace *consoleWorkspace) providerGrantConsents(name string) []consoleui.ModuleConsent {
	server := workspace.server
	if server == nil || server.appBus == nil || server.providers == nil || server.appRegistry == nil ||
		!server.appRegistry.Signed(name) || !server.appRegistry.AllowedByDeclaration(name, "providers", "infer") {
		return nil
	}
	principal := server.appBus.GrantPrincipal(name)
	decisions := make(map[string]appbus.Grant)
	for _, grant := range server.appBus.Grants().List() {
		if grant.Principal == principal && grant.Tool == "infer" {
			decisions[grant.App] = grant
		}
	}
	out := make([]consoleui.ModuleConsent, 0)
	for _, provider := range server.providers.Store().Load().Providers {
		target := providerGrantTarget(provider)
		decision, decided := decisions[target]
		limits, _ := json.Marshal(providerBudgetContract(provider)["limits"])
		budget, _ := json.Marshal(server.providerBudgetSnapshot(name, provider.ID))
		out = append(out, consoleui.ModuleConsent{
			Caller: name, App: "providers/" + provider.ID, Tool: "infer", GrantTarget: target,
			Effects: "write", Allowed: decided && decision.Allowed, Decided: decided, Pending: !decided,
			ProviderID: provider.ID, ProviderName: provider.Name, ProviderType: provider.Type,
			Destination: sanitizedProviderBaseURL(providerBaseURL(provider)), Model: provider.Model,
			Limits: string(limits), Budget: string(budget),
			Why: "Prompt data leaves Multidex for this exact provider/model and may incur provider charges.",
		})
	}
	return out
}

func (workspace *consoleWorkspace) SaveModuleConfig(ctx context.Context, name string, config consoleui.ModuleConfig) error {
	// Secret values are intentionally not part of consoleui.ModuleConfig. A nil
	// secret_env field tells Dexus to preserve its write-only secret store.
	body := consoleModuleConfigBody(config)
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/modules/"+name+"/config", body,
		func(request *http.Request) { request.SetPathValue("name", name) }, workspace.server.handlePutModuleConfig)
}

func consoleModuleConfigBody(config consoleui.ModuleConfig) map[string]interface{} {
	secretNames := make(map[string]bool, len(config.SecretEnvKeys))
	for _, key := range config.SecretEnvKeys {
		secretNames[key] = true
	}
	environment := make(map[string]string, len(config.Env))
	for key, value := range config.Env {
		if !secretNames[key] {
			environment[key] = value
		}
	}
	return map[string]interface{}{
		"command": config.Command, "args": config.Args, "env": environment,
		"workdir": config.WorkDir, "version": config.Version,
		"autostart": config.Autostart, "frontend": config.Frontend,
		"parameters": config.Parameters,
	}
}

func (workspace *consoleWorkspace) SetModuleGroup(ctx context.Context, name, groupID string) error {
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/modules/"+name+"/group",
		map[string]interface{}{"group_id": groupID},
		func(request *http.Request) { request.SetPathValue("name", name) }, workspace.server.handlePutModuleGroup)
}

func (workspace *consoleWorkspace) ActivateModuleVersion(ctx context.Context, name, version string) error {
	return workspace.ActivateModuleVersionChannel(ctx, name, version, "")
}

func consoleArchivedVersionPath(name, version, action, channel string) string {
	path := "/api/v1/modules/" + url.PathEscape(name) + "/versions/" + url.PathEscape(version) + "/" + action
	if channel != "" {
		path += "?channel=" + url.QueryEscape(channel)
	}
	return path
}

func (workspace *consoleWorkspace) ActivateModuleVersionChannel(ctx context.Context, name, version, channel string) error {
	request := httptest.NewRequest(http.MethodPost, consoleArchivedVersionPath(name, version, "activate", channel), nil).WithContext(ctx)
	request.SetPathValue("name", name)
	request.SetPathValue("version", version)
	recorder := httptest.NewRecorder()
	workspace.server.handleActivateModuleVersion(recorder, request)
	if recorder.Code < 200 || recorder.Code >= 300 {
		return consoleResponseError(recorder)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		return fmt.Errorf("decode version activation receipt: %w", err)
	}
	var warnings []string
	for _, field := range []struct{ key, label string }{
		{"restart_error", "application could not start"},
		{"config_restore_error", "runtime settings could not be restored"},
		{"archive_error", "archive update failed"},
		{"cleanup_error", "package cleanup is pending"},
	} {
		if detail, ok := result[field.key].(string); ok && detail != "" {
			warnings = append(warnings, field.label+": "+detail)
		}
	}
	if len(warnings) > 0 {
		return fmt.Errorf("Version %s was selected, but %s", version, strings.Join(warnings, "; "))
	}
	return nil
}

var writeExportFile = (*os.File).Write

type consoleDownloadWriter struct {
	ctx       context.Context
	file      *os.File
	header    http.Header
	status    int
	errorBody bytes.Buffer
	writeErr  error
}

func (writer *consoleDownloadWriter) Header() http.Header { return writer.header }

func (writer *consoleDownloadWriter) WriteHeader(status int) {
	if writer.status == 0 {
		writer.status = status
	}
}

func (writer *consoleDownloadWriter) Write(payload []byte) (int, error) {
	if err := writer.ctx.Err(); err != nil {
		return 0, err
	}
	if writer.status == 0 {
		writer.status = http.StatusOK
	}
	if writer.status >= 400 && writer.errorBody.Len() < 16<<10 {
		remaining := (16 << 10) - writer.errorBody.Len()
		_, _ = writer.errorBody.Write(payload[:min(len(payload), remaining)])
	}
	n, err := writeExportFile(writer.file, payload)
	if err != nil {
		writer.writeErr = err
	}
	return n, err
}

// ExportModuleVersion deliberately streams through handleDownloadModuleVersion
// so name/version validation and archive identity stay backend-owned. O_EXCL
// prevents a terminal typo or race from overwriting an existing file.
func (workspace *consoleWorkspace) ExportModuleVersion(ctx context.Context, name, version, destination string) (string, error) {
	return workspace.ExportModuleVersionChannel(ctx, name, version, "", destination)
}

func (workspace *consoleWorkspace) ExportModuleVersionChannel(ctx context.Context, name, version, channel, destination string) (string, error) {
	destination = filepath.Clean(strings.TrimSpace(destination))
	if destination == "." || !qdex.IsPackage(destination) {
		return "", fmt.Errorf("export destination must end in .qbox")
	}
	// Accept a legacy suffix entered by the user, but save new exports with
	// the same .qbox extension offered by the graphical download dialogs.
	destination = packageExportFilename(destination)
	absolute, err := filepath.Abs(destination)
	if err != nil {
		return "", fmt.Errorf("resolve export destination: %w", err)
	}
	parent := filepath.Dir(absolute)
	if info, statErr := os.Stat(parent); statErr != nil || !info.IsDir() {
		return "", fmt.Errorf("export directory is unavailable: %s", parent)
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("create export without overwrite: %w", err)
	}
	complete := false
	defer func() {
		_ = file.Close()
		if !complete {
			_ = os.Remove(absolute)
		}
	}()

	request := httptest.NewRequest(http.MethodGet, consoleArchivedVersionPath(name, version, "download", channel), nil).WithContext(ctx)
	request.SetPathValue("name", name)
	request.SetPathValue("version", version)
	writer := &consoleDownloadWriter{ctx: ctx, file: file, header: make(http.Header)}
	workspace.server.handleDownloadModuleVersion(writer, request)
	if writer.status < 200 || writer.status >= 300 {
		recorder := httptest.NewRecorder()
		recorder.Code = writer.status
		_, _ = recorder.Body.Write(writer.errorBody.Bytes())
		return "", consoleResponseError(recorder)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if writer.writeErr != nil {
		return "", fmt.Errorf("write export: %w", writer.writeErr)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("flush export: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close export: %w", err)
	}
	if err := verifyFileSHA256(absolute, writer.header.Get("X-Multidex-Package-SHA256")); err != nil {
		return "", fmt.Errorf("verify export: %w", err)
	}
	complete = true
	return absolute, nil
}

func (workspace *consoleWorkspace) DecideModuleConsent(ctx context.Context, consent consoleui.ModuleConsent, allow bool) error {
	if consent.GrantTarget != "" || consent.GrantPrincipal != "" {
		principal := consent.GrantPrincipal
		if principal == "" {
			principal = workspace.server.appBus.GrantPrincipal(consent.Caller)
		}
		target := consent.GrantTarget
		if target == "" {
			target = consent.App
		}
		body := map[string]interface{}{
			"principal": principal, "app": target, "tool": consent.Tool, "allowed": allow,
		}
		if consent.RequestID != "" {
			body["request_id"] = consent.RequestID
		}
		return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/bus/grants", body, nil, workspace.server.handleBusPutGrant)
	}
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/bus/consents", map[string]interface{}{
		"caller": consent.Caller, "app": consent.App, "tool": consent.Tool, "allow": allow,
	}, nil, workspace.server.handleBusPutConsent)
}

func (workspace *consoleWorkspace) SetAuthorName(ctx context.Context, name string) error {
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/agent/identity",
		map[string]interface{}{"author_name": name}, nil, workspace.server.handleAgentIdentity)
}

// SaveHostSettings deliberately enters through the same compiled handler as
// the graphical frontend. Network rebinding, app-bus policy validation,
// rollback, and persistence therefore cannot be replaced by frontend-only
// checks in either UI.
func (workspace *consoleWorkspace) SaveHostSettings(ctx context.Context, settings consoleui.HostSettings) error {
	workspace.settingsMu.Lock()
	defer workspace.settingsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	previous := workspace.hostSettings()
	policyChanged := strings.TrimSpace(settings.BusPolicyMode) != previous.BusPolicyMode
	if policyChanged {
		// The compiled handler validates and applies the bus transition before a
		// network rebind can happen. This prevents an invalid policy conflict
		// from leaving only_localhost changed.
		if err := invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/settings", map[string]interface{}{
			"bus_policy_mode": settings.BusPolicyMode,
		}, nil, workspace.server.handlePutSettings); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return workspace.rollbackHostSettings(previous, policyChanged, err)
	}
	err := invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/settings", hostSettingsBody(settings), nil, workspace.server.handlePutSettings)
	if err == nil {
		return nil
	}
	return workspace.rollbackHostSettings(previous, policyChanged, err)
}

func (workspace *consoleWorkspace) hostSettings() consoleui.HostSettings {
	workspace.server.cfgMu.RLock()
	defer workspace.server.cfgMu.RUnlock()
	return consoleui.HostSettings{
		AutostartModules: workspace.server.cfg.AutostartModules,
		OpenBrowser:      workspace.server.cfg.OpenBrowser,
		OnlyLocalhost:    workspace.server.cfg.OnlyLocalhost,
		BusPolicyMode:    workspace.server.cfg.Bus.PolicyMode,
	}
}

func hostSettingsBody(settings consoleui.HostSettings) map[string]interface{} {
	return map[string]interface{}{
		"autostart_modules": settings.AutostartModules,
		"open_browser":      settings.OpenBrowser,
		"only_localhost":    settings.OnlyLocalhost,
	}
}

func (workspace *consoleWorkspace) rollbackHostSettings(previous consoleui.HostSettings, policyChanged bool, applyErr error) error {
	rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	failures := []error{fmt.Errorf("apply host settings: %w", applyErr)}
	if err := invokeConsoleHandler(rollbackCtx, http.MethodPut, "/api/v1/settings", hostSettingsBody(previous), nil, workspace.server.handlePutSettings); err != nil {
		failures = append(failures, fmt.Errorf("rollback host settings: %w", err))
	}
	if policyChanged {
		if err := invokeConsoleHandler(rollbackCtx, http.MethodPut, "/api/v1/settings", map[string]interface{}{
			"bus_policy_mode": previous.BusPolicyMode,
		}, nil, workspace.server.handlePutSettings); err != nil {
			failures = append(failures, fmt.Errorf("rollback bus policy: %w", err))
		}
	}
	return errors.Join(failures...)
}

func (workspace *consoleWorkspace) SaveSharingSettings(ctx context.Context, settings consoleui.SharingSettings) error {
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/sharing/settings", map[string]interface{}{
		"enabled": settings.Enabled, "default_store_url": settings.DefaultStoreURL,
	}, nil, workspace.server.handlePutSharingSettings)
}

func (workspace *consoleWorkspace) SetSharedApp(ctx context.Context, name string, shared bool) error {
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/sharing/apps/"+name,
		map[string]interface{}{"shared": shared}, func(request *http.Request) {
			request.SetPathValue("name", name)
		}, workspace.server.handlePutSharingApp)
}

func (workspace *consoleWorkspace) LoadRemoteCatalog(ctx context.Context, storeURL string) ([]consoleui.RemotePackage, error) {
	payload, err := json.Marshal(map[string]interface{}{"base_url": storeURL})
	if err != nil {
		return nil, err
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/sharing/remote-catalog", bytes.NewReader(payload)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	workspace.server.handleRemoteCatalog(recorder, request)
	if recorder.Code < 200 || recorder.Code >= 300 {
		return nil, consoleResponseError(recorder)
	}
	var response struct {
		Products []struct {
			Name        string `json:"name"`
			DisplayName string `json:"display_name"`
			Releases    []struct {
				Version     string `json:"version"`
				DownloadURL string `json:"download_url"`
				SHA256      string `json:"sha256"`
			} `json:"releases"`
		} `json:"products"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		return nil, fmt.Errorf("decode remote catalog: %w", err)
	}
	installed := make(map[string]bool)
	for _, module := range workspace.server.dexus.ListModules() {
		installed[module.Name] = true
	}
	packages := make([]consoleui.RemotePackage, 0, len(response.Products))
	for _, product := range response.Products {
		if len(product.Releases) == 0 {
			continue
		}
		release := product.Releases[0]
		packages = append(packages, consoleui.RemotePackage{
			Name: product.Name, DisplayName: product.DisplayName, Version: release.Version,
			DownloadURL: release.DownloadURL, SHA256: release.SHA256, Installed: installed[product.Name],
		})
	}
	return packages, nil
}

func (workspace *consoleWorkspace) InstallRemotePackage(ctx context.Context, pkg consoleui.RemotePackage, decision consoleui.RemoteSourceDecision) error {
	payload, err := json.Marshal(map[string]interface{}{
		"url": pkg.DownloadURL, "sha256": pkg.SHA256,
		"source_action": decision.Action, "source_pubkey": decision.Pubkey,
		"source_fingerprint": decision.Fingerprint, "source_candidate_sha256": decision.CandidateSHA256,
	})
	if err != nil {
		return err
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/sharing/install-remote", bytes.NewReader(payload)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	workspace.server.handleInstallRemote(recorder, request)
	if recorder.Code >= 200 && recorder.Code < 300 {
		return nil
	}
	if recorder.Code == http.StatusPreconditionRequired {
		var response struct {
			Code   string `json:"code"`
			Source struct {
				Name        string `json:"name"`
				Pubkey      string `json:"pubkey"`
				Fingerprint string `json:"fingerprint"`
				KeyChanged  bool   `json:"key_changed"`
			} `json:"source"`
			Candidate struct {
				SHA256            string `json:"sha256"`
				AuthorName        string `json:"author_name"`
				AuthorFingerprint string `json:"author_fingerprint"`
				AuthorAccount     *struct {
					Label string `json:"label"`
				} `json:"author_account"`
			} `json:"candidate"`
		}
		if json.Unmarshal(recorder.Body.Bytes(), &response) == nil && response.Code == "source_trust_required" {
			trust := consoleui.RemoteSourceTrust{
				Name: response.Source.Name, Pubkey: response.Source.Pubkey, Fingerprint: response.Source.Fingerprint,
				KeyChanged: response.Source.KeyChanged, CandidateSHA256: response.Candidate.SHA256,
				AuthorName: response.Candidate.AuthorName, AuthorFingerprint: response.Candidate.AuthorFingerprint,
			}
			if response.Candidate.AuthorAccount != nil {
				trust.AuthorAccountLabel = response.Candidate.AuthorAccount.Label
			}
			return &consoleui.RemoteTrustRequiredError{Package: pkg, Trust: trust}
		}
	}
	return consoleResponseError(recorder)
}

func invokeConsoleHandler(ctx context.Context, method, path string, body interface{}, prepare func(*http.Request), handler http.HandlerFunc) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(payload)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	if prepare != nil {
		prepare(request)
	}
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	if recorder.Code >= 200 && recorder.Code < 300 {
		return nil
	}
	return consoleResponseError(recorder)
}

func invokeConsoleRead(ctx context.Context, path string, prepare func(*http.Request), handler http.HandlerFunc, output interface{}) error {
	request := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	if prepare != nil {
		prepare(request)
	}
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	if recorder.Code < 200 || recorder.Code >= 300 {
		return consoleResponseError(recorder)
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), output); err != nil {
		return fmt.Errorf("decode console response: %w", err)
	}
	return nil
}

func consoleResponseError(recorder *httptest.ResponseRecorder) error {
	var response struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &response)
	if response.Error == "" {
		response.Error = strings.TrimSpace(recorder.Body.String())
	}
	return fmt.Errorf("%s", response.Error)
}

func (workspace *consoleWorkspace) InstallPackage(ctx context.Context, path string) error {
	path, err := validateConsolePackagePath(path)
	if err != nil {
		return err
	}
	out, err := workspace.server.installDexPackageContext(ctx, path)
	if err != nil {
		var trustErr *authorTrustRequiredError
		if errors.As(err, &trustErr) {
			trust := consoleui.PackageTrust{
				AuthorName: trustErr.Signature.AuthorName, PublicKey: trustErr.Signature.AuthorKey,
				Fingerprint: trustErr.Signature.Fingerprint,
			}
			if view := accountView(trustErr.Account); view != nil {
				trust.AccountLabel = view.Label
			}
			return &consoleui.PackageTrustRequiredError{Trust: trust}
		}
		return err
	}
	workspace.server.publishInstall(out)
	return nil
}

func (workspace *consoleWorkspace) TrustAndInstallPackage(ctx context.Context, path string, approval consoleui.PackageTrust) error {
	path, err := validateConsolePackagePath(path)
	if err != nil {
		return err
	}
	verified, err := verifyRequiredPackageSignature(path)
	if err != nil {
		return err
	}
	account, revErr := workspace.server.checkPublisherKeyNotRevoked(path, verified)
	if revErr != nil {
		return revErr
	}
	if approval.AuthorName != verified.AuthorName || approval.PublicKey != verified.AuthorKey ||
		approval.Fingerprint != verified.Fingerprint {
		return fmt.Errorf("package author identity changed after approval")
	}
	author := trustedAuthor{
		Name: verified.AuthorName, Pubkey: verified.AuthorKey,
		Fingerprint: verified.Fingerprint, AddedAt: time.Now().UTC(),
	}
	if account != nil && !account.Revoked {
		author.Account = &trustedAuthorAccount{
			Issuer:   account.Issuer,
			Sub:      account.Sub,
			Username: account.Username,
		}
	}
	if err := workspace.server.authors.add(author); err != nil {
		return fmt.Errorf("trust package author: %w", err)
	}
	out, err := workspace.server.installDexPackageContext(ctx, path)
	if err != nil {
		return err
	}
	workspace.server.publishInstall(out)
	return nil
}

func validateConsolePackagePath(path string) (string, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	if !qdex.IsPackage(path) {
		return "", fmt.Errorf("package must have a .qbox extension")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read package: %w", err)
	}
	if info.IsDir() || info.Size() <= 0 || info.Size() > maxDexSize {
		return "", fmt.Errorf("package size must be between 1 byte and %d bytes", maxDexSize)
	}
	return path, nil
}

func (workspace *consoleWorkspace) UninstallModule(_ context.Context, name string) error {
	request := httptest.NewRequest(http.MethodDelete, "/api/v1/modules/"+name, nil)
	request.SetPathValue("name", name)
	recorder := httptest.NewRecorder()
	workspace.server.handleUninstallModule(recorder, request)
	if recorder.Code >= 200 && recorder.Code < 300 {
		return nil
	}
	var response struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &response)
	if response.Error == "" {
		response.Error = strings.TrimSpace(recorder.Body.String())
	}
	return fmt.Errorf("%s", response.Error)
}

var _ consoleui.Workspace = (*consoleWorkspace)(nil)
var _ consoleui.ModuleManagementWorkspace = (*consoleWorkspace)(nil)

var _ consoleui.VersionExportWorkspace = (*consoleWorkspace)(nil)
