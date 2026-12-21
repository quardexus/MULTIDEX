// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/modulegroup"
	"github.com/quardexus/multidex/internal/modulekind"
)

type moduleGroupView struct {
	modulegroup.Group
	ModuleCount int `json:"module_count"`
}

func (s *Server) handleListModuleGroups(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, map[string]interface{}{"groups": s.moduleGroupViews()})
}

func (s *Server) handleGetModuleGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	group, ok := s.groups.Get(id)
	if !ok {
		jsonErr(w, "group not found", http.StatusNotFound)
		return
	}
	count := 0
	for _, module := range s.dexus.ListModules() {
		if s.groups.Resolve(module.Name, s.moduleType(module.Name)) == group.ID {
			count++
		}
	}
	jsonOK(w, moduleGroupView{Group: group, ModuleCount: count})
}

func (s *Server) handleCreateModuleGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Order int    `json:"order,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		jsonErr(w, "invalid group: "+err.Error(), http.StatusBadRequest)
		return
	}
	group, err := s.groups.Create(modulegroup.Group{
		ID: body.ID, Title: body.Title, Order: body.Order,
	})
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.publishModuleGroupsChanged("", group.ID)
	jsonStatus(w, http.StatusCreated, group)
}

func (s *Server) handleUpdateModuleGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Order *int   `json:"order,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		jsonErr(w, "invalid group: "+err.Error(), http.StatusBadRequest)
		return
	}
	group, err := s.groups.Update(r.PathValue("id"), body.Title, body.Order)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.publishModuleGroupsChanged("", group.ID)
	jsonOK(w, group)
}

func (s *Server) handleDeleteModuleGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.groups.Delete(id); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.publishModuleGroupsChanged("", id)
	jsonOK(w, map[string]string{"message": "group deleted"})
}

func (s *Server) handlePutModuleGroup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) || !s.moduleExists(name) {
		jsonErr(w, "module not found", http.StatusNotFound)
		return
	}
	var body struct {
		GroupID string `json:"group_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		jsonErr(w, "invalid group assignment: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.groups.Assign(name, body.GroupID); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	resolved := s.groups.Resolve(name, s.moduleType(name))
	s.publishModuleGroupsChanged(name, resolved)
	jsonOK(w, map[string]string{"name": name, "group_id": resolved})
}

func (s *Server) moduleGroupViews() []moduleGroupView {
	counts := make(map[string]int)
	for _, module := range s.dexus.ListModules() {
		counts[s.groups.Resolve(module.Name, s.moduleType(module.Name))]++
	}
	return s.moduleGroupViewsWithCounts(counts)
}

func (s *Server) moduleGroupViewsWithCounts(counts map[string]int) []moduleGroupView {
	groups := s.groups.List()
	views := make([]moduleGroupView, 0, len(groups))
	for _, group := range groups {
		views = append(views, moduleGroupView{Group: group, ModuleCount: counts[group.ID]})
	}
	return views
}

func (s *Server) moduleExists(name string) bool {
	for _, module := range s.dexus.ListModules() {
		if module.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) moduleType(name string) string {
	s.moduleTypesMu.RLock()
	value, ok := s.moduleTypes[name]
	s.moduleTypesMu.RUnlock()
	if ok {
		return value
	}

	value = modulekind.App
	if descriptor, err := installer.ReadInstalledManifest(filepath.Join(s.installedAppsDir(), name)); err == nil && modulekind.Validate(descriptor.Type) == nil {
		value = modulekind.Normalize(descriptor.Type)
	}
	s.setModuleType(name, value)
	return value
}

func (s *Server) setModuleType(name, value string) {
	if modulekind.Validate(value) != nil {
		value = modulekind.App
	}
	s.moduleTypesMu.Lock()
	s.moduleTypes[name] = modulekind.Normalize(value)
	s.moduleTypesMu.Unlock()
}

func (s *Server) forgetModuleType(name string) {
	s.moduleTypesMu.Lock()
	delete(s.moduleTypes, name)
	s.moduleTypesMu.Unlock()
}

func (s *Server) publishModuleGroupsChanged(module, groupID string) {
	if s.bus == nil {
		return
	}
	s.bus.Publish("module_groups_changed", map[string]string{
		"name": module, "group_id": groupID,
	})
}

func (s *Server) removeModulePresentation(name string) {
	s.forgetModuleType(name)
	if s.groups != nil {
		if err := s.groups.RemoveModule(name); err != nil {
			// Uninstall must not be rolled back because a presentation-only
			// assignment could not be cleaned; the stale entry is harmless and
			// will never resolve for an absent module.
			log.Printf("Warning: could not remove module group assignment for %s: %v", name, err)
		}
	}
}
