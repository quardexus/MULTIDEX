// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/inference"
)

// AgentOwner is assigned by the trusted host, never decoded from a model's
// tool arguments. App ID is its installed alias. Ownership scopes conversation
// and memory access; a ToolPolicy can narrow which tools an app's instance uses.
type AgentOwner struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func MainAgentOwner() AgentOwner { return AgentOwner{Kind: "main", ID: "main"} }

func validAgentOwner(owner AgentOwner) bool {
	return owner == MainAgentOwner() || owner.Kind == "app" && editTargetApp.MatchString(owner.ID) && len(owner.ID) <= 128
}

func metaAgentOwner(meta sessionMeta) AgentOwner {
	if meta.Owner != nil {
		return *meta.Owner
	}
	// Sessions predating instances belong to the host, never to an app caller.
	return MainAgentOwner()
}

// InstanceSpec gives a stable startup name and immutable defaults. Reusing the
// same (owner,key) restores its context without sending a message. Changing
// defaults requires a new key; SendRequest can override them for an explicit turn.
type InstanceSpec struct {
	Key      string   `json:"key"`
	Flow     *FlowRef `json:"flow,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Model    string   `json:"model,omitempty"`
	Effort   string   `json:"effort,omitempty"`
}

type InstanceView struct {
	Snapshot
	Replayed bool `json:"replayed,omitempty"`
}

func cloneInstanceSpec(spec *InstanceSpec) *InstanceSpec {
	if spec == nil {
		return nil
	}
	clone := *spec
	if spec.Flow != nil {
		flow := *spec.Flow
		clone.Flow = &flow
	}
	return &clone
}

func validateInstanceSpec(spec InstanceSpec) error {
	if !legacyIDPattern.MatchString(spec.Key) || spec.Provider != strings.TrimSpace(spec.Provider) || spec.Model != strings.TrimSpace(spec.Model) || len(spec.Provider) > 256 || len(spec.Model) > 256 || !utf8.ValidString(spec.Provider) || !utf8.ValidString(spec.Model) || !utf8.ValidString(spec.Effort) || len(spec.Effort) > 32 || spec.Effort != strings.TrimSpace(spec.Effort) {
		return &Error{Code: "invalid", Detail: "instance requires a bounded stable key and provider/model defaults"}
	}
	if spec.Provider == "" {
		if spec.Model != "" || spec.Effort != "" {
			return &Error{Code: "invalid", Detail: "model and effort defaults require a provider"}
		}
		return nil
	}
	_, err := subagents.ResolveMode("", spec.Provider)
	if err != nil {
		return &Error{Code: "invalid", Detail: err.Error()}
	}
	return nil
}

func (s *Service) EnsureInstance(ctx context.Context, owner AgentOwner, spec InstanceSpec) (InstanceView, error) {
	return s.ensureInstance(ctx, owner, spec, true)
}

// EnsureInstanceHeader restores the host's startup identity without opening
// its transcript. Explicit client ensure/Get requests still load the dialog.
func (s *Service) EnsureInstanceHeader(ctx context.Context, owner AgentOwner, spec InstanceSpec) (InstanceView, error) {
	return s.ensureInstance(ctx, owner, spec, false)
}

func isACPProvider(provider string) bool {
	id, ok := strings.CutPrefix(strings.TrimSpace(provider), "cli:")
	return ok && inference.IsKnownACPAgent(id)
}

func (s *Service) ensureInstance(ctx context.Context, owner AgentOwner, spec InstanceSpec, open bool) (InstanceView, error) {
	if !validAgentOwner(owner) {
		return InstanceView{}, &Error{Code: "invalid", Detail: "invalid agent owner"}
	}
	if err := validateInstanceSpec(spec); err != nil {
		return InstanceView{}, err
	}
	if owner.Kind == "app" && isACPProvider(spec.Provider) {
		return InstanceView{}, &Error{Code: "unsupported_provider", Detail: "module-owned agent instances cannot use ACP CLI agents"}
	}
	if spec.Effort != "" {
		// A provider may take seconds to answer: nobody else waits for it.
		s.instances.Lock()
		view, found, err := s.existingInstance(owner, spec, open)
		s.instances.Unlock()
		if found || err != nil {
			return view, err
		}
		if err := s.validateEffort(ctx, spec.Provider, spec.Model, spec.Effort); err != nil {
			return InstanceView{}, err
		}
	}
	s.instances.Lock()
	defer s.instances.Unlock()
	if view, found, err := s.existingInstance(owner, spec, open); found || err != nil {
		return view, err
	}
	snapshot, err := s.createPrepared(ctx, spec.Flow, nil, owner, &spec)
	return InstanceView{Snapshot: snapshot}, err
}

func (s *Service) existingInstance(owner AgentOwner, spec InstanceSpec, open bool) (InstanceView, bool, error) {
	s.mu.RLock()
	var conversations []*conversation
	for _, conv := range s.sessions {
		conversations = append(conversations, conv)
	}
	s.mu.RUnlock()
	for _, conv := range conversations {
		conv.mu.Lock()
		matches := metaAgentOwner(conv.meta) == owner && conv.meta.Instance != nil && conv.meta.Instance.Key == spec.Key
		compatible, id := matches && reflect.DeepEqual(*conv.meta.Instance, spec), conv.meta.ID
		conv.mu.Unlock()
		if !matches {
			continue
		}
		if !compatible {
			return InstanceView{}, true, &Error{Code: "conflict", Detail: "instance key already has different defaults"}
		}
		var snapshot Snapshot
		var err error
		if open {
			snapshot, err = s.Get(id, 0, 20)
		} else {
			snapshot, err = s.instanceHeader(id)
		}
		return InstanceView{Snapshot: snapshot, Replayed: true}, true, err
	}
	return InstanceView{}, false, nil
}

// SessionOwner identifies the immutable data namespace. A child inherits its
// parent's owner without receiving the parent transcript.
func (s *Service) SessionOwner(id string) (AgentOwner, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return AgentOwner{}, err
	}
	// Metadata is immutable after publication. Avoid taking the turn mutex:
	// memory fences also resolve owner while holding that conversation mutex.
	return metaAgentOwner(conv.meta), nil
}

// IsMainAgentSession resolves a host-owned authority claim from immutable
// metadata only. Unlike legacy namespace ownership, missing ownership does not
// grant authority. Internal children keep their owner's data namespace but never
// inherit this claim. lookup neither creates sessions nor loads their history.
func (s *Service) IsMainAgentSession(id string) bool {
	if s == nil {
		return false
	}
	conv, err := s.lookup(id)
	return err == nil && conv.meta.Owner != nil && *conv.meta.Owner == MainAgentOwner() && conv.meta.Internal == nil
}

func (s *Service) AuthorizeSession(owner AgentOwner, id string) error {
	actual, err := s.SessionOwner(id)
	if err != nil || !validAgentOwner(owner) || actual != owner {
		return &Error{Code: "not_found", Detail: "agent instance not found"}
	}
	return nil
}

func (s *Service) ListInstances(owner AgentOwner) ([]InstanceView, error) {
	if !validAgentOwner(owner) {
		return nil, &Error{Code: "invalid", Detail: "invalid agent owner"}
	}
	s.mu.RLock()
	var conversations []*conversation
	for _, conv := range s.sessions {
		conversations = append(conversations, conv)
	}
	s.mu.RUnlock()
	views := []InstanceView{}
	for _, conv := range conversations {
		conv.mu.Lock()
		matches, id := conv.meta.Instance != nil && metaAgentOwner(conv.meta) == owner, conv.meta.ID
		conv.mu.Unlock()
		if matches {
			snapshot, err := s.instanceHeader(id)
			var gone *Error
			if errors.As(err, &gone) && gone.Code == "not_found" {
				continue // deleted a moment ago
			}
			if err != nil {
				return nil, err
			}
			views = append(views, InstanceView{Snapshot: snapshot})
		}
	}
	sort.Slice(views, func(i, j int) bool { return views[i].CreatedAt.Before(views[j].CreatedAt) })
	return views, nil
}

func (s *Service) instanceHeader(id string) (Snapshot, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return Snapshot{}, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	snap := Snapshot{SessionSummary: summaryLocked(conv), Revision: conv.revision,
		DurableRevision: conv.durable, Turns: []Turn{}, Queue: []QueueItem{}, StorageError: conv.storageError}
	snap.Native = cloneNativeImportView(conv.meta.Native, conv.nativeImport)
	if conv.active != nil {
		live := conv.live
		live.ProviderRetry = live.ProviderRetry.Clone()
		snap.Live = &live
		for _, turn := range conv.turns {
			if turn.ID == conv.active.id {
				active := viewTurn(turn)
				projectEffortAdjustments(conv, &active)
				projectQuestionView(conv, &active)
				snap.Active = &active
				break
			}
		}
	}
	return snap, nil
}

func (s *Service) StartInstance(owner AgentOwner, id string, request SendRequest) (TurnReceipt, error) {
	if err := s.AuthorizeSession(owner, id); err != nil {
		return TurnReceipt{}, err
	}
	conv, err := s.lookup(id)
	if err != nil {
		return TurnReceipt{}, err
	}
	conv.mu.Lock()
	spec := cloneInstanceSpec(conv.meta.Instance)
	conv.mu.Unlock()
	if spec != nil {
		if request.Provider == "" {
			request.Provider = spec.Provider
		}
		if request.Provider == spec.Provider {
			if request.Model == "" {
				request.Model = spec.Model
			}
			if request.Effort == "" && request.Model == spec.Model {
				request.Effort = spec.Effort
			}
		}
	}
	if owner.Kind == "app" && isACPProvider(request.Provider) {
		return TurnReceipt{}, &Error{Code: "unsupported_provider", Detail: "module-owned agent instances cannot use ACP CLI agents"}
	}
	return s.Start(id, request)
}
