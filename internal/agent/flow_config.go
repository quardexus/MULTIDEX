// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/securematerial"
)

const flowConfigSchema = "mdx-agent-flow-config/1"
const maxFlowConfigBytes int64 = 512 << 10

var flowProfileID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var flowConfigLocks sync.Map

type FlowRef struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
}

type FlowProfile struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	Name     string `json:"name"`
	System   string `json:"system"`
	Mode     string `json:"mode"`
	// Deprecated: retained only to verify hashes of saved profiles. Never enforced.
	ToolActionLimit int    `json:"tool_action_limit"`
	SHA256          string `json:"sha256"`
}

type FlowConfig struct {
	Schema   string        `json:"schema"`
	Revision uint64        `json:"revision"`
	Selected string        `json:"selected"`
	Profiles []FlowProfile `json:"profiles"`
	SHA256   string        `json:"sha256"`
}

type FlowProfileEdit struct {
	ID               string `json:"id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Name             string `json:"name"`
	System           string `json:"system"`
	Mode             string `json:"mode"`
	// Deprecated: accepted for older clients, but ignored when applying an edit.
	ToolActionLimit int `json:"tool_action_limit"`
}

type FlowConfigUpdate struct {
	ExpectedRevision uint64            `json:"expected_revision"`
	Selected         string            `json:"selected"`
	Profiles         []FlowProfileEdit `json:"profiles"`
}

// ParseFlowConfigUpdate also rejects duplicate members before a request can
// acquire configuration ownership or mutate the durable source of truth.
func ParseFlowConfigUpdate(raw []byte) (FlowConfigUpdate, error) {
	var request FlowConfigUpdate
	if int64(len(raw)) > maxFlowConfigBytes {
		return request, &Error{Code: "invalid", Detail: "flow configuration update exceeds its byte limit"}
	}
	if err := decodeMemoryJSON(raw, &request); err != nil {
		return request, &Error{Code: "invalid", Detail: err.Error()}
	}
	return request, nil
}

// A session embeds its complete profile. Later config edits are never consulted
// when continuing that session, including after deletion of the profile ID.
type FlowPin struct {
	ConfigRevision uint64      `json:"config_revision"`
	ConfigSHA256   string      `json:"config_sha256"`
	Profile        FlowProfile `json:"profile"`
}

type flowConfigStore struct {
	mu      *sync.Mutex
	root    string
	initial FlowConfig
	write   func(string, []byte, int64) error
}

func profileHash(profile FlowProfile) string {
	profile.SHA256 = ""
	raw, _ := json.Marshal(profile)
	return hashString(string(raw))
}

func flowConfigHash(config FlowConfig) string {
	config.SHA256 = ""
	raw, _ := json.Marshal(config)
	return hashString(string(raw))
}

func validateFlowProfile(profile FlowProfile) error {
	if !flowProfileID.MatchString(profile.ID) || profile.Revision == 0 || !utf8.ValidString(profile.Name) ||
		strings.TrimSpace(profile.Name) == "" || len(profile.Name) > 128 || !utf8.ValidString(profile.System) ||
		strings.TrimSpace(profile.System) == "" || len(profile.System) > 8192 ||
		(profile.Mode != "" && profile.Mode != toolsMode && !isDevelopmentMode(profile.Mode)) ||
		profile.ToolActionLimit < 0 || profile.SHA256 != profileHash(profile) {
		return &Error{Code: "invalid", Detail: "flow profile fields, bounds or hash differ"}
	}
	return nil
}

func validateFlowConfig(config FlowConfig) error {
	if config.Schema != flowConfigSchema || config.Revision == 0 || len(config.Profiles) < 1 || len(config.Profiles) > 32 ||
		!flowProfileID.MatchString(config.Selected) || config.SHA256 != flowConfigHash(config) {
		return &Error{Code: "invalid", Detail: "flow configuration schema, bounds or hash differ"}
	}
	seen, selected := map[string]bool{}, false
	for _, profile := range config.Profiles {
		if err := validateFlowProfile(profile); err != nil {
			return err
		}
		if seen[profile.ID] || profile.Revision > config.Revision {
			return &Error{Code: "invalid", Detail: "flow profile identity or revision is duplicated or invalid"}
		}
		seen[profile.ID] = true
		selected = selected || profile.ID == config.Selected
	}
	if !selected {
		return &Error{Code: "invalid", Detail: "selected flow profile is unavailable"}
	}
	return nil
}

func cloneFlowConfig(config FlowConfig) FlowConfig {
	config.Profiles = append([]FlowProfile(nil), config.Profiles...)
	return config
}

// Construction is inert. The installation already owns its conversation root;
// controllers in that process share this lock just as they do for memory.
func newFlowConfigStore(directory, system, mode string) (*flowConfigStore, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	profile := FlowProfile{ID: "core", Revision: 1, Name: "Multidex", System: system, Mode: mode}
	profile.SHA256 = profileHash(profile)
	initial := FlowConfig{Schema: flowConfigSchema, Revision: 1, Selected: profile.ID, Profiles: []FlowProfile{profile}}
	initial.SHA256 = flowConfigHash(initial)
	if err := validateFlowConfig(initial); err != nil {
		return nil, err
	}
	root := filepath.Join(absolute, "flow-config-v1")
	lock, _ := flowConfigLocks.LoadOrStore(strings.ToLower(root), &sync.Mutex{})
	return &flowConfigStore{mu: lock.(*sync.Mutex), root: root, initial: initial, write: securematerial.AtomicWrite}, nil
}

func (s *flowConfigStore) readLocked() (FlowConfig, bool, error) {
	if err := ensureMemoryDirectory(filepath.Dir(s.root), false); err != nil {
		return FlowConfig{}, false, err
	}
	if _, err := os.Lstat(s.root); os.IsNotExist(err) {
		return FlowConfig{}, false, nil
	}
	if err := ensureMemoryDirectory(s.root, false); err != nil {
		return FlowConfig{}, false, err
	}
	path := filepath.Join(s.root, "config.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return FlowConfig{}, false, nil
	}
	if err != nil {
		return FlowConfig{}, false, err
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) || info.Size() > maxFlowConfigBytes {
		return FlowConfig{}, false, fmt.Errorf("flow configuration is not a bounded regular file")
	}
	raw, err := securematerial.ReadBounded(path, maxFlowConfigBytes)
	if err != nil {
		return FlowConfig{}, false, err
	}
	var config FlowConfig
	if err := decodeMemoryJSON(raw, &config); err != nil {
		return FlowConfig{}, false, err
	}
	if err := validateFlowConfig(config); err != nil {
		return FlowConfig{}, false, err
	}
	return config, true, nil
}

func (s *flowConfigStore) writeLocked(config FlowConfig) error {
	if err := validateFlowConfig(config); err != nil {
		return err
	}
	if err := ensureMemoryDirectory(filepath.Dir(s.root), false); err != nil {
		return err
	}
	if err := ensureMemoryDirectory(s.root, true); err != nil {
		return err
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxFlowConfigBytes {
		return &Error{Code: "invalid", Detail: "flow configuration exceeds its byte limit"}
	}
	path := filepath.Join(s.root, "config.json")
	if err := s.write(path, raw, maxFlowConfigBytes); err != nil {
		actual, found, readErr := s.readLocked()
		if readErr == nil && found {
			readback, _ := json.Marshal(actual)
			if bytes.Equal(raw, readback) {
				return nil
			}
		}
		return err
	}
	return nil
}

// loadLocked gives a built-in profile that nobody has edited the tools of this
// release: it was saved by an earlier one, or while the host had no tools.
// Caller owns the lock.
func (s *flowConfigStore) loadLocked() (FlowConfig, bool, error) {
	config, found, err := s.readLocked()
	if err != nil || !found {
		return config, found, err
	}
	builtin := s.initial.Profiles[0]
	if config.Revision != 1 || len(config.Profiles) != 1 || config.Profiles[0].ID != builtin.ID || config.Profiles[0].Name != builtin.Name ||
		config.Profiles[0].Mode == builtin.Mode || !supportedFlowMode(builtin.Mode, config.Profiles[0].Mode) {
		return config, true, nil
	}
	next := cloneFlowConfig(s.initial)
	next.Revision, next.Profiles[0].Revision = 2, 2
	next.Profiles[0].SHA256 = profileHash(next.Profiles[0])
	next.SHA256 = flowConfigHash(next)
	if err := s.writeLocked(next); err != nil {
		return FlowConfig{}, false, err
	}
	return next, true, nil
}

func (s *flowConfigStore) getLocked() (FlowConfig, error) {
	config, found, err := s.loadLocked()
	if err != nil {
		return FlowConfig{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if found {
		return config, nil
	}
	config = cloneFlowConfig(s.initial)
	if err := s.writeLocked(config); err != nil {
		return FlowConfig{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return config, nil
}

func (s *flowConfigStore) Get() (FlowConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked()
}

func (s *flowConfigStore) Update(request FlowConfigUpdate) (FlowConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, found, err := s.loadLocked()
	if err != nil {
		return FlowConfig{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !found {
		current = cloneFlowConfig(s.initial)
	}
	if request.ExpectedRevision != current.Revision {
		return FlowConfig{}, &Error{Code: "conflict", Detail: "flow configuration revision changed"}
	}
	if len(request.Profiles) < 1 || len(request.Profiles) > 32 || !flowProfileID.MatchString(request.Selected) {
		return FlowConfig{}, &Error{Code: "invalid", Detail: "flow configuration update is outside its bounds"}
	}
	nextRevision := current.Revision + 1
	if nextRevision == 0 {
		return FlowConfig{}, &Error{Code: "exhausted", Detail: "flow configuration revision is exhausted"}
	}
	old := map[string]FlowProfile{}
	for _, profile := range current.Profiles {
		old[profile.ID] = profile
	}
	candidate := FlowConfig{Schema: flowConfigSchema, Revision: nextRevision, Selected: request.Selected, Profiles: []FlowProfile{}}
	for _, edit := range request.Profiles {
		prior, exists := old[edit.ID]
		if exists && edit.ExpectedRevision != prior.Revision || !exists && edit.ExpectedRevision != 0 {
			return FlowConfig{}, &Error{Code: "conflict", Detail: "flow profile revision changed"}
		}
		profile := FlowProfile{ID: edit.ID, Revision: nextRevision, Name: edit.Name, System: edit.System, Mode: edit.Mode}
		comparison := profile
		comparison.Revision, comparison.SHA256 = prior.Revision, prior.SHA256
		// A deprecated budget supplied by an old client is not an edit. Keep
		// unchanged historical profiles byte-for-byte; changed profiles use zero.
		comparison.ToolActionLimit = prior.ToolActionLimit
		if exists && comparison == prior {
			profile = prior
		} else {
			profile.SHA256 = profileHash(profile)
		}
		candidate.Profiles = append(candidate.Profiles, profile)
	}
	sort.Slice(candidate.Profiles, func(i, j int) bool { return candidate.Profiles[i].ID < candidate.Profiles[j].ID })
	candidate.SHA256 = flowConfigHash(candidate)
	if err := validateFlowConfig(candidate); err != nil {
		return FlowConfig{}, err
	}
	unchanged := cloneFlowConfig(candidate)
	unchanged.Revision = current.Revision
	unchanged.SHA256 = flowConfigHash(unchanged)
	if unchanged.SHA256 == current.SHA256 {
		if !found {
			if err := s.writeLocked(current); err != nil {
				return FlowConfig{}, &Error{Code: "storage", Detail: err.Error()}
			}
		}
		return current, nil
	}
	if err := s.writeLocked(candidate); err != nil {
		return FlowConfig{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return candidate, nil
}

func validateFlowPin(pin FlowPin) error {
	if pin.ConfigRevision == 0 || pin.Profile.Revision > pin.ConfigRevision || !memorySHA256.MatchString(pin.ConfigSHA256) {
		return &Error{Code: "invalid", Detail: "pinned flow configuration identity differs"}
	}
	return validateFlowProfile(pin.Profile)
}

func resolveFlowPin(config FlowConfig, requested *FlowRef) (FlowPin, error) {
	if err := validateFlowConfig(config); err != nil {
		return FlowPin{}, err
	}
	id := config.Selected
	if requested != nil {
		id = requested.ID
	}
	for _, profile := range config.Profiles {
		if profile.ID != id {
			continue
		}
		if requested != nil && requested.Revision != profile.Revision {
			return FlowPin{}, &Error{Code: "conflict", Detail: "requested flow profile revision is unavailable"}
		}
		return FlowPin{ConfigRevision: config.Revision, ConfigSHA256: config.SHA256, Profile: profile}, nil
	}
	return FlowPin{}, &Error{Code: "not_found", Detail: "requested flow profile is unavailable"}
}
