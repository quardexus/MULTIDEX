// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package appbus implements the MDX capability registry and message bus.
package appbus

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/modulekind"
)

var appNameRE = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// Availability resolves process/UI state without putting dynamic values into
// the signed declaration.
type Availability func(app, transport string) (bool, string)

type App struct {
	Name      string                 `json:"app"`
	Title     string                 `json:"title"`
	Version   string                 `json:"version"`
	Signed    bool                   `json:"signed"`
	API       *appcontract.Contracts `json:"api,omitempty"`
	APIError  string                 `json:"api_error,omitempty"`
	Warnings  []appcontract.Warning  `json:"warnings,omitempty"`
	SkillCard string                 `json:"skill_card,omitempty"`
	// Package classification is independent of a capability's tool/skill kind.
	PackageType      string                       `json:"package_type,omitempty"`
	Description      string                       `json:"description,omitempty"`
	Icon             string                       `json:"icon,omitempty"`
	Category         string                       `json:"category,omitempty"`
	Platforms        []string                     `json:"platforms,omitempty"`
	ConsoleSupported bool                         `json:"console_supported"`
	ProtocolVersion  string                       `json:"protocol_version,omitempty"`
	ConsoleContract  *appcontract.ConsoleContract `json:"console_contract,omitempty"`
}

func (r *Registry) SetSigned(name string, signed bool) {
	r.mu.Lock()
	entry, ok := r.apps[name]
	if ok && entry.Signed != signed {
		entry.Signed = signed
		entry.SkillCard = SkillCard(entry)
		r.apps[name] = entry
		r.revision++
	}
	r.mu.Unlock()
}

func (r *Registry) Signed(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.apps[name].Signed
}

type ToolView struct {
	App       string           `json:"app"`
	Tool      appcontract.Tool `json:"tool"`
	Available bool             `json:"available"`
	Reason    string           `json:"reason,omitempty"`
}

type Registry struct {
	mu             sync.RWMutex
	apps           map[string]App
	frameReady     map[string]map[string]frameReadiness // app -> frame session -> handlers
	virtual        map[string]bool
	availability   Availability
	prepareTargets bool
	revision       uint64
}

// frameReadiness is one frame document's runtime handshake. A module normally
// has one; a module allowed in several windows has one per live frame.
type frameReadiness struct {
	tools map[string]bool
	until time.Time
}

func (r *Registry) setTargetPreparation(enabled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prepareTargets != enabled {
		r.prepareTargets = enabled
		r.revision++
	}
}

func NewRegistry(availability Availability) *Registry {
	return &Registry{
		apps:         make(map[string]App),
		frameReady:   make(map[string]map[string]frameReadiness),
		virtual:      make(map[string]bool),
		availability: availability,
	}
}

// Register validates and atomically replaces one app's derived registry
// entry. Invalid declarations remain visible through APIError but expose no
// callable tools.
func (r *Registry) Register(name, title, version string, declaration *appcontract.Declaration) App {
	return r.register(App{Name: name, Title: title, Version: version}, name, declaration)
}

// RegisterManifest publishes installed package metadata and its validated API
// together. Scans, installations and archive activation use the same path.
func (r *Registry) RegisterManifest(manifest installer.Manifest) App {
	kind := modulekind.Normalize(manifest.Type)
	if modulekind.Validate(kind) != nil {
		kind = "" // Never advertise an unsupported classification as a known type.
	}
	protocolVersion := ""
	var consoleContract *appcontract.ConsoleContract
	if decl := manifest.API.Current(); decl != nil {
		protocolVersion = decl.Version
		if decl.Console != nil {
			cp := *decl.Console
			cp.Features = append([]string(nil), decl.Console.Features...)
			consoleContract = &cp
		}
	}
	consoleSupported := manifest.Console != nil && manifest.Console.Interactive()
	if consoleContract != nil {
		consoleSupported = consoleContract.Supported && consoleSupported
	}
	entry := r.register(App{Name: manifest.Name, Title: manifest.DisplayName, Version: manifest.Version,
		PackageType: kind, Description: sanitizeAuthorText(manifest.Description), Icon: manifest.Icon,
		Category: sanitizeAuthorText(manifest.Category), Platforms: append([]string(nil), manifest.Platforms...),
		ConsoleSupported: consoleSupported, ProtocolVersion: protocolVersion, ConsoleContract: consoleContract}, manifest.Name, manifest.API.Current())
	entry.Platforms = append([]string(nil), entry.Platforms...)
	return entry
}

// RegisterVirtual installs a platform-owned capability under a reserved name.
// Installed package declarations keep their real name for validation and
// therefore cannot declare capabilities in this reserved namespace.
func (r *Registry) RegisterVirtual(name, title, version string, declaration *appcontract.Declaration) App {
	entry := r.register(App{Name: name, Title: title, Version: version}, "system-"+name, declaration)
	r.mu.Lock()
	// Only these platform-owned inference operations wait for their caller.
	// Keep ordinary declaration validation/defaults intact, then publish the
	// truthful zero (no added wall limit) for the trusted provider namespace.
	if name == "providers" && entry.API != nil {
		for i := range entry.API.Tools {
			if tool := &entry.API.Tools[i]; tool.Name == "agent" || tool.Name == "infer" {
				tool.TimeoutMS = 0
			}
		}
		r.apps[name] = entry
	}
	r.virtual[name] = true
	r.mu.Unlock()
	return entry
}

func (r *Registry) register(entry App, validationName string, declaration *appcontract.Declaration) App {
	name := entry.Name
	if entry.Title == "" {
		entry.Title = name
	}
	if declaration != nil {
		api, warnings, err := appcontract.Validate(validationName, declaration)
		entry.Warnings = warnings
		if err != nil {
			entry.APIError = err.Error()
		} else {
			sanitizeDeclaration(api)
			entry.API = appcontract.NewContracts(api)
			entry.SkillCard = SkillCard(entry)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.virtual[name] && validationName == name {
		// An installed package never takes the place of the platform.
		entry.API, entry.SkillCard, entry.APIError = nil, "", "the name belongs to Multidex"
		return entry
	}
	r.apps[name] = entry
	delete(r.frameReady, name)
	r.revision++
	return entry
}

// IsVirtual reports whether name is a platform-owned capability registered
// through RegisterVirtual, so dispatch can stay registry-driven instead of
// hard-coding the reserved names.
func (r *Registry) IsVirtual(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.virtual[name]
}

// Remove forgets an installed application; entries of the platform stay.
func (r *Registry) Remove(name string) { r.remove(name, false) }

// RemoveVirtual withdraws an entry of the platform.
func (r *Registry) RemoveVirtual(name string) { r.remove(name, true) }

func (r *Registry) remove(name string, virtual bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.apps[name]; !ok || r.virtual[name] != virtual {
		return
	}
	delete(r.apps, name)
	delete(r.frameReady, name)
	delete(r.virtual, name)
	r.revision++
}

func (r *Registry) Revision() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.revision
}

// SetFrameReady records the manifest-declared handlers a currently open frame
// registered during its runtime handshake. Unknown handlers are ignored.
func (r *Registry) SetFrameReady(app string, tools []string) {
	r.SetFrameReadySession(app, "", tools)
}

// SetFrameReadySession binds a runtime handshake to one exact frame
// generation. A delayed close for an older generation must not erase the
// handlers registered by the current document.
func (r *Registry) SetFrameReadySession(app, session string, tools []string) {
	r.SetFrameReadySessionUntil(app, session, tools, time.Time{})
}

// SetFrameReadySessionUntil records the handshake of the module's one frame,
// replacing any other frame's.
func (r *Registry) SetFrameReadySessionUntil(app, session string, tools []string, until time.Time) {
	r.setFrameReady(app, session, tools, until, true)
}

// AddFrameReadySessionUntil records one of several live frames of a module
// allowed in more than one window. The tools of every live frame are callable.
func (r *Registry) AddFrameReadySessionUntil(app, session string, tools []string, until time.Time) {
	r.setFrameReady(app, session, tools, until, false)
}

func (r *Registry) setFrameReady(app, session string, tools []string, until time.Time, only bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.apps[app]
	if !ok || entry.API == nil {
		return
	}
	declared := make(map[string]bool, len(entry.API.Tools))
	for _, tool := range entry.API.Tools {
		if tool.Transport == "frame" {
			declared[tool.Name] = true
		}
	}
	ready := make(map[string]bool)
	for _, name := range tools {
		if declared[name] {
			ready[name] = true
		}
	}
	if r.frameReady == nil {
		r.frameReady = make(map[string]map[string]frameReadiness)
	}
	if only || r.frameReady[app] == nil {
		r.frameReady[app] = make(map[string]frameReadiness)
	}
	r.frameReady[app][session] = frameReadiness{tools: ready, until: until}
	r.revision++
}

// Credential activity can extend idle readiness only within the bearer TTL.
// Native handshakes have no deadline and retain their existing contract.
func (r *Registry) TouchFrameReadySession(app, session string, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.frameReady[app][session]; ok && session != "" {
		entry.until = until
		r.frameReady[app][session] = entry
	}
}

// FrameSessionTools is a detached snapshot of one document's live handshake.
// Discovery uses the union, but an inbox must route to a document that actually
// registered the requested handler.
func (r *Registry) FrameSessionTools(app, session string) map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ready := make(map[string]bool)
	frame, ok := r.frameReady[app][session]
	if !ok || (!frame.until.IsZero() && !time.Now().Before(frame.until)) {
		return ready
	}
	for tool := range frame.tools {
		ready[tool] = true
	}
	return ready
}

func (r *Registry) ClearFrameReady(app string) {
	r.mu.Lock()
	if _, ok := r.frameReady[app]; ok {
		delete(r.frameReady, app)
		r.revision++
	}
	r.mu.Unlock()
}

// ClearFrameReadySession clears only the handshake owned by session. This is
// the close primitive for frame credentials; lifecycle stop/reinstall paths
// intentionally continue to use ClearFrameReady to clear every generation.
func (r *Registry) ClearFrameReadySession(app, session string) {
	r.mu.Lock()
	if sessions, ok := r.frameReady[app]; ok {
		if _, current := sessions[session]; current {
			delete(sessions, session)
			if len(sessions) == 0 {
				delete(r.frameReady, app)
			}
			r.revision++
		}
	}
	r.mu.Unlock()
}

// Names includes ordinary installed apps without a capability declaration.
// List intentionally remains the capability catalog, not an app inventory.
func (r *Registry) Names() []string {
	r.mu.RLock()
	out := make([]string, 0, len(r.apps))
	for name := range r.apps {
		out = append(out, name)
	}
	r.mu.RUnlock()
	sort.Strings(out)
	return out
}

func (r *Registry) List() []App {
	r.mu.RLock()
	out := make([]App, 0, len(r.apps))
	for _, entry := range r.apps {
		if entry.API != nil || entry.APIError != "" {
			out = append(out, cloneApp(entry))
		}
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *Registry) Describe(name string) (App, bool) {
	r.mu.RLock()
	entry, ok := r.apps[name]
	r.mu.RUnlock()
	if !ok {
		return App{}, false
	}
	return cloneApp(entry), true
}

func (r *Registry) Tool(app, name string) (ToolView, bool) {
	r.mu.RLock()
	entry, ok := r.apps[app]
	if !ok || entry.API == nil {
		r.mu.RUnlock()
		return ToolView{}, false
	}
	var tool appcontract.Tool
	found := false
	for _, candidate := range entry.API.Tools {
		if candidate.Name == name {
			tool = candidate
			found = true
			break
		}
	}
	open, ready := false, false
	if found && tool.Transport == "frame" {
		now := time.Now()
		for _, frame := range r.frameReady[app] {
			if !frame.until.IsZero() && !now.Before(frame.until) {
				continue
			}
			open = true
			if frame.tools[tool.Name] {
				ready = true
				break
			}
		}
	}
	r.mu.RUnlock()
	if !found {
		return ToolView{}, false
	}
	view := ToolView{App: app, Tool: tool}
	if tool.Transport == "frame" {
		switch {
		case !open:
			view.Reason = "app_not_open"
		case !ready:
			view.Reason = "handler_missing"
		default:
			view.Available = true
		}
		return view, true
	}
	if r.availability == nil {
		view.Available = true
		return view, true
	}
	view.Available, view.Reason = r.availability(app, tool.Transport)
	return view, true
}

// AllowedByDeclaration is the materialized declared-mode lookup.
func (r *Registry) AllowedByDeclaration(caller, callee, tool string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.apps[caller]
	if !ok || entry.API == nil {
		return false
	}
	for _, use := range entry.API.Uses {
		if use.App != callee {
			continue
		}
		for _, allowed := range use.Tools {
			if allowed == tool {
				return true
			}
			if allowed == "*" {
				target, exists := r.apps[callee]
				if !exists || target.API == nil {
					continue
				}
				for _, candidate := range target.API.Tools {
					if candidate.Name == tool && candidate.SideEffects == "read" {
						return true
					}
				}
			}
		}
	}
	return false
}

// Scan rebuilds registry entries from active installed manifests.
func (r *Registry) Scan(installedDir string) error {
	entries, err := os.ReadDir(installedDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	found := make(map[string]bool)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifest, err := installer.ReadInstalledManifest(filepath.Join(installedDir, entry.Name()))
		if err != nil {
			continue
		}
		found[manifest.Name] = true
		r.RegisterManifest(*manifest)
	}
	r.mu.Lock()
	for name := range r.apps {
		if !found[name] && !r.virtual[name] {
			delete(r.apps, name)
			delete(r.frameReady, name)
			r.revision++
		}
	}
	r.mu.Unlock()
	return nil
}

func cloneApp(entry App) App {
	entry.API, entry.ConsoleContract = entry.API.Clone(), entry.ConsoleContract.Clone()
	entry.Warnings, entry.Platforms = slices.Clone(entry.Warnings), slices.Clone(entry.Platforms)
	return entry
}

func sanitizeDeclaration(api *appcontract.Declaration) {
	for i := range api.Tools {
		api.Tools[i].Title = sanitizeAuthorText(api.Tools[i].Title)
		api.Tools[i].Description = sanitizeAuthorText(api.Tools[i].Description)
		api.Tools[i].Consequence = sanitizeAuthorText(api.Tools[i].Consequence)
		for j := range api.Tools[i].Errors {
			api.Tools[i].Errors[j].When = sanitizeAuthorText(api.Tools[i].Errors[j].When)
		}
	}
	for i := range api.Skills {
		api.Skills[i].Title = sanitizeAuthorText(api.Skills[i].Title)
		api.Skills[i].Description = sanitizeAuthorText(api.Skills[i].Description)
		api.Skills[i].Consequence = sanitizeAuthorText(api.Skills[i].Consequence)
	}
	for i := range api.Events {
		api.Events[i].Description = sanitizeAuthorText(api.Events[i].Description)
	}
	for i := range api.Uses {
		api.Uses[i].Why = sanitizeAuthorText(api.Uses[i].Why)
	}
}

func sanitizeAuthorText(value string) string {
	replacements := []string{
		"```qbox-", "",
		"```qdex-", "",
		"[platform]", "[author-data]",
		"<<<<<<< SEARCH", "",
		"=======", "",
		">>>>>>> REPLACE", "",
	}
	return strings.TrimSpace(strings.NewReplacer(replacements...).Replace(value))
}
