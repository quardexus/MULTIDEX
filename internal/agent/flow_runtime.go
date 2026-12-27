// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "sync"

func cloneFlowPin(pin *FlowPin) *FlowPin {
	if pin == nil {
		return nil
	}
	copy := *pin
	return &copy
}

func equalFlowPins(left, right *FlowPin) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// flowRoots memoizes rendered roots: every saved conversation's system is
// rendered from its pin when its metadata is read, and pins share few profiles.
var flowRoots struct {
	sync.Mutex
	rendered map[[2]string]string
}

const flowRootCacheEntries = 64

// flowProfileSystem is the system text a conversation pinned to this profile
// runs under: the profile's own base text and mode, with Multidex's root as
// this build renders it (no action budget).
func flowProfileSystem(profile FlowProfile) string {
	if profile.Mode == "" {
		return profile.System
	}
	key := [2]string{profile.Mode, profile.System}
	flowRoots.Lock()
	root, ok := flowRoots.rendered[key]
	flowRoots.Unlock()
	if ok {
		return root
	}
	root = toolsSystemForMode(profile.System, profile.Mode)
	flowRoots.Lock()
	if flowRoots.rendered == nil || len(flowRoots.rendered) >= flowRootCacheEntries {
		flowRoots.rendered = make(map[[2]string]string, flowRootCacheEntries)
	}
	flowRoots.rendered[key] = root
	flowRoots.Unlock()
	return root
}

// withCurrentRoot replaces the system text saved with a flow-pinned
// conversation by its current rendering. The pin keeps the user's
// profile, its base text and mode, as they are; only Multidex's root comes
// from this build. The saved text is history: it is neither validated nor
// sent to a model. A conversation without a pin has nothing to render from
// and keeps its saved text.
func withCurrentRoot(meta *sessionMeta) {
	if meta.Flow != nil && meta.Mode == meta.Flow.Profile.Mode && validateFlowPin(*meta.Flow) == nil {
		meta.System = flowProfileSystem(meta.Flow.Profile)
	}
}

func supportedFlowMode(host, selected string) bool {
	if selected == "" {
		return true
	}
	// The supported modes form cumulative tool surfaces, not arbitrary strings.
	modes := []string{toolsMode, buildToolsMode, historyToolsMode, workerToolsMode, contextToolsMode, memoryToolsMode, memoryAutoToolsMode}
	hostIndex, selectedIndex := -1, -1
	for i, mode := range modes {
		if host == mode {
			hostIndex = i
		}
		if selected == mode {
			selectedIndex = i
		}
	}
	return selectedIndex >= 0 && hostIndex >= selectedIndex
}

func (s *Service) resolveNewSessionFlow(requested *FlowRef) (string, string, *FlowPin, error) {
	if s.flow == nil {
		if requested != nil {
			return "", "", nil, &Error{Code: "invalid", Detail: "flow configuration is unavailable"}
		}
		return s.deps.System, s.deps.ToolMode, nil, nil
	}
	config, err := s.flow.Get()
	if err != nil {
		return "", "", nil, err
	}
	pin, err := resolveFlowPin(config, requested)
	if err != nil {
		return "", "", nil, err
	}
	if s.deps.ToolMode == "" && pin.Profile.Mode != "" {
		return s.deps.System, "", nil, nil // the host has no tools now: a plain conversation
	}
	if !supportedFlowMode(s.deps.ToolMode, pin.Profile.Mode) {
		return "", "", nil, &Error{Code: "invalid", Detail: "flow profile requires an unavailable tool surface"}
	}
	return flowProfileSystem(pin.Profile), pin.Profile.Mode, &pin, nil
}

func (s *Service) FlowConfig() (FlowConfig, error) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return FlowConfig{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if s.flow == nil {
		return FlowConfig{}, &Error{Code: "invalid", Detail: "flow configuration is unavailable"}
	}
	return s.flow.Get()
}

func (s *Service) UpdateFlowConfig(request FlowConfigUpdate) (FlowConfig, error) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return FlowConfig{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if s.flow == nil {
		return FlowConfig{}, &Error{Code: "invalid", Detail: "flow configuration is unavailable"}
	}
	for _, profile := range request.Profiles {
		if !supportedFlowMode(s.deps.ToolMode, profile.Mode) {
			return FlowConfig{}, &Error{Code: "invalid", Detail: "flow profile requires an unavailable tool surface"}
		}
	}
	return s.flow.Update(request)
}
