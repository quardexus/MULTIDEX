// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

type RecommendationItem struct {
	ProfileID string `json:"profile_id"`
	Reason    string `json:"reason"`
}
type PlanRecommendationRequest struct {
	Mode  string               `json:"mode"`
	Items []RecommendationItem `json:"items"`
}
type PlanRecommendation struct {
	Mode      string `json:"mode"`
	PrimaryID string `json:"primary_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type PlanRequest struct {
	Project         string                     `json:"project"`
	Backend         bool                       `json:"backend"`
	ProviderID      string                     `json:"provider_id,omitempty"`
	ProfileID       string                     `json:"profile_id,omitempty"`
	EnvironmentID   string                     `json:"environment_id,omitempty"`
	Entrypoint      string                     `json:"entrypoint,omitempty"`
	Targets         []string                   `json:"targets,omitempty"`
	PreserveTargets []string                   `json:"preserve_targets,omitempty"`
	BaseRef         string                     `json:"base_ref,omitempty"`
	Recommendation  *PlanRecommendationRequest `json:"recommendation,omitempty"`
	// API records that the app declares a module API for other apps or
	// agents. It selects no build choice; the agent host uses it to name
	// the instruction topics a ready plan needs next.
	API bool `json:"api,omitempty"`
	// Interfaces are gui, cli or both; by default a new module has a page only.
	Interfaces []string `json:"interfaces,omitempty"`
	// BaseTargets and BaseInterfaces describe the package behind base_ref, set by the host.
	BaseTargets    []string `json:"-"`
	BaseInterfaces []string `json:"-"`
}

// SourceDecision is intentionally absent from PlanRequest: neither a default
// nor an inferred recommendation may omit project sources. Only a separate,
// explicit configure operation can record that choice for the build spec.
type SourceDecision struct {
	Policy string `json:"policy"`
	Reason string `json:"reason,omitempty"`
}
type ConfigureRequest struct {
	PlanRef          string            `json:"plan_ref"`
	ExpectedRevision uint64            `json:"expected_revision"`
	Answers          map[string]string `json:"answers"`
	SourceChoice     *SourceDecision   `json:"source_choice,omitempty"`
}
type ChoiceOption struct {
	ID              string         `json:"id"`
	Title           string         `json:"title"`
	ProviderID      string         `json:"provider_id,omitempty"`
	ProviderName    string         `json:"provider_name,omitempty"`
	Variant         string         `json:"variant,omitempty"`
	Reason          string         `json:"reason,omitempty"`
	Recommended     bool           `json:"recommended,omitempty"`
	Ready           *bool          `json:"ready,omitempty"`
	Environment     string         `json:"environment,omitempty"`
	EnvironmentID   string         `json:"environment_id,omitempty"`
	Environments    []ChoiceOption `json:"environments,omitempty"`
	Targets         []string       `json:"targets,omitempty"`
	SuggestedTarget string         `json:"suggested_target,omitempty"`
	Portable        bool           `json:"portable,omitempty"`
	UsageCount      uint64         `json:"usage_count,omitempty"`
	AppsCount       int            `json:"apps_count,omitempty"`
	Backend         *bool          `json:"backend,omitempty"`
	CLI             *bool          `json:"cli,omitempty"` // false: this backend stack cannot start a console client
}
type PlanChoice struct {
	Multiple  bool           `json:"multiple,omitempty"`
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Options   []ChoiceOption `json:"options"`
	Required  bool           `json:"required"`
	Suggested string         `json:"suggested,omitempty"`
}
type PlanView struct {
	State               string              `json:"state"`
	PlanRef             string              `json:"plan_ref"`
	Spec                BuildSpec           `json:"spec"`
	Revision            uint64              `json:"revision"`
	Choices             []PlanChoice        `json:"choices"`
	Recommendation      *PlanRecommendation `json:"recommendation,omitempty"`
	PrimaryOption       *ChoiceOption       `json:"primary_option,omitempty"`
	AlternativeProfiles []ChoiceOption      `json:"alternative_profiles,omitempty"`
	API                 bool                `json:"api,omitempty"`
}
type planRecord struct {
	Schema                string                     `json:"schema"`
	Owner                 string                     `json:"owner"`
	RequestID             string                     `json:"request_id"`
	RequestSHA256         string                     `json:"request_sha256"`
	Spec                  BuildSpec                  `json:"spec"`
	Recommendation        *PlanRecommendationRequest `json:"recommendation,omitempty"`
	CreatedAt             time.Time                  `json:"created_at"`
	UpdatedAt             time.Time                  `json:"updated_at"`
	LastConfigureSHA256   string                     `json:"last_configure_sha256,omitempty"`
	LastConfigureRevision uint64                     `json:"last_configure_revision,omitempty"`
	API                   bool                       `json:"api,omitempty"`
}

// recordView is the plan's current view with the request facts the record
// keeps beside its build spec.
func (m *Manager) recordView(rec planRecord, appCounts map[string]int) (PlanView, error) {
	view, err := m.planViewLocked(rec.Spec, rec.Recommendation, appCounts)
	view.API = rec.API
	return view, err
}

func digestJSON(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func planID(owner, requestID string) string {
	return "plan-" + strings.TrimPrefix(operationID(owner, requestID), "op-")
}
func (m *Manager) planPath(id string) (string, error) {
	if len(id) != 69 || !strings.HasPrefix(id, "plan-") || !sha256Pattern.MatchString(id[5:]) {
		return "", &Failure{Code: "plan_unknown", Message: "Unknown build plan."}
	}
	return filepath.Join(m.root, "plans", id+".json"), nil
}
func (m *Manager) readPlanLocked(owner, id string) (planRecord, error) {
	file, err := m.planPath(id)
	if err != nil {
		return planRecord{}, err
	}
	raw, err := securematerial.ReadBounded(file, operationLimit)
	if err != nil {
		return planRecord{}, &Failure{Code: "plan_unknown", Message: "Unknown build plan."}
	}
	var rec planRecord
	if json.Unmarshal(raw, &rec) != nil || rec.Schema != Schema || rec.Owner != owner || rec.Spec.ID != id || planID(rec.Owner, rec.RequestID) != id || rec.Spec.Revision == 0 {
		return rec, &Failure{Code: "plan_unknown", Message: "Unknown build plan."}
	}
	if err := validateSourceChoice(rec.Spec.Source); err != nil {
		return rec, err
	}
	if rec.Spec.Fingerprint != specFingerprint(rec.Spec) {
		return rec, &Failure{Code: "plan_integrity", Message: "Build plan integrity differs."}
	}
	return rec, nil
}
func specFingerprint(spec BuildSpec) string { spec.Fingerprint = ""; return digestJSON(spec) }
func validateSourceChoice(choice SourceChoice) error {
	switch choice.Policy {
	case "include":
		if choice.ChoiceRef == "" && choice.Reason == "" {
			return nil
		}
	case "omit":
		if strings.HasPrefix(choice.ChoiceRef, "choice-") && strings.TrimSpace(choice.Reason) != "" {
			return nil
		}
	}
	return &Failure{Code: "source_choice_required", Message: "Source omission requires a recorded explicit choice for this build plan."}
}
func (m *Manager) writePlanLocked(rec planRecord) error {
	file, err := m.planPath(rec.Spec.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err = securematerial.AtomicWrite(file, raw, operationLimit); err != nil {
		observed, readErr := os.ReadFile(file)
		if readErr == nil && bytes.Equal(raw, observed) {
			return &Failure{Code: "outcome_unknown", Message: "Build choices were saved but durable persistence could not be confirmed. Read this plan before retrying."}
		}
		return err
	}
	return nil
}

func (m *Manager) appCountsSnapshot() map[string]int {
	if m.options.AppCounts == nil {
		return nil
	}
	return m.options.AppCounts()
}

func clipRunes(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if maxRunes <= 0 || len(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func (m *Manager) allRegisteredProfilesLocked() (map[string]Provider, map[string]Profile) {
	providersByProfile := map[string]Provider{}
	profilesByID := map[string]Profile{}
	for _, provider := range m.providersLocked() {
		for _, profile := range provider.Profiles {
			providersByProfile[profile.ID] = provider
			profilesByID[profile.ID] = profile
		}
	}
	return providersByProfile, profilesByID
}

func (m *Manager) sanitizeRecommendationLocked(req *PlanRecommendationRequest) *PlanRecommendationRequest {
	if req == nil || len(req.Items) == 0 {
		return nil
	}
	_, profilesByID := m.allRegisteredProfilesLocked()
	mode := "ranked"
	if req.Mode == "single" {
		mode = "single"
	}
	seen := map[string]bool{}
	items := make([]RecommendationItem, 0, min(len(req.Items), 5))
	for _, item := range req.Items {
		id := strings.TrimSpace(item.ProfileID)
		if id == "" || seen[id] {
			continue
		}
		if _, ok := profilesByID[id]; !ok {
			continue
		}
		seen[id] = true
		items = append(items, RecommendationItem{
			ProfileID: id,
			Reason:    clipRunes(item.Reason, 240),
		})
		if len(items) >= 5 {
			break
		}
	}
	if len(items) == 0 {
		return nil
	}
	return &PlanRecommendationRequest{Mode: mode, Items: items}
}

func (m *Manager) buildProfileOptionLocked(provider Provider, profile Profile, appCounts map[string]int, reason string, recommended bool) ChoiceOption {
	backend := profile.Backend
	opt := ChoiceOption{
		ID:           profile.ID,
		Title:        profile.Name,
		ProviderID:   provider.ID,
		ProviderName: provider.Name,
		Variant:      ProfileVariantLabel(provider, profile),
		Reason:       reason,
		Recommended:  recommended,
		Portable:     PortableProfile(profile),
		UsageCount:   m.state.Preferences.Usage[profile.ID],
		AppsCount:    appCounts[provider.ID],
		Backend:      &backend,
		CLI:          noConsole(profile),
	}
	hostID := m.options.Host.ID()
	targets := make([]string, 0, len(profile.Capabilities))
	hostAvailable := false
	for _, c := range profile.Capabilities {
		if c.Build != "unavailable" {
			targets = append(targets, c.Target)
			if c.Target == hostID {
				hostAvailable = true
			}
		}
	}
	if len(targets) > 0 {
		opt.Targets = targets
		if hostAvailable {
			opt.SuggestedTarget = hostID
		} else {
			opt.SuggestedTarget = targets[0]
		}
	}
	if provider.ID == "multidex.web" {
		ready := true
		opt.Ready = &ready
		opt.Environment = "built-in"
		return opt
	}
	envs := []ChoiceOption{}
	defaultID := m.state.Preferences.Defaults[provider.ID]
	var defaultEnv *ChoiceOption
	for _, e := range m.state.Environments {
		if e.ProviderID == provider.ID && e.Status == "ready" && e.Target == hostID && ProfileEnvironmentReady(profile.ID, e) {
			entry := ChoiceOption{ID: e.ID, Title: e.Version + " · " + e.Source}
			envs = append(envs, entry)
		}
	}
	slices.SortFunc(envs, func(a, b ChoiceOption) int { return strings.Compare(a.ID, b.ID) })
	for i := range envs {
		if envs[i].ID == defaultID {
			defaultEnv = &envs[i]
			break
		}
	}
	if defaultEnv == nil && len(envs) > 0 {
		defaultEnv = &envs[0]
	}
	ready := len(envs) > 0
	opt.Ready = &ready
	if defaultEnv != nil {
		opt.EnvironmentID = defaultEnv.ID
		opt.Environment = defaultEnv.Title
	}
	if len(envs) > 0 {
		opt.Environments = envs
	}
	return opt
}

func (m *Manager) Plan(ctx context.Context, owner, requestID string, request PlanRequest) (PlanView, error) {
	if err := ctx.Err(); err != nil {
		return PlanView{}, err
	}
	if owner == "" || len(owner) > 256 || requestID == "" || len(requestID) > 160 || strings.TrimSpace(request.Project) == "" || len(request.Project) > 160 || len(request.BaseRef) > 256 {
		return PlanView{}, &Failure{Code: "invalid_request", Message: "A project and stable plan request ID are required."}
	}
	if request.Entrypoint != "" && !validEntrypoint(request.Entrypoint) {
		return PlanView{}, &Failure{Code: "invalid_entrypoint", Message: "Entrypoint must be a relative project path."}
	}
	appCounts := m.appCountsSnapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return PlanView{}, &Failure{Code: "host_stopping", Message: "Development environments are stopping."}
	}
	id := planID(owner, requestID)
	fingerprint := digestJSON(request)
	file, _ := m.planPath(id)
	if _, err := os.Stat(file); err == nil {
		rec, err := m.readPlanLocked(owner, id)
		if err != nil {
			return PlanView{}, err
		}
		if rec.RequestSHA256 != fingerprint {
			return PlanView{}, &Failure{Code: "request_conflict", Message: "This plan request ID was already used with different arguments."}
		}
		return m.recordView(rec, appCounts)
	} else if !errors.Is(err, os.ErrNotExist) {
		return PlanView{}, err
	}
	spec := BuildSpec{ID: id, Revision: 1, Project: request.Project, Backend: request.Backend, BaseRef: request.BaseRef, ProviderID: request.ProviderID, ProfileID: request.ProfileID, EnvironmentID: request.EnvironmentID, Entrypoint: request.Entrypoint, Targets: append([]string{}, request.Targets...), PreserveTargets: append([]string(nil), request.PreserveTargets...), Source: SourceChoice{Policy: "include"}}
	switch {
	case len(request.Interfaces) > 0:
		spec.Interfaces = slices.Clone(request.Interfaces)
	case len(request.BaseInterfaces) > 0:
		spec.Interfaces = slices.Clone(request.BaseInterfaces)
	case spec.BaseRef == "":
		spec.Interfaces = []string{InterfaceGUI}
	}
	if !spec.Backend && spec.ProviderID == "" && spec.ProfileID == "" {
		spec.ProviderID = "multidex.web"
		spec.ProfileID = "multidex.web/static"
	}
	if err := m.normalizeSpecLocked(&spec); err != nil {
		return PlanView{}, err
	}
	if spec.BaseRef != "" && spec.ProfileID != "" && len(spec.Targets)+len(spec.PreserveTargets) == 0 && len(request.BaseTargets) > 0 {
		kept := spec
		kept.Targets = slices.Clone(request.BaseTargets)
		if m.normalizeSpecLocked(&kept) == nil {
			spec = kept
		}
	}
	recRecommendation := m.sanitizeRecommendationLocked(request.Recommendation)
	view, err := m.planViewLocked(spec, recRecommendation, appCounts)
	if err != nil {
		return PlanView{}, err
	}
	view.API = request.API
	now := time.Now().UTC()
	rec := planRecord{Schema: Schema, Owner: owner, RequestID: requestID, RequestSHA256: fingerprint, Spec: spec, Recommendation: recRecommendation, CreatedAt: now, UpdatedAt: now, API: request.API}
	if err := m.writePlanLocked(rec); err != nil {
		return PlanView{}, err
	}
	return view, nil
}

func validEntrypoint(value string) bool {
	return value != "" && len(value) <= 512 && !strings.ContainsAny(value, "\\:\x00\r\n") && !strings.HasPrefix(value, "/") && value != ".." && !strings.HasPrefix(value, "../") && path.Clean(value) == value
}
func (m *Manager) profileLocked(spec BuildSpec) (Provider, Profile, error) {
	providers := m.providersLocked()
	if spec.ProviderID != "" && spec.ProviderVersion != "" {
		p, err := m.providerVersionLocked(spec.ProviderID, spec.ProviderVersion)
		if err != nil {
			return Provider{}, Profile{}, err
		}
		providers = []Provider{p}
	}
	for _, provider := range providers {
		if spec.ProviderID != "" && provider.ID != spec.ProviderID {
			continue
		}
		for _, profile := range provider.Profiles {
			if profile.ID == spec.ProfileID {
				return provider, profile, nil
			}
		}
	}
	return Provider{}, Profile{}, &Failure{Code: "unknown_profile", Message: "The requested profile is not registered under this provider."}
}
func (m *Manager) normalizeSpecLocked(spec *BuildSpec) error {
	preserved := map[string]bool{}
	if len(spec.PreserveTargets) > 0 {
		if spec.BaseRef == "" {
			return &Failure{Code: "base_ref_required", Message: "Preserving existing compiled targets requires base_ref pointing to the base QBOX 2 package."}
		}
		for _, target := range spec.PreserveTargets {
			if !ValidTarget(target) || preserved[target] {
				return &Failure{Code: "invalid_target", Message: "Preserved targets must be known, exact and unique."}
			}
			preserved[target] = true
		}
	}
	if spec.ProviderID != "" {
		p, err := m.providerVersionLocked(spec.ProviderID, spec.ProviderVersion)
		if err != nil {
			return err
		}
		if spec.ProfileID == "" && len(p.Profiles) == 1 {
			spec.ProfileID = p.Profiles[0].ID
		}
	}
	if spec.ProfileID != "" {
		p, profile, err := m.profileLocked(*spec)
		if err != nil {
			return err
		}
		if profile.Backend != spec.Backend {
			return &Failure{Code: "profile_backend_mismatch", Message: "The selected profile does not match whether this project needs a backend."}
		}
		spec.ProviderID = p.ID
		spec.ProviderVersion = p.Version
		if spec.Entrypoint == "" {
			spec.Entrypoint = profile.Entrypoint
		}
		if !validEntrypoint(spec.Entrypoint) {
			return &Failure{Code: "invalid_entrypoint", Message: "The profile entrypoint is not a relative project path."}
		}
		if err := m.bindDockerLocked(spec); err != nil {
			return err
		}
		if spec.EnvironmentID != "" {
			e, ok := m.state.Environments[spec.EnvironmentID]
			if !ok || e.Status != "ready" || e.ProviderID != p.ID || e.Target != m.options.Host.ID() {
				return &Failure{Code: "environment_unavailable", Message: "The selected environment is not ready for the project profile."}
			}
			if !ProfileEnvironmentReady(profile.ID, e) {
				return &Failure{Code: "environment_unavailable", Message: "The selected environment lacks the verified tooling required by this profile."}
			}
			spec.EnvironmentVersion = e.Version
		}
		seen := map[string]bool{}
		for _, target := range spec.Targets {
			if !ValidTarget(target) || seen[target] {
				return &Failure{Code: "invalid_target", Message: "Build targets must be known, exact and unique."}
			}
			seen[target] = true
			capability, found := findCapability(profile, target)
			if !preserved[target] && (!found || capability.Build == "unavailable") {
				return &Failure{Code: "target_unavailable", Message: "This profile cannot build " + target + " on the current host."}
			}
		}
		if len(spec.Targets) > 0 && len(preserved) > 0 {
			for _, target := range spec.PreserveTargets {
				if !seen[target] {
					return &Failure{Code: "invalid_target", Message: "Every preserved target must remain in targets: " + target}
				}
			}
			if len(BuildTargets(*spec)) == 0 {
				return &Failure{Code: "invalid_target", Message: "Select at least one new target to build on this host alongside preserved targets."}
			}
		}
	}
	if err := normalizeInterfaces(spec); err != nil {
		return err
	}
	if err := validateSourceChoice(spec.Source); err != nil {
		return err
	}
	spec.Fingerprint = specFingerprint(*spec)
	return nil
}
func findCapability(profile Profile, target string) (Capability, bool) {
	for _, c := range profile.Capabilities {
		if c.Target == target {
			return c, true
		}
	}
	return Capability{}, false
}

func (m *Manager) planViewLocked(spec BuildSpec, recRecommendation *PlanRecommendationRequest, appCounts map[string]int) (PlanView, error) {
	view := PlanView{State: "ready", PlanRef: spec.ID, Spec: spec, Revision: spec.Revision, Choices: []PlanChoice{}}
	sanitized := m.sanitizeRecommendationLocked(recRecommendation)
	recommendedOrder := map[string]int{}
	recommendedReason := map[string]string{}
	if sanitized != nil {
		for idx, item := range sanitized.Items {
			recommendedOrder[item.ProfileID] = idx
			recommendedReason[item.ProfileID] = item.Reason
		}
	}
	providersByProfile, _ := m.allRegisteredProfilesLocked()
	buildRankedOptions := func(allProfiles []Profile, wantBackend bool, enrich bool) []ChoiceOption {
		matching := make([]Profile, 0, len(allProfiles))
		for _, p := range allProfiles {
			if p.Backend == wantBackend {
				matching = append(matching, p)
			}
		}
		if !enrich {
			out := make([]ChoiceOption, 0, len(matching))
			for _, p := range matching {
				prov := providersByProfile[p.ID]
				out = append(out, ChoiceOption{
					ID:           p.ID,
					Title:        p.Name,
					ProviderID:   prov.ID,
					ProviderName: prov.Name,
					Variant:      ProfileVariantLabel(prov, p),
					CLI:          noConsole(p),
				})
			}
			return out
		}
		recBucket := make([]ChoiceOption, 0, len(matching))
		readyBucket := make([]ChoiceOption, 0, len(matching))
		otherBucket := make([]ChoiceOption, 0, len(matching))
		recIdx := map[string]int{}
		for _, p := range matching {
			prov := providersByProfile[p.ID]
			reason, isRec := recommendedReason[p.ID]
			opt := m.buildProfileOptionLocked(prov, p, appCounts, reason, isRec)
			if isRec {
				recIdx[opt.ID] = recommendedOrder[opt.ID]
				recBucket = append(recBucket, opt)
			} else if opt.Ready != nil && *opt.Ready {
				readyBucket = append(readyBucket, opt)
			} else {
				otherBucket = append(otherBucket, opt)
			}
		}
		slices.SortFunc(recBucket, func(a, b ChoiceOption) int { return recIdx[a.ID] - recIdx[b.ID] })
		out := make([]ChoiceOption, 0, len(matching))
		out = append(out, recBucket...)
		out = append(out, readyBucket...)
		out = append(out, otherBucket...)
		return out
	}
	if spec.ProfileID == "" {
		providers := m.providersLocked()
		if spec.ProviderID != "" {
			p, err := m.providerLocked(spec.ProviderID)
			if err != nil {
				return view, err
			}
			providers = []Provider{p}
		}
		profiles, err := RankProfiles(providers, m.state.Preferences.Usage, "")
		if err != nil {
			return view, err
		}
		enrich := sanitized != nil
		choice := PlanChoice{ID: "profile_id", Title: "Choose a development stack", Required: true, Options: buildRankedOptions(profiles, spec.Backend, enrich)}
		if len(choice.Options) == 0 {
			return view, &Failure{Code: "no_profiles", Message: "No registered profile supports this project."}
		}
		choice.Suggested = choice.Options[0].ID
		view.Choices = append(view.Choices, choice)
		if sanitized != nil {
			primary := choice.Options[0]
			primaryReason := primary.Reason
			if primaryReason == "" && len(sanitized.Items) > 0 {
				primaryReason = sanitized.Items[0].Reason
			}
			view.Recommendation = &PlanRecommendation{
				Mode:      sanitized.Mode,
				PrimaryID: primary.ID,
				Reason:    primaryReason,
			}
			if spec.ProviderID == "" {
				allProfiles, err := RankProfiles(m.providersLocked(), m.state.Preferences.Usage, "")
				if err == nil {
					if alts := buildRankedOptions(allProfiles, !spec.Backend, true); len(alts) > 0 {
						view.AlternativeProfiles = alts
					}
				}
			}
		}
	} else {
		provider, profile, err := m.profileLocked(spec)
		if err != nil {
			return view, err
		}
		if spec.Targets == nil || len(spec.Targets) == 0 {
			choice := PlanChoice{ID: "targets", Multiple: true, Title: "Where should this application run?", Required: true, Options: []ChoiceOption{}, Suggested: m.options.Host.ID()}
			seenOption := map[string]bool{}
			for _, preserved := range spec.PreserveTargets {
				if !seenOption[preserved] {
					seenOption[preserved] = true
					choice.Options = append(choice.Options, ChoiceOption{ID: preserved, Title: preserved})
				}
			}
			hostBuildable := false
			for _, c := range profile.Capabilities {
				if c.Build != "unavailable" {
					if c.Target == m.options.Host.ID() {
						hostBuildable = true
					}
					if !seenOption[c.Target] {
						seenOption[c.Target] = true
						choice.Options = append(choice.Options, ChoiceOption{ID: c.Target, Title: c.Target})
					}
				}
			}
			if len(spec.PreserveTargets) > 0 {
				suggested := append([]string(nil), spec.PreserveTargets...)
				if hostBuildable && !slices.Contains(suggested, m.options.Host.ID()) {
					suggested = append(suggested, m.options.Host.ID())
				}
				choice.Suggested = strings.Join(suggested, ",")
			}
			view.Choices = append(view.Choices, choice)
		}
		if provider.ID != "multidex.web" && spec.EnvironmentID == "" && HasNativeTargets(BuildTargets(spec)) {
			options := []ChoiceOption{}
			for _, e := range m.state.Environments {
				if e.ProviderID == provider.ID && e.Status == "ready" && e.Target == m.options.Host.ID() && ProfileEnvironmentReady(profile.ID, e) {
					options = append(options, ChoiceOption{ID: e.ID, Title: e.Version + " · " + e.Source})
				}
			}
			slices.SortFunc(options, func(a, b ChoiceOption) int { return strings.Compare(a.ID, b.ID) })
			// Environment preparation is surfaced as a separate explicit action;
			// a missing SDK must never be labelled a build-ready plan.
			view.Choices = append(view.Choices, PlanChoice{ID: "environment_id", Title: "Select or prepare a development environment", Required: true, Options: options, Suggested: m.state.Preferences.Defaults[provider.ID]})
		}
		if sanitized != nil {
			reason := recommendedReason[profile.ID]
			if reason == "" && len(sanitized.Items) > 0 {
				reason = sanitized.Items[0].Reason
			}
			opt := m.buildProfileOptionLocked(provider, profile, appCounts, reason, true)
			view.PrimaryOption = &opt
			view.Recommendation = &PlanRecommendation{
				Mode:      sanitized.Mode,
				PrimaryID: profile.ID,
				Reason:    reason,
			}
			if allProfiles, err := RankProfiles(m.providersLocked(), m.state.Preferences.Usage, ""); err == nil {
				alts := make([]ChoiceOption, 0, len(allProfiles))
				for _, wantBackend := range []bool{spec.Backend, !spec.Backend} {
					for _, candidate := range buildRankedOptions(allProfiles, wantBackend, true) {
						if candidate.ID != profile.ID {
							alts = append(alts, candidate)
						}
					}
				}
				if len(alts) > 0 {
					view.AlternativeProfiles = alts
				}
			}
		}
	}
	if len(view.Choices) > 0 {
		view.State = "input_required"
	}
	return view, nil
}

func (m *Manager) PlanStatus(owner, ref string) (PlanView, error) {
	appCounts := m.appCountsSnapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readPlanLocked(owner, ref)
	if err != nil {
		return PlanView{}, err
	}
	return m.recordView(rec, appCounts)
}

func (m *Manager) Configure(ctx context.Context, owner string, request ConfigureRequest) (PlanView, error) {
	if err := ctx.Err(); err != nil {
		return PlanView{}, err
	}
	appCounts := m.appCountsSnapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return PlanView{}, &Failure{Code: "host_stopping", Message: "Development environments are stopping."}
	}
	rec, err := m.readPlanLocked(owner, request.PlanRef)
	if err != nil {
		return PlanView{}, err
	}
	fingerprint := digestJSON(request)
	if rec.LastConfigureRevision == request.ExpectedRevision && rec.LastConfigureSHA256 == fingerprint {
		return m.recordView(rec, appCounts)
	}
	if rec.Spec.Revision != request.ExpectedRevision {
		return PlanView{}, &Failure{Code: "revision_conflict", Message: "Build choices changed; read the current plan before configuring it."}
	}
	view, err := m.planViewLocked(rec.Spec, rec.Recommendation, appCounts)
	if err != nil {
		return PlanView{}, err
	}
	for id := range request.Answers {
		switch id {
		case "profile_id", "targets", "environment_id", "interfaces":
		default:
			return PlanView{}, &Failure{Code: "invalid_choice", Message: "The answer is not a current choice: " + id}
		}
	}
	validateChoice := func(v PlanView, id, value string) bool {
		for _, choice := range v.Choices {
			if choice.ID == id {
				if choice.Multiple {
					return validMultipleAnswer(choice, value)
				}
				for _, option := range choice.Options {
					if option.ID == value {
						return true
					}
				}
				return false
			}
		}
		return false
	}
	// Checked with the stack and targets this same call chooses.
	if value, ok := request.Answers["interfaces"]; ok {
		rec.Spec.Interfaces = strings.Split(value, ",")
	}
	// Apply answers in deterministic dependency order (profile_id -> targets ->
	// environment_id) so one atomic Configure call can confirm or revise stack,
	// targets and environment together.
	if value, ok := request.Answers["profile_id"]; ok {
		valid := validateChoice(view, "profile_id", value)
		var switchedProvider Provider
		var switchedProfile Profile
		switched := false
		if !valid {
			providersByProfile, profilesByID := m.allRegisteredProfilesLocked()
			if prof, exists := profilesByID[value]; exists {
				switchedProvider = providersByProfile[value]
				switchedProfile = prof
				valid = true
				switched = true
			}
		}
		if !valid {
			return PlanView{}, &Failure{Code: "invalid_choice", Message: "The answer is not a current choice: profile_id"}
		}
		if switched && value != rec.Spec.ProfileID {
			if len(rec.Spec.PreserveTargets) > 0 {
				return PlanView{}, &Failure{Code: "invalid_choice", Message: "Cannot change stack profile while preserving compiled targets from the base package."}
			}
			rec.Spec.Backend = switchedProfile.Backend
			rec.Spec.ProviderID = switchedProvider.ID
			rec.Spec.ProviderVersion = switchedProvider.Version
			rec.Spec.ProfileID = switchedProfile.ID
			rec.Spec.Entrypoint = switchedProfile.Entrypoint
			rec.Spec.EnvironmentID = ""
			rec.Spec.EnvironmentVersion = ""
			rec.Spec.Targets = nil
		} else if !switched {
			rec.Spec.ProfileID = value
		}
		if err := m.normalizeSpecLocked(&rec.Spec); err != nil {
			return PlanView{}, err
		}
		view, err = m.planViewLocked(rec.Spec, rec.Recommendation, appCounts)
		if err != nil {
			return PlanView{}, err
		}
	}
	if value, ok := request.Answers["targets"]; ok {
		valid := validateChoice(view, "targets", value)
		if !valid && rec.Spec.ProfileID != "" && len(rec.Spec.Targets) > 0 {
			if _, profile, profErr := m.profileLocked(rec.Spec); profErr == nil {
				targetChoice := PlanChoice{ID: "targets", Multiple: true}
				seenOpt := map[string]bool{}
				for _, preserved := range rec.Spec.PreserveTargets {
					if !seenOpt[preserved] {
						seenOpt[preserved] = true
						targetChoice.Options = append(targetChoice.Options, ChoiceOption{ID: preserved, Title: preserved})
					}
				}
				for _, c := range profile.Capabilities {
					if c.Build != "unavailable" && !seenOpt[c.Target] {
						seenOpt[c.Target] = true
						targetChoice.Options = append(targetChoice.Options, ChoiceOption{ID: c.Target, Title: c.Target})
					}
				}
				valid = validMultipleAnswer(targetChoice, value)
			}
		}
		if !valid {
			return PlanView{}, &Failure{Code: "invalid_choice", Message: "The answer is not a current choice: targets"}
		}
		rec.Spec.Targets = strings.Split(value, ",")
		if !HasNativeTargets(BuildTargets(rec.Spec)) {
			rec.Spec.EnvironmentID = ""
			rec.Spec.EnvironmentVersion = ""
		}
		if _, hasEnv := request.Answers["environment_id"]; hasEnv {
			view, err = m.planViewLocked(rec.Spec, rec.Recommendation, appCounts)
			if err != nil {
				return PlanView{}, err
			}
		}
	}
	if value, ok := request.Answers["environment_id"]; ok {
		valid := validateChoice(view, "environment_id", value)
		if !valid && rec.Spec.ProfileID != "" && rec.Spec.EnvironmentID != "" {
			if provider, profile, profErr := m.profileLocked(rec.Spec); profErr == nil && provider.ID != "multidex.web" {
				if e, exists := m.state.Environments[value]; exists && e.ProviderID == provider.ID && e.Status == "ready" && e.Target == m.options.Host.ID() && ProfileEnvironmentReady(profile.ID, e) {
					valid = true
				}
			}
		}
		if !valid {
			return PlanView{}, &Failure{Code: "invalid_choice", Message: "The answer is not a current choice: environment_id"}
		}
		rec.Spec.EnvironmentID = value
	}
	if request.SourceChoice != nil {
		choice := request.SourceChoice
		switch choice.Policy {
		case "include":
			rec.Spec.Source = SourceChoice{Policy: "include"}
		case "omit":
			if strings.TrimSpace(choice.Reason) == "" || len(choice.Reason) > 1024 {
				return PlanView{}, &Failure{Code: "source_choice_required", Message: "Record the user's explicit request before omitting project sources."}
			}
			rec.Spec.Source = SourceChoice{Policy: "omit", Reason: strings.TrimSpace(choice.Reason), ChoiceRef: "choice-" + digestJSON([]any{owner, rec.Spec.ID, rec.Spec.Revision, choice})}
		default:
			return PlanView{}, &Failure{Code: "invalid_source_policy", Message: "Source policy must be include or omit."}
		}
	}
	rec.Spec.Revision++
	if err := m.normalizeSpecLocked(&rec.Spec); err != nil {
		return PlanView{}, err
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastConfigureSHA256 = fingerprint
	rec.LastConfigureRevision = request.ExpectedRevision
	view, err = m.recordView(rec, appCounts)
	if err != nil {
		return PlanView{}, err
	}
	if err := m.writePlanLocked(rec); err != nil {
		return PlanView{}, err
	}
	return view, nil
}

// ReadySpec is the builder's authority check. It rereads the host-owned source
// decision and exact revision, and revalidates the selected executable bytes.
func (m *Manager) ReadySpec(ctx context.Context, owner, ref string, revision uint64) (BuildSpec, error) {
	view, err := m.PlanStatus(owner, ref)
	if err != nil {
		return BuildSpec{}, err
	}
	if view.Revision != revision {
		return BuildSpec{}, &Failure{Code: "revision_conflict", Message: "The build plan changed before the build started."}
	}
	if view.State != "ready" {
		return BuildSpec{}, &Failure{Code: "build_choices_required", Message: "Complete the build choices before starting this build."}
	}
	m.mu.Lock()
	current := view.Spec
	err = m.normalizeSpecLocked(&current)
	m.mu.Unlock()
	if err != nil {
		return BuildSpec{}, err
	}
	if current.ProviderVersion != view.Spec.ProviderVersion || current.EnvironmentVersion != view.Spec.EnvironmentVersion {
		return BuildSpec{}, &Failure{Code: "plan_changed", Message: "The provider or environment changed after the plan was saved. Review the exact build choices again."}
	}
	if view.Spec.EnvironmentID != "" {
		if _, err := m.ResolveByID(ctx, view.Spec.EnvironmentID); err != nil {
			return BuildSpec{}, err
		}
	}
	if HasContainerTargets(BuildTargets(view.Spec)) {
		if _, err := m.ResolveDocker(ctx, view.Spec.Docker); err != nil {
			return BuildSpec{}, err
		}
	}
	return view.Spec, nil
}

func validMultipleAnswer(choice PlanChoice, value string) bool {
	allowed := map[string]bool{}
	for _, option := range choice.Options {
		allowed[option.ID] = true
	}
	seen := map[string]bool{}
	for _, answer := range strings.Split(value, ",") {
		if !allowed[answer] || seen[answer] {
			return false
		}
		seen[answer] = true
	}
	return len(seen) > 0
}
