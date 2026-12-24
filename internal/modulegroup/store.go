// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package modulegroup persists the operator's presentation groups and module
// assignments. Semantic module types stay in package manifests; this store is
// only the local, user-controlled organization layer.
package modulegroup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/modulekind"
)

const maxTitleRunes = 80

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

type Group struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Order  int    `json:"order"`
	System bool   `json:"system"`
}

type state struct {
	Groups      []Group           `json:"groups,omitempty"`
	Assignments map[string]string `json:"assignments,omitempty"`
}

type Store struct {
	mu    sync.RWMutex
	path  string
	state state
}

func systemGroups() []Group {
	return []Group{
		{ID: "apps", Title: "Apps", Order: 100, System: true},
		{ID: "skills", Title: "Skills", Order: 200, System: true},
		{ID: "tools", Title: "Tools", Order: 300, System: true},
	}
}

func Open(path string) (*Store, error) {
	s := &Store{
		path: path,
		state: state{
			Assignments: map[string]string{},
		},
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read module groups: %w", err)
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("parse module groups: %w", err)
	}
	if s.state.Assignments == nil {
		s.state.Assignments = map[string]string{}
	}
	if err := s.normalize(); err != nil {
		return nil, fmt.Errorf("validate module groups: %w", err)
	}
	return s, nil
}

func (s *Store) normalize() error {
	seen := map[string]bool{"apps": true, "tools": true, "skills": true}
	clean := make([]Group, 0, len(s.state.Groups))
	for _, group := range s.state.Groups {
		group.ID = strings.ToLower(strings.TrimSpace(group.ID))
		group.Title = strings.TrimSpace(group.Title)
		group.System = false
		if err := validateGroup(group.ID, group.Title); err != nil {
			return err
		}
		if seen[group.ID] {
			return fmt.Errorf("duplicate or reserved group id %q", group.ID)
		}
		seen[group.ID] = true
		if group.Order <= 0 {
			group.Order = 400 + len(clean)*100
		}
		clean = append(clean, group)
	}
	s.state.Groups = clean
	cleanAssignments := make(map[string]string, len(s.state.Assignments))
	for module, groupID := range s.state.Assignments {
		module = strings.TrimSpace(module)
		groupID = strings.ToLower(strings.TrimSpace(groupID))
		if module == "" || !seen[groupID] {
			continue
		}
		cleanAssignments[module] = groupID
	}
	s.state.Assignments = cleanAssignments
	return nil
}

func validateGroup(id, title string) error {
	if !idRE.MatchString(id) {
		return fmt.Errorf("group id %q must be lowercase alphanumeric with dashes (max 40 characters)", id)
	}
	if title == "" {
		return fmt.Errorf("group title is required")
	}
	if len([]rune(title)) > maxTitleRunes {
		return fmt.Errorf("group title exceeds %d characters", maxTitleRunes)
	}
	return nil
}

func (s *Store) List() []Group {
	s.mu.RLock()
	defer s.mu.RUnlock()
	groups := append(systemGroups(), s.state.Groups...)
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Order != groups[j].Order {
			return groups[i].Order < groups[j].Order
		}
		return groups[i].ID < groups[j].ID
	})
	return groups
}

func (s *Store) Get(id string) (Group, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id = strings.ToLower(strings.TrimSpace(id))
	for _, group := range systemGroups() {
		if group.ID == id {
			return group, true
		}
	}
	for _, group := range s.state.Groups {
		if group.ID == id {
			return group, true
		}
	}
	return Group{}, false
}

func (s *Store) Create(group Group) (Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group.ID = strings.ToLower(strings.TrimSpace(group.ID))
	group.Title = strings.TrimSpace(group.Title)
	group.System = false
	if err := validateGroup(group.ID, group.Title); err != nil {
		return Group{}, err
	}
	if s.hasGroupLocked(group.ID) {
		return Group{}, fmt.Errorf("group %q already exists", group.ID)
	}
	if group.Order <= 0 {
		group.Order = s.nextOrderLocked()
	}
	s.state.Groups = append(s.state.Groups, group)
	if err := s.saveLocked(); err != nil {
		s.state.Groups = s.state.Groups[:len(s.state.Groups)-1]
		return Group{}, err
	}
	return group, nil
}

func (s *Store) Update(id, title string, order *int) (Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.ToLower(strings.TrimSpace(id))
	if isSystem(id) {
		return Group{}, fmt.Errorf("system group %q cannot be changed", id)
	}
	for i := range s.state.Groups {
		if s.state.Groups[i].ID != id {
			continue
		}
		next := s.state.Groups[i]
		if strings.TrimSpace(title) != "" {
			next.Title = strings.TrimSpace(title)
		}
		if order != nil {
			if *order <= 0 {
				return Group{}, fmt.Errorf("group order must be positive")
			}
			next.Order = *order
		}
		if err := validateGroup(next.ID, next.Title); err != nil {
			return Group{}, err
		}
		previous := s.state.Groups[i]
		s.state.Groups[i] = next
		if err := s.saveLocked(); err != nil {
			s.state.Groups[i] = previous
			return Group{}, err
		}
		return next, nil
	}
	return Group{}, fmt.Errorf("group %q not found", id)
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.ToLower(strings.TrimSpace(id))
	if isSystem(id) {
		return fmt.Errorf("system group %q cannot be deleted", id)
	}
	index := -1
	for i, group := range s.state.Groups {
		if group.ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("group %q not found", id)
	}
	previousGroups := append([]Group(nil), s.state.Groups...)
	previousAssignments := cloneAssignments(s.state.Assignments)
	s.state.Groups = append(s.state.Groups[:index], s.state.Groups[index+1:]...)
	for module, assigned := range s.state.Assignments {
		if assigned == id {
			delete(s.state.Assignments, module)
		}
	}
	if err := s.saveLocked(); err != nil {
		s.state.Groups = previousGroups
		s.state.Assignments = previousAssignments
		return err
	}
	return nil
}

// Assign stores a presentation override. An empty group id clears the
// override, returning the module to the system group implied by its type.
func (s *Store) Assign(module, groupID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	module = strings.TrimSpace(module)
	groupID = strings.ToLower(strings.TrimSpace(groupID))
	if module == "" {
		return fmt.Errorf("module name is required")
	}
	previous, existed := s.state.Assignments[module]
	if groupID == "" {
		delete(s.state.Assignments, module)
	} else {
		if !s.hasGroupLocked(groupID) {
			return fmt.Errorf("group %q not found", groupID)
		}
		s.state.Assignments[module] = groupID
	}
	if err := s.saveLocked(); err != nil {
		if existed {
			s.state.Assignments[module] = previous
		} else {
			delete(s.state.Assignments, module)
		}
		return err
	}
	return nil
}

func (s *Store) RemoveModule(module string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Assignments[module]; !ok {
		return nil
	}
	previous := s.state.Assignments[module]
	delete(s.state.Assignments, module)
	if err := s.saveLocked(); err != nil {
		s.state.Assignments[module] = previous
		return err
	}
	return nil
}

func (s *Store) Resolve(module, moduleType string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if groupID := s.state.Assignments[module]; groupID != "" && s.hasGroupLocked(groupID) {
		return groupID
	}
	return modulekind.DefaultGroup(moduleType)
}

func (s *Store) hasGroupLocked(id string) bool {
	if isSystem(id) {
		return true
	}
	for _, group := range s.state.Groups {
		if group.ID == id {
			return true
		}
	}
	return false
}

func (s *Store) nextOrderLocked() int {
	next := 400
	for _, group := range s.state.Groups {
		if group.Order >= next {
			next = group.Order + 100
		}
	}
	return next
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := writeSynced(tmp, raw); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// writeSynced leaves the whole content on the disk before the rename.
func writeSynced(path string, raw []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(raw)
	return errors.Join(err, file.Sync(), file.Close())
}

func isSystem(id string) bool {
	return id == "apps" || id == "tools" || id == "skills"
}

func cloneAssignments(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}
