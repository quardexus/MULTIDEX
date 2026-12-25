// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

const (
	codeToolNotAllowed    = "tool_not_allowed"
	codeDeniedByOwner     = "denied_by_owner"
	codePolicyUnavailable = "policy_unavailable"
	codeToolChanged       = "capability_changed"
)

// toolPermit is a call that the policy let through, as it was decided on.
type toolPermit struct {
	target   ToolTarget
	approved bool
	changed  bool
}

// guard compares the call with its decision in the last moment before it runs.
func (p *toolPermit) guard(commit func(ToolIntent) error) func(ToolIntent) error {
	if p == nil {
		return commit
	}
	return func(intent ToolIntent) error {
		if !p.covers(intent) {
			p.changed = true
			return fmt.Errorf("the call changed after it was decided on")
		}
		return commit(intent)
	}
}

func (p *toolPermit) covers(intent ToolIntent) bool {
	if p.target.App == "" {
		return intent.Capability == p.target.Tool
	}
	var contract struct {
		Tool struct {
			SideEffects string `json:"side_effects"`
			Confirm     bool   `json:"confirm"`
		} `json:"contract"`
	}
	return json.Unmarshal(intent.Contract, &contract) == nil && intent.App == p.target.App && intent.Identity == p.target.Identity && intent.Capability == p.target.Tool &&
		contract.Tool.SideEffects == p.target.SideEffects && contract.Tool.Confirm == p.target.Confirm &&
		(!p.approved || bytes.Equal(intent.Args, p.target.Args))
}

func refusedCall(code, message, hint string) *ToolReceipt {
	message, _ = clipUTF8(message, 1024)
	return &ToolReceipt{Error: &ToolError{Code: code, Message: message, Hint: hint}}
}

func notAllowed(name string) *ToolReceipt {
	return refusedCall(codeToolNotAllowed, fmt.Sprintf("This agent has no permission to call %q. Nothing was executed.", name),
		"Do not repeat the call. Finish what is possible without it, or tell the user which permission is missing.")
}

// permitTool decides a call before anything can happen, and waits here when the
// owner has to agree. Without a policy the permit is nil and nothing changes.
func (s *Service) permitTool(ctx context.Context, conv *conversation, scope CallScope, request ToolRequest) (_ *toolPermit, refusal *ToolReceipt) {
	name := calledName(request)
	unavailable := func(cause any) *ToolReceipt {
		return refusedCall(codePolicyUnavailable, fmt.Sprintf("%q was refused and not executed: %v", name, cause), "")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			refusal = unavailable(recovered)
		}
	}()
	if hostToolEffects[request.Name] == effectFree {
		return nil, nil
	}
	policy, err := s.boundPolicy(conv)
	if err != nil {
		return nil, unavailable(err)
	}
	if policy == nil {
		return nil, nil
	}
	target, known := s.toolTarget(scope, request)
	if !known {
		return nil, refusedCall(codeToolNotAllowed, fmt.Sprintf("%q is not a call that Multidex knows, so this agent has no permission for it. Nothing was executed.", name),
			"Copy the exact application and capability names from apps.list and apps.describe.")
	}
	switch policy.decide(target) {
	case toolAllowed:
		return &toolPermit{target: target}, nil
	case toolRefused:
		return nil, notAllowed(target.name())
	}
	if target.Invalid != nil {
		return nil, target.Invalid // a call that cannot run is not put to the owner
	}
	answer, err := s.awaitApproval(ctx, conv, scope, target)
	if ctx.Err() != nil {
		return nil, refusedCall("cancelled", fmt.Sprintf("%q was still waiting for the owner. Nothing was executed.", target.name()), "")
	}
	if err != nil {
		return nil, unavailable(err)
	}
	if answer.Decision != ApprovalAllow {
		message := fmt.Sprintf("The owner denied the call of %q. Nothing was executed.", target.name())
		if answer.Note != "" {
			message += " The owner's note: " + answer.Note
		}
		return nil, refusedCall(codeDeniedByOwner, message, "Do not repeat the same call. Follow the owner's note if there is one, or finish without this call.")
	}
	// The owner may have forbidden the tool while the call waited.
	if policy, err = s.boundPolicy(conv); err != nil {
		return nil, unavailable(err)
	}
	if policy != nil && policy.denies(target) {
		return nil, notAllowed(target.name())
	}
	return &toolPermit{target: target, approved: true}, nil
}

// toolTarget names what a call would reach; an unknown tool or capability has none.
func (s *Service) toolTarget(scope CallScope, request ToolRequest) (ToolTarget, bool) {
	effect, listed := hostToolEffects[request.Name]
	if !listed {
		return ToolTarget{}, false
	}
	var target ToolTarget
	if engineTool(request.Name) {
		_, _, raw, invalid := engineToolArguments(scope.Mode, request)
		target.Args, target.Invalid = raw, invalid
	} else {
		resolver, ok := s.deps.Tools.(ToolResolver)
		if !ok {
			return ToolTarget{}, false
		}
		if target, ok = resolver.ResolveTool(scope, request); !ok {
			return ToolTarget{}, false
		}
	}
	if effect == effectByModule {
		return target, target.App != "" && target.Tool != ""
	}
	target.App, target.Tool, target.Title = "", request.Name, hostToolSummary(request.Name)
	target.SideEffects = hostToolEffect(request.Name, target.Args)
	return target, true
}

// calledName is the call as its author wrote it, for messages and for counting
// repeated refusals.
func calledName(request ToolRequest) string {
	if hostToolEffects[request.Name] != effectByModule {
		return request.Name
	}
	var args struct {
		App        string `json:"app"`
		Tool       string `json:"tool"`
		Capability string `json:"capability"`
	}
	_ = json.Unmarshal(request.Args, &args)
	if args.Tool == "" {
		args.Tool = args.Capability
	}
	if args.App == "" || args.Tool == "" {
		return request.Name
	}
	name, _ := clipUTF8(args.App+"/"+args.Tool, maxToolPatternBytes)
	return name
}

// refusalKey tells repeated refusals from new ones: a missing permission is about
// the tool, a denial about this exact call. Other failures have no key.
func refusalKey(request ToolRequest, code string) string {
	switch code {
	case codeToolNotAllowed:
		return code + "\n" + calledName(request)
	case codeDeniedByOwner:
		return code + "\n" + normalizedToolRequest(request)
	case codePolicyUnavailable:
		return code
	}
	return ""
}
