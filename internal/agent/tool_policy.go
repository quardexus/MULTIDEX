// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// ToolPolicyList refuses what no list permits; ToolPolicyAll permits it.
	ToolPolicyList = "list"
	ToolPolicyAll  = "all"

	toolPolicySchema    = "mdx-agent-tool-policy/1"
	toolPolicyFile      = "tool-policy.json"
	maxToolPatterns     = 512
	maxToolPatternBytes = 256
	maxPolicyDepth      = 16
)

// ToolPolicy names the tools an application's agent and its subagents may call.
// The host checks every call against it; it is never part of the model's input.
type ToolPolicy struct {
	Revision  uint64    `json:"revision"`
	Mode      string    `json:"mode"`
	Allow     []string  `json:"allow"`
	Ask       []string  `json:"ask"`
	Deny      []string  `json:"deny"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ToolPolicyUpdate struct {
	ExpectedRevision *uint64  `json:"expected_revision"`
	Mode             string   `json:"mode"`
	Allow            []string `json:"allow"`
	Ask              []string `json:"ask"`
	Deny             []string `json:"deny"`
}

type ToolPolicyView struct {
	Policy      *ToolPolicy     `json:"policy"`
	PolicyError string          `json:"policy_error,omitempty"` // saved but unreadable: every call is refused
	Always      []string        `json:"always"`
	Enforceable ToolEnforcement `json:"enforceable"`
	Approvals   []ToolApproval  `json:"approvals"`
}

type toolPolicyRecord struct {
	Schema string `json:"schema"`
	ToolPolicy
}

// ToolTarget is what a call would really reach, resolved by the host.
type ToolTarget struct {
	App         string // empty for a tool of the host
	Tool        string
	Title       string
	SideEffects string
	Confirm     bool
	Consequence string
	Args        json.RawMessage // normalized as the call would carry them
	Identity    uint64          // changes when another module takes the name
	Invalid     *ToolReceipt    // these arguments cannot run
}

// ToolResolver is a tool host that can name the target of a call without
// running it. false means that the target is unknown.
type ToolResolver interface {
	ResolveTool(CallScope, ToolRequest) (ToolTarget, bool)
}

func (t ToolTarget) name() string {
	if t.App == "" {
		return t.Tool
	}
	return t.App + "/" + t.Tool
}

func (t ToolTarget) reads() bool { return t.SideEffects == effectRead && !t.Confirm }

var (
	modulePattern = regexp.MustCompile(`^(\*/\*|[a-z0-9]+(-[a-z0-9]+)*/(\*|[a-z0-9_]+))$`)
	hostPattern   = regexp.MustCompile(`^(\*|[a-z][a-z0-9_]*((\.[a-z0-9_]+)+|(\.[a-z0-9_]+)*\.\*))$`)
)

func validateToolPattern(pattern string) error {
	if len(pattern) > maxToolPatternBytes {
		return fmt.Errorf("a tool pattern exceeds %d bytes", maxToolPatternBytes)
	}
	if hostToolEffects[pattern] == effectByModule {
		return fmt.Errorf("%q is decided by the module it calls; use app/tool, app/* or */*", pattern)
	}
	if !modulePattern.MatchString(pattern) && !hostPattern.MatchString(pattern) {
		return fmt.Errorf("invalid tool pattern %q; use app/tool, app/*, */*, an exact host tool, family.* or *", pattern)
	}
	return nil
}

func validateToolPolicy(policy ToolPolicy) error {
	if policy.Mode != ToolPolicyList && policy.Mode != ToolPolicyAll {
		return fmt.Errorf("mode must be %q or %q", ToolPolicyList, ToolPolicyAll)
	}
	patterns := slices.Concat(policy.Allow, policy.Ask, policy.Deny)
	if len(patterns) > maxToolPatterns {
		return fmt.Errorf("a tool policy holds at most %d patterns", maxToolPatterns)
	}
	for _, pattern := range patterns {
		if err := validateToolPattern(pattern); err != nil {
			return err
		}
	}
	return nil
}

// wildcardCovers never lets a host wildcard reach a module call, nor the reverse.
func wildcardCovers(pattern string, target ToolTarget) bool {
	prefix, wildcard := strings.CutSuffix(pattern, "*")
	switch {
	case !wildcard:
		return false
	case target.App != "":
		return pattern == "*/*" || prefix == target.App+"/"
	}
	return pattern == "*" || strings.HasSuffix(prefix, ".") && strings.HasPrefix(target.Tool, prefix)
}

type toolDecision int

const (
	toolRefused toolDecision = iota
	toolAllowed
	toolAsks
)

func (p *ToolPolicy) denies(target ToolTarget) bool {
	return slices.ContainsFunc(p.Deny, func(pattern string) bool {
		return pattern == target.name() || wildcardCovers(pattern, target)
	})
}

// decide checks deny first, then exact entries before wildcards. A wildcard
// permission covers only calls that read.
func (p *ToolPolicy) decide(target ToolTarget) toolDecision {
	covered := func(patterns []string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool { return wildcardCovers(pattern, target) })
	}
	switch {
	case p.denies(target):
		return toolRefused
	case slices.Contains(p.Ask, target.name()):
		return toolAsks
	case slices.Contains(p.Allow, target.name()), target.reads() && covered(p.Allow):
		return toolAllowed
	case covered(p.Ask):
		return toolAsks
	case p.Mode == ToolPolicyAll:
		return toolAllowed
	}
	return toolRefused
}

// restricts reports a policy that a call made past the host would break. One
// that cannot be read restricts everything.
func restricts(policy *ToolPolicy, err error) bool {
	return err != nil || policy != nil && (policy.Mode != ToolPolicyAll || len(policy.Ask)+len(policy.Deny) > 0)
}

func policyUnavailable(err error) error {
	return &Error{Code: "policy_unavailable", Detail: "the saved tool permissions of this agent cannot be read: " + err.Error()}
}

// toolPolicyLocked reads the policy once. A failed read is not kept: the next
// call tries again. The returned policy is never changed in place.
func (s *Service) toolPolicyLocked(conv *conversation) (*ToolPolicy, error) {
	if conv.toolPolicyLoaded {
		return conv.toolPolicy, nil
	}
	var record toolPolicyRecord
	err := readJSON(filepath.Join(s.store.root, conv.meta.ID, toolPolicyFile), &record)
	if os.IsNotExist(err) {
		conv.toolPolicyLoaded = true
		return nil, nil
	}
	if err == nil && (record.Schema != toolPolicySchema || record.Revision == 0 || record.Revision > 9007199254740991 || record.UpdatedAt.IsZero()) {
		err = fmt.Errorf("invalid record")
	}
	if err == nil {
		err = validateToolPolicy(record.ToolPolicy)
	}
	if err != nil {
		return nil, policyUnavailable(err)
	}
	conv.toolPolicy, conv.toolPolicyLoaded = &record.ToolPolicy, true
	return conv.toolPolicy, nil
}

// policyRoot finds the instance whose policy binds a conversation: subagents
// work under the policy of the agent that started them. path runs up to it.
func (s *Service) policyRoot(conv *conversation) (root *conversation, path []string, err error) {
	path = []string{conv.meta.ID}
	for conv.meta.Internal != nil {
		if len(path) > maxPolicyDepth {
			return nil, nil, policyUnavailable(fmt.Errorf("its chain of subagents is too long"))
		}
		parent, err := s.lookup(conv.meta.Internal.ParentSessionID)
		if err != nil {
			return nil, nil, policyUnavailable(err)
		}
		conv = parent
		path = append(path, conv.meta.ID)
	}
	return conv, path, nil
}

// boundPolicy returns the policy that binds a conversation. Only instances of
// applications have one.
func (s *Service) boundPolicy(conv *conversation) (*ToolPolicy, error) {
	if metaAgentOwner(conv.meta).Kind != "app" {
		return nil, nil
	}
	root, _, err := s.policyRoot(conv)
	if err != nil {
		return nil, err
	}
	root.mu.Lock()
	defer root.mu.Unlock()
	return s.toolPolicyLocked(root)
}

// ToolPolicy shows the policy that binds a conversation and the calls waiting under it.
func (s *Service) ToolPolicy(id string) (ToolPolicyView, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return ToolPolicyView{}, err
	}
	policy, err := s.boundPolicy(conv)
	view := ToolPolicyView{Always: alwaysAllowedTools(), Enforceable: s.toolEnforcement(conv, policy, err), Approvals: s.approvals.under(id)}
	if err != nil {
		view.PolicyError = err.Error()
	}
	if policy != nil {
		shown := *policy
		shown.Allow, shown.Ask, shown.Deny = patternList(policy.Allow), patternList(policy.Ask), patternList(policy.Deny)
		view.Policy = &shown
	}
	return view, nil
}

func patternList(patterns []string) []string { return append([]string{}, patterns...) }

// SetToolPolicy replaces the policy of an application's instance. The caller
// proves that the application's own process asks for it.
func (s *Service) SetToolPolicy(ctx context.Context, id string, update ToolPolicyUpdate) (ToolPolicyView, error) {
	next := ToolPolicy{Mode: update.Mode, Allow: patternList(update.Allow), Ask: patternList(update.Ask), Deny: patternList(update.Deny)}
	if update.ExpectedRevision == nil {
		return ToolPolicyView{}, &Error{Code: "invalid", Detail: "a tool policy requires expected_revision"}
	}
	if err := validateToolPolicy(next); err != nil {
		return ToolPolicyView{}, &Error{Code: "invalid", Detail: err.Error()}
	}
	if err := ctx.Err(); err != nil {
		return ToolPolicyView{}, err
	}
	if err := s.saveToolPolicy(id, next, *update.ExpectedRevision); err != nil {
		return ToolPolicyView{}, err
	}
	return s.ToolPolicy(id)
}

func (s *Service) saveToolPolicy(id string, next ToolPolicy, expected uint64) error {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	conv, err := s.lookup(id)
	if err != nil {
		return err
	}
	if conv.legacy != nil || conv.meta.Internal != nil || metaAgentOwner(conv.meta).Kind != "app" {
		return &Error{Code: "read_only", Detail: "only an application's own agent instance has a tool policy; its subagents work under it"}
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	current, err := s.toolPolicyLocked(conv)
	if err != nil && expected != 0 {
		return err
	}
	// expected_revision 0 also replaces a policy that can no longer be read.
	var revision uint64
	if current != nil {
		revision = current.Revision
		if revision == expected+1 && samePolicy(*current, next) {
			return nil // the reply to this very request was lost
		}
	}
	if revision != expected {
		return &Error{Code: "conflict", Detail: "the tool policy changed in another view"}
	}
	if revision >= 9007199254740991 {
		return &Error{Code: "storage", Detail: "tool policy revision limit reached"}
	}
	next.Revision, next.UpdatedAt = revision+1, time.Now().UTC()
	if err := s.store.commit(filepath.Join(s.store.root, id, toolPolicyFile), toolPolicyRecord{toolPolicySchema, next}); err != nil {
		return &Error{Code: "storage", Detail: err.Error()}
	}
	conv.toolPolicy, conv.toolPolicyLoaded = &next, true
	return nil
}

func samePolicy(a, b ToolPolicy) bool {
	return a.Mode == b.Mode && slices.Equal(a.Allow, b.Allow) && slices.Equal(a.Ask, b.Ask) && slices.Equal(a.Deny, b.Deny)
}
