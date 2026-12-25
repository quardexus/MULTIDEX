// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/consoleui"
	"github.com/quardexus/multidex/internal/inference"
)

func (workspace *consoleWorkspace) PreviewModuleVersionPrune(ctx context.Context, name string) (consoleui.ModulePrunePreview, error) {
	var preview consoleui.ModulePrunePreview
	err := invokeConsoleRead(ctx, "/api/v1/modules/"+name+"/versions/prune",
		func(r *http.Request) { r.SetPathValue("name", name) },
		workspace.server.handleModuleVersionPrunePreview,
		&preview,
	)
	return preview, err
}

func (workspace *consoleWorkspace) PruneModuleVersions(ctx context.Context, name string, confirmed []consoleui.ModuleVersionRef) (int, error) {
	if len(confirmed) == 0 {
		return 0, nil
	}
	if err := invokeConsoleHandler(ctx, http.MethodPost, "/api/v1/modules/"+name+"/versions/prune",
		map[string]interface{}{"versions": confirmed},
		func(r *http.Request) { r.SetPathValue("name", name) },
		workspace.server.handleModuleVersionPrune,
	); err != nil {
		return 0, err
	}
	return len(confirmed), nil
}

func (workspace *consoleWorkspace) MCPSettings(_ context.Context) (consoleui.MCPSettingsSnapshot, error) {
	s := workspace.server
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	perms := s.cfg.MCPPermissions()
	return consoleui.MCPSettingsSnapshot{
		MCPPort:     s.cfg.MCPPort,
		DebugPort:   s.cfg.DebugPort,
		Read:        perms.Read,
		Development: perms.Development,
		AppAPI:      perms.AppAPI,
		AppUI:       perms.AppUI,
		Install:     perms.Install,
		MainAgent:   perms.MainAgent,
		HostControl: perms.HostControl,
		Maintenance: perms.Maintenance,
	}, nil
}

func (workspace *consoleWorkspace) SaveMCPSettings(ctx context.Context, patch consoleui.MCPSettingsPatch) error {
	body := map[string]interface{}{}
	if patch.MCPPort != nil {
		body["mcp_port"] = *patch.MCPPort
	}
	if patch.DebugPort != nil {
		body["debug_port"] = *patch.DebugPort
	}
	perms := map[string]interface{}{}
	if patch.Read != nil {
		perms["read"] = *patch.Read
	}
	if patch.Development != nil {
		perms["development"] = *patch.Development
	}
	if patch.AppAPI != nil {
		perms["app_api"] = *patch.AppAPI
	}
	if patch.AppUI != nil {
		perms["app_ui"] = *patch.AppUI
	}
	if patch.Install != nil {
		perms["install"] = *patch.Install
	}
	if patch.MainAgent != nil {
		perms["main_agent"] = *patch.MainAgent
	}
	if patch.HostControl != nil {
		perms["host_control"] = *patch.HostControl
	}
	if patch.Maintenance != nil {
		perms["maintenance"] = *patch.Maintenance
	}
	if len(perms) > 0 {
		body["mcp_permissions"] = perms
	}
	return invokeConsoleHandler(ctx, http.MethodPut, "/api/v1/settings", body, nil, workspace.server.handlePutSettings)
}

func consoleProviderOption(p consoleui.Provider, hidden []string) consoleui.AgentProviderOption {
	option := consoleui.AgentProviderOption{ID: p.ID, Name: p.Name, Surface: p.Surface, Online: true, Hidden: slices.Contains(hidden, p.ID)}
	if p.Model != "" {
		option.Models = []string{p.Model}
	}
	return option
}

func (workspace *consoleWorkspace) AgentCatalog(ctx context.Context) (consoleui.AgentCatalogSnapshot, error) {
	s := workspace.server
	snap, err := workspace.Snapshot(ctx)
	if err != nil {
		return consoleui.AgentCatalogSnapshot{}, err
	}
	out := consoleui.AgentCatalogSnapshot{}
	hidden := s.providers.Store().Load().HiddenProviders
	for _, p := range snap.Providers {
		if !p.Available {
			continue
		}
		opt := consoleProviderOption(p, hidden)
		if desc, descErr := s.providers.DescribeModelsPreview(ctx, p.ID, p.Model); descErr == nil {
			for _, m := range desc.Models {
				if m != "" {
					opt.Models = appendUniqueString(opt.Models, m)
				}
			}
			for _, md := range desc.ModelDetails {
				if md.ID != "" {
					opt.Models = appendUniqueString(opt.Models, md.ID)
				}
				for _, e := range md.SupportedEfforts {
					if e.ID != "" {
						opt.Efforts = appendUniqueString(opt.Efforts, e.ID)
					}
				}
			}
			for _, e := range desc.Effort.Options {
				if e.ID != "" {
					opt.Efforts = appendUniqueString(opt.Efforts, e.ID)
				}
			}
		}
		opt.DefaultModel = inference.PickChatModel(opt.Models)
		out.Providers = append(out.Providers, opt)
	}
	if s.conversations != nil {
		if mem, memErr := s.conversations.MemoryStatus(ctx, ""); memErr == nil {
			out.SmartMemory = mem.Enabled
		}
	}
	if s.appBus != nil {
		out.PendingPlans = consoleApprovals(s.appBus.PendingPlans())
	}
	return out, nil
}

// consoleApprovals lists what still waits for an answer, the oldest first.
func consoleApprovals(plans []appbus.Plan) []consoleui.BusApprovalItem {
	slices.SortFunc(plans, func(a, b appbus.Plan) int { return a.ExpiresAt.Compare(b.ExpiresAt) })
	var waiting []consoleui.BusApprovalItem
	for _, plan := range plans {
		if plan.State != "issued" {
			continue
		}
		args, _ := json.MarshalIndent(plan.Args, "", "  ")
		waiting = append(waiting, consoleui.BusApprovalItem{
			ID: plan.PlanID, Summary: cmp.Or(plan.Title, plan.App+"."+plan.Tool), App: plan.App, Tool: plan.Tool,
			Caller: plan.Principal, Consequence: plan.Consequence, Args: string(args),
		})
	}
	return waiting
}

func (workspace *consoleWorkspace) ListConversations(_ context.Context) ([]consoleui.AgentConversationSummary, error) {
	if workspace.server.conversations == nil {
		return nil, fmt.Errorf("conversations service unavailable")
	}
	page, err := workspace.server.conversations.ListOwnerPage(agent.MainAgentOwner(), 50, "")
	if err != nil {
		return nil, err
	}
	out := make([]consoleui.AgentConversationSummary, 0, len(page.Sessions))
	for _, s := range page.Sessions {
		out = append(out, consoleui.AgentConversationSummary{
			ID:       s.ID,
			Title:    s.Title,
			Provider: s.Provider,
			Model:    s.Model,
			Effort:   s.Effort,
			State:    s.State,
		})
	}
	return out, nil
}

func (workspace *consoleWorkspace) GetConversation(_ context.Context, id string) (consoleui.AgentConversationDetail, error) {
	if workspace.server.conversations == nil {
		return consoleui.AgentConversationDetail{}, fmt.Errorf("conversations service unavailable")
	}
	snap, err := workspace.server.conversations.Get(id, 0, 40)
	if err != nil {
		return consoleui.AgentConversationDetail{}, err
	}
	return mapConversationDetail(snap), nil
}

func (workspace *consoleWorkspace) CreateConversation(ctx context.Context, _ string) (consoleui.AgentConversationDetail, error) {
	if workspace.server.conversations == nil {
		return consoleui.AgentConversationDetail{}, fmt.Errorf("conversations service unavailable")
	}
	snap, err := workspace.server.conversations.CreatePrepared(ctx, nil, nil)
	if err != nil {
		return consoleui.AgentConversationDetail{}, err
	}
	return mapConversationDetail(snap), nil
}

func (workspace *consoleWorkspace) DeleteConversation(ctx context.Context, id string) error {
	return invokeConsoleHandler(ctx, http.MethodDelete, "/api/v1/conversations/"+id, nil,
		func(r *http.Request) { r.SetPathValue("id", id) },
		workspace.server.handleConversationDelete,
	)
}

func (workspace *consoleWorkspace) StartAgentTurn(ctx context.Context, req consoleui.AgentTurnRequest, onEvent func(consoleui.AgentStreamEvent)) error {
	if workspace.server.conversations == nil {
		return fmt.Errorf("conversations service unavailable")
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	requestID := "cli-" + hex.EncodeToString(rb[:])
	receipt, err := workspace.server.conversations.Start(req.ConversationID, agent.SendRequest{
		RequestID: requestID,
		Text:      req.Text,
		Provider:  req.Provider,
		Model:     req.Model,
		Effort:    req.Effort,
		AgentMode: req.Mode,
	})
	if err != nil {
		return err
	}
	// The first event tells the console that the turn was accepted.
	if onEvent != nil {
		onEvent(consoleui.AgentStreamEvent{})
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		snap, getErr := workspace.server.conversations.Get(receipt.SessionID, 0, 40)
		if getErr != nil {
			return getErr
		}
		done := snap.Active == nil
		if onEvent != nil {
			onEvent(consoleui.AgentStreamEvent{Conversation: mapConversationDetail(snap), Done: done})
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (workspace *consoleWorkspace) StopAgentTurn(_ context.Context, conversationID string) error {
	if workspace.server.conversations == nil {
		return fmt.Errorf("conversations service unavailable")
	}
	snap, err := workspace.server.conversations.Get(conversationID, 0, 5)
	if err != nil {
		return err
	}
	if snap.Active == nil {
		return nil
	}
	_, err = workspace.server.conversations.Stop(conversationID, snap.Active.ID)
	return err
}

func (workspace *consoleWorkspace) AnswerAgentQuestion(_ context.Context, req consoleui.AgentQuestionAnswer) error {
	if workspace.server.conversations == nil {
		return fmt.Errorf("conversations service unavailable")
	}
	answers := make(map[string]inference.QuestionAnswer, len(req.Answers))
	for k, vals := range req.Answers {
		answers[k] = inference.QuestionAnswer{Answers: vals}
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	_, err := workspace.server.conversations.AnswerQuestion(req.ConversationID, req.QuestionID, agent.QuestionResponse{
		RequestID: "cli-ans-" + hex.EncodeToString(rb[:]),
		Answers:   answers,
	})
	return err
}

func (workspace *consoleWorkspace) SetSmartMemory(ctx context.Context, enabled bool) error {
	if workspace.server.conversations == nil {
		return fmt.Errorf("conversations service unavailable")
	}
	_, err := workspace.server.conversations.SetMemoryEnabled(ctx, "", enabled)
	return err
}

func (workspace *consoleWorkspace) DecideBusApproval(_ context.Context, id string, allow bool) error {
	if workspace.server.appBus == nil {
		return fmt.Errorf("app bus unavailable")
	}
	return workspace.server.appBus.DecidePlan(id, allow)
}

func mapConversationDetail(snap agent.Snapshot) consoleui.AgentConversationDetail {
	detail := consoleui.AgentConversationDetail{
		ID:       snap.ID,
		Title:    snap.Title,
		Provider: snap.Provider,
		Model:    snap.Model,
		Effort:   snap.Effort,
		Mode:     snap.Mode,
		State:    snap.State,
	}
	if snap.Active != nil {
		detail.ActiveTurnID = snap.Active.ID
	}
	for _, t := range snap.Turns {
		tv := consoleui.AgentTurnView{
			ID:       t.ID,
			State:    t.State,
			UserText: t.Text,
			Output:   t.Output,
			Error:    t.Error,
			Provider: t.Provider,
			Model:    t.Model,
			Effort:   t.Effort,
		}
		if tv.Output == "" && t.Draft != "" {
			tv.Output = t.Draft
		}
		if snap.Active != nil && snap.Active.ID == t.ID && snap.Live != nil {
			tv.Reasoning = snap.Live.Reasoning
		}
		for _, step := range t.Steps {
			name := step.ID
			if step.Request != nil && step.Request.Name != "" {
				name = step.Request.Name
			}
			detailText := strings.TrimSpace(step.ResultPreview)
			if detailText == "" {
				detailText = strings.TrimSpace(step.Commentary)
			}
			tv.Steps = append(tv.Steps, consoleui.AgentToolStep{
				Name:   name,
				Status: step.State,
				Detail: detailText,
			})
		}
		detail.Turns = append(detail.Turns, tv)
	}
	if snap.Plan != nil {
		for _, item := range snap.Plan.Steps {
			detail.Plan = append(detail.Plan, consoleui.AgentPlanStep{
				Text:   item.Step,
				Status: item.Status,
			})
		}
	}
	for _, q := range snap.Questions {
		if q.State != "pending" && !q.Answerable {
			continue
		}
		pq := consoleui.AgentPendingQuestion{
			QuestionID:     q.QuestionID,
			ConversationID: q.SessionID,
		}
		for _, prompt := range q.Questions {
			item := consoleui.AgentQuestionItem{
				ID:          prompt.ID,
				Header:      prompt.Header,
				Question:    prompt.Question,
				MultiSelect: prompt.Multiple,
			}
			for _, opt := range prompt.Options {
				item.Options = append(item.Options, consoleui.AgentQuestionOpt{
					Label:       opt.Label,
					Description: opt.Description,
				})
			}
			pq.Questions = append(pq.Questions, item)
		}
		detail.Questions = append(detail.Questions, pq)
	}
	return detail
}

func appendUniqueString(list []string, item string) []string {
	for _, existing := range list {
		if existing == item {
			return list
		}
	}
	return append(list, item)
}

var _ consoleui.VersionPruneWorkspace = (*consoleWorkspace)(nil)
var _ consoleui.PlatformMCPWorkspace = (*consoleWorkspace)(nil)
var _ consoleui.AgentWorkspace = (*consoleWorkspace)(nil)
