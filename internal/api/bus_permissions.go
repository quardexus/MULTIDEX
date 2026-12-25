// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/inference"
)

type busPermissionsSnapshot struct {
	PolicyMode      string                    `json:"policy_mode"`
	Consents        []appbus.ConsentView      `json:"consents"`
	Grants          []permissionGrantView     `json:"grants"`
	GrantRequests   []appbus.GrantRequest     `json:"grant_requests"`
	Plans           []appbus.Plan             `json:"plans"`
	Bundles         []appbus.PermissionBundle `json:"bundles"`
	BundleDecisions []appbus.BundleDecision   `json:"bundle_decisions"`
}

type permissionGrantView struct {
	appbus.Grant
	SideEffects   string                 `json:"side_effects,omitempty"`
	PolicyBlocked bool                   `json:"policy_blocked"`
	Reason        string                 `json:"reason,omitempty"`
	Available     *bool                  `json:"available,omitempty"`
	Details       map[string]interface{} `json:"details,omitempty"`
}

func (s *Server) currentProviderGrant(grant appbus.Grant) (inference.ProviderConfig, string, bool) {
	if s.providers == nil || s.appBus == nil || s.appRegistry == nil ||
		!strings.HasPrefix(grant.Principal, "app:") || grant.Tool != "infer" {
		return inference.ProviderConfig{}, "", false
	}
	caller := appbus.PermissionModule(grant.Principal, grant.App)
	if s.appBus.GrantPrincipal(caller) != grant.Principal {
		return inference.ProviderConfig{}, "", false
	}
	if _, exists := s.appRegistry.Describe(caller); !exists {
		return inference.ProviderConfig{}, "", false
	}
	for _, cfg := range s.providers.Store().Load().Providers {
		if providerGrantTarget(cfg) == grant.App {
			return cfg, caller, true
		}
	}
	return inference.ProviderConfig{}, "", false
}

func (s *Server) busPermissions() busPermissionsSnapshot {
	value := busPermissionsSnapshot{PolicyMode: "disabled", Consents: []appbus.ConsentView{},
		Grants: []permissionGrantView{}, GrantRequests: []appbus.GrantRequest{}, Plans: []appbus.Plan{}, Bundles: []appbus.PermissionBundle{}, BundleDecisions: []appbus.BundleDecision{}}
	if s.appBus == nil {
		return value
	}
	value.PolicyMode = s.appBus.PolicyMode()
	value.Consents = s.appBus.ConsentViews("")
	for _, grant := range s.appBus.Grants().List() {
		view := permissionGrantView{Grant: grant}
		if s.appRegistry != nil {
			if capability, exists := s.appRegistry.Capability(grant.App, grant.Tool); exists {
				view.SideEffects = capability.Tool.SideEffects
				if s.appBus.DestructivePolicyBlocked(grant.Principal, capability.Tool) {
					view.PolicyBlocked = true
					view.Reason = "destructive_policy"
				}
			}
		}
		if strings.HasPrefix(grant.App, "providers:") {
			cfg, caller, available := s.currentProviderGrant(grant)
			view.Available = &available
			if available {
				view.Details = s.providerGrantDetails(caller, cfg)
			}
		}
		value.Grants = append(value.Grants, view)
	}
	value.GrantRequests = s.appBus.GrantRequests()
	value.Plans = s.appBus.PendingPlans()
	value.Bundles = s.appBus.PermissionBundles()
	value.BundleDecisions = s.appBus.BundleDecisions()
	return value
}

// modulePermissions is the part of the permissions that the list of modules counts.
func (s *Server) modulePermissions() busPermissionsSnapshot {
	if s.appBus == nil {
		return busPermissionsSnapshot{PolicyMode: "disabled"}
	}
	return busPermissionsSnapshot{PolicyMode: s.appBus.PolicyMode(), Consents: s.appBus.ConsentViews(""),
		GrantRequests: s.appBus.GrantRequests(), Plans: s.appBus.PendingPlans(), Bundles: s.appBus.PendingBundles()}
}

// pendingConsentCounts counts the undecided consents of each calling app in one
// pass over a full snapshot. Asking the bus once per module rebuilt the whole
// registry listing every time, which made the status request the slowest
// interactive call once a few dozen modules were installed.
func pendingConsentCounts(views []appbus.ConsentView) map[string]int {
	counts := map[string]int{}
	for _, view := range views {
		if view.Pending {
			counts[view.Caller]++
		}
	}
	return counts
}

func (s *Server) handleBusPermissions(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, s.busPermissions())
}

// Package receipts are local host evidence; no client identity field is used.
func (s *Server) permissionIdentitySnapshot() appbus.PermissionIdentityView {
	lineages, receipts := map[string]string{}, map[string]string{}
	release := func() {}
	if s.moduleLineages != nil {
		s.moduleLineages.mu.RLock()
		release = s.moduleLineages.mu.RUnlock
		for app, entry := range s.moduleLineages.entries {
			if entry.OriginID != "" {
				lineages[app] = "l1-" + entry.OriginID
			}
			raw, _ := json.Marshal(entry)
			hash := sha256.Sum256(raw)
			receipts[app] = hex.EncodeToString(hash[:])
		}
	}
	return appbus.PermissionIdentityView{Release: release, Lineage: func(app string) string {
		if v := lineages[app]; v != "" {
			return v
		}
		return "source-v1"
	}, Identity: func(app string) string { return receipts[app] }}
}

func (s *Server) handleBusPermissionBatch(w http.ResponseWriter, r *http.Request) {
	if s.appBus == nil {
		jsonErr(w, "app bus is disabled", http.StatusNotFound)
		return
	}
	var body struct {
		App      string `json:"app"`
		Revision string `json:"revision"`
		Allow    *bool  `json:"allow"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		jsonErr(w, "invalid permission decision", http.StatusBadRequest)
		return
	}
	if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) || body.Allow == nil || body.App == "" || body.Revision == "" {
		jsonErr(w, "app, revision and allow are required", http.StatusBadRequest)
		return
	}
	receipt, err := s.appBus.DecidePermissionBundle(body.App, body.Revision, *body.Allow)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, appbus.ErrPermissionBundleChanged) {
			status = http.StatusConflict
		}
		jsonErr(w, err.Error(), status)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "decision": receipt, "snapshot": s.busPermissions()})
}

func (value busPermissionsSnapshot) pendingForModule(name string) int {
	count := 0
	bundled := false
	for _, bundle := range value.Bundles {
		if bundle.App == name {
			count += len(bundle.Items)
			bundled = true
		}
	}
	if value.PolicyMode == "declared" && !bundled {
		for _, consent := range value.Consents {
			if consent.Caller == name && consent.Pending {
				count++
			}
		}
	}
	now := time.Now()
	for _, request := range value.GrantRequests {
		if now.Before(request.ExpiresAt) && appbus.PermissionModule(request.Principal, request.App) == name {
			if bundled && strings.HasPrefix(request.Principal, "app:") {
				continue
			}
			count++
		}
	}
	for _, plan := range value.Plans {
		if plan.State == "issued" && now.Before(plan.ExpiresAt) && appbus.PermissionModule(plan.Principal, plan.App) == name {
			count++
		}
	}
	return count
}
