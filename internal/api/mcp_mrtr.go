// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const mcpChoiceTTL = 30 * time.Minute

type mcpPlanOption struct {
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	ProviderID      string          `json:"provider_id,omitempty"`
	ProviderName    string          `json:"provider_name,omitempty"`
	Variant         string          `json:"variant,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	Recommended     bool            `json:"recommended,omitempty"`
	Ready           *bool           `json:"ready,omitempty"`
	Environment     string          `json:"environment,omitempty"`
	EnvironmentID   string          `json:"environment_id,omitempty"`
	Environments    []mcpPlanOption `json:"environments,omitempty"`
	Targets         []string        `json:"targets,omitempty"`
	SuggestedTarget string          `json:"suggested_target,omitempty"`
	Portable        bool            `json:"portable,omitempty"`
	UsageCount      uint64          `json:"usage_count,omitempty"`
	AppsCount       int             `json:"apps_count,omitempty"`
	Backend         *bool           `json:"backend,omitempty"`
}
type mcpPlanChoice struct {
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Required  bool            `json:"required"`
	Multiple  bool            `json:"multiple,omitempty"`
	Suggested string          `json:"suggested,omitempty"`
	Options   []mcpPlanOption `json:"options"`
}
type mcpPlanRecommendation struct {
	Mode      string `json:"mode"`
	PrimaryID string `json:"primary_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}
type mcpPlanSpec struct {
	Project         string   `json:"project,omitempty"`
	Backend         bool     `json:"backend,omitempty"`
	ProfileID       string   `json:"profile_id,omitempty"`
	EnvironmentID   string   `json:"environment_id,omitempty"`
	Targets         []string `json:"targets,omitempty"`
	PreserveTargets []string `json:"preserve_targets,omitempty"`
	Interfaces      []string `json:"interfaces,omitempty"`
}
type mcpPlanInput struct {
	State               string                 `json:"state"`
	PlanRef             string                 `json:"plan_ref"`
	Revision            int                    `json:"revision"`
	Spec                mcpPlanSpec            `json:"spec,omitempty"`
	Choices             []mcpPlanChoice        `json:"choices"`
	Recommendation      *mcpPlanRecommendation `json:"recommendation,omitempty"`
	PrimaryOption       *mcpPlanOption         `json:"primary_option,omitempty"`
	AlternativeProfiles []mcpPlanOption        `json:"alternative_profiles,omitempty"`
}
type mcpChoiceContinuation struct {
	Format            string            `json:"format"`
	Owner             string            `json:"owner"`
	Fingerprint       string            `json:"fingerprint"`
	Token             string            `json:"token"`
	Expires           time.Time         `json:"expires"`
	Phase             string            `json:"phase"`
	Plan              mcpPlanInput      `json:"plan"`
	OperationID       string            `json:"operation_id"`
	VariantProviderID string            `json:"variant_provider_id,omitempty"`
	NextProviderID    string            `json:"next_provider_id,omitempty"`
	AnswerFingerprint string            `json:"answer_fingerprint,omitempty"`
	ConfigureAnswers  map[string]string `json:"configure_answers,omitempty"`
	Interfaces        string            `json:"interfaces,omitempty"` // answered with the stack, sent with its variant
	Declined          bool              `json:"declined,omitempty"`
}

func mcpSDKReceipt(receipt agent.ToolReceipt) (*mcp.CallToolResult, error) {
	raw, err := json.Marshal(mcpReceiptResult(receipt))
	if err != nil {
		return nil, err
	}
	var result mcp.CallToolResult
	err = json.Unmarshal(raw, &result)
	return &result, err
}

// Ordinary requests and every MRTR continuation still use the same native
// action journal. The transport ID changes each round; a deterministic phase
// request ID provides the at-most-once configure effect across retries.
func (s *Server) mcpModernToolCall(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	request, ok := ctx.Value(mcpModernRequestKey{}).(mcpRequest)
	if !ok {
		return nil, &jsonrpc.Error{Code: -32603, Message: "Request context unavailable"}
	}
	var rawParams map[string]json.RawMessage
	if json.Unmarshal(request.Params, &rawParams) != nil {
		return nil, &jsonrpc.Error{Code: -32602, Message: "Invalid tools/call params"}
	}
	delete(rawParams, "requestState")
	delete(rawParams, "inputResponses")
	request.Params, _ = json.Marshal(rawParams)
	var call struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
		Meta      map[string]interface{} `json:"_meta"`
	}
	decoder := json.NewDecoder(bytes.NewReader(request.Params))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if decoder.Decode(&call) != nil {
		return nil, &jsonrpc.Error{Code: -32602, Message: "Invalid tools/call params"}
	}
	if call.Arguments == nil {
		call.Arguments = map[string]interface{}{}
	}
	session, denied := s.mcpCallWorkspace(&mcpSession{ID: randomSessionID(), Modern: true}, call.Name, call.Arguments, call.Meta)
	if denied != nil {
		return mcpSDKReceipt(agent.ToolReceipt{Error: denied})
	}
	// Authority and client capabilities do not belong to operation identity.
	identity := map[string]interface{}{"name": call.Name, "arguments": call.Arguments, "dedup_key": call.Meta["mdx/dedup_key"], "plan_id": call.Meta["mdx/plan_id"]}
	canonical, _ := json.Marshal(identity)
	digest := sha256.Sum256(canonical)
	fingerprint := hex.EncodeToString(digest[:])
	if req.Params.RequestState != "" {
		return s.mcpResumePlanChoice(ctx, session, fingerprint, req.Params.RequestState, req.Params.InputResponses)
	}
	if req.Params.InputResponses != nil {
		return mcpSDKReceipt(agentToolFailure("invalid_request_state", "inputResponses require an issued requestState"))
	}
	result, rpcErr := s.dispatchMCP(ctx, session, request)
	if rpcErr != nil {
		data, _ := json.Marshal(rpcErr.Data)
		return nil, &jsonrpc.Error{Code: int64(rpcErr.Code), Message: rpcErr.Message, Data: data}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	var typed mcp.CallToolResult
	if err = json.Unmarshal(raw, &typed); err != nil {
		return nil, err
	}
	var receipt agent.ToolReceipt
	structured, _ := json.Marshal(typed.StructuredContent)
	_ = json.Unmarshal(structured, &receipt)
	native, _ := call.Arguments["tool"].(string)
	requestID, _ := call.Arguments["request_id"].(string)
	switch call.Name {
	case "projects__plan":
		native = "projects.plan"
		requestID, _ = call.Meta["mdx/dedup_key"].(string)
	case "projects__configure":
		native = "projects.configure"
		requestID, _ = call.Meta["mdx/dedup_key"].(string)
	case "projects__status":
		native = "projects.status"
	}
	if (native == "projects.plan" || native == "projects.configure") && requestID != "" && mcpReceiptPending(receipt) {
		receipt = s.mcpDevelopmentWait(ctx, session, requestID, 250*time.Millisecond)
		typedResult, err := mcpSDKReceipt(receipt)
		if err != nil {
			return nil, err
		}
		typed = *typedResult
	}
	if call.Name == "development__status" || call.Name == "development__wait" {
		key, keyErr := mcpDevelopmentRequestKey(session.Workspace, requestID)
		if runtime, runtimeErr := s.getMCPDevelopmentRuntime(); keyErr == nil && runtimeErr == nil {
			runtime.mu.Lock()
			record, loadErr := runtime.load(key, session.Workspace, requestID)
			runtime.mu.Unlock()
			if loadErr == nil {
				native = record.Name
			}
		}
	}
	var plan mcpPlanInput
	if !receipt.OK || (native != "projects.plan" && native != "projects.configure" && native != "projects.status") || json.Unmarshal(receipt.Result, &plan) != nil || plan.State != "input_required" || plan.PlanRef == "" || len(plan.Choices) == 0 {
		return &typed, nil
	}
	capabilities := req.ClientCapabilities()
	if capabilities == nil || capabilities.Elicitation == nil || capabilities.Elicitation.Form == nil {
		return &typed, nil
	}
	// No ready environment is a real, actionable plan state, not a malformed
	// form. Return the ordinary receipt so the client can prepare/attach one.
	for _, choice := range plan.Choices {
		if len(choice.Options) == 0 {
			return &typed, nil
		}
	}
	return s.mcpRequestPlanChoice(session, fingerprint, plan)
}

func mcpReceiptPending(receipt agent.ToolReceipt) bool {
	var result struct {
		State string `json:"state"`
	}
	return receipt.OK && json.Unmarshal(receipt.Result, &result) == nil && result.State == "pending"
}

func mcpNativeTargets(targets []string) []string {
	out := make([]string, 0, len(targets))
	for _, id := range targets {
		if id != "" && !strings.HasPrefix(id, "docker-") {
			out = append(out, id)
		}
	}
	return out
}

func mcpDockerTargets(targets []string) []string {
	out := make([]string, 0, len(targets))
	for _, id := range targets {
		if strings.HasPrefix(id, "docker-") {
			out = append(out, id)
		}
	}
	return out
}

func mcpIsPortableOption(opt mcpPlanOption) bool {
	return opt.Portable && len(mcpNativeTargets(opt.Targets)) > 1
}

func mcpHasChoice(plan mcpPlanInput, id string) bool {
	for _, choice := range plan.Choices {
		if choice.ID == id {
			return true
		}
	}
	return false
}

func mcpCollectSmartProfiles(plan mcpPlanInput) []mcpPlanOption {
	seen := map[string]bool{}
	list := []mcpPlanOption{}
	push := func(opt mcpPlanOption) {
		if opt.ID == "" || seen[opt.ID] {
			return
		}
		seen[opt.ID] = true
		list = append(list, opt)
	}
	for _, choice := range plan.Choices {
		if choice.ID == "profile_id" {
			for _, opt := range choice.Options {
				push(opt)
			}
		}
	}
	if plan.PrimaryOption != nil {
		push(*plan.PrimaryOption)
	}
	for _, opt := range plan.AlternativeProfiles {
		push(opt)
	}
	return list
}

// Mirrors the native chat smart stack-selection card: when the plan carries a
// host-sanitized recommendation and is not preserving foreign targets, present
// a unified stack choice (including alternative backend/Web profiles) on the
// initial round and automatically configure unambiguous portable/single targets
// and single ready environments on confirmation.
func mcpIsSmartStackSelection(plan mcpPlanInput) bool {
	if plan.Recommendation == nil || plan.Recommendation.Mode == "" || len(plan.Spec.PreserveTargets) > 0 {
		return false
	}
	if len(mcpCollectSmartProfiles(plan)) == 0 {
		return false
	}
	if mcpHasChoice(plan, "profile_id") {
		return true
	}
	return plan.Revision == 1 && plan.PrimaryOption != nil && len(plan.Spec.Targets) == 0
}

func mcpSmartDefaultProfile(plan mcpPlanInput, profiles []mcpPlanOption) string {
	primaryID := ""
	if plan.Recommendation != nil {
		primaryID = plan.Recommendation.PrimaryID
	}
	for _, opt := range profiles {
		if (opt.Recommended || opt.ID == primaryID) && (opt.Ready == nil || *opt.Ready) {
			return opt.ID
		}
	}
	for _, opt := range profiles {
		if opt.ID == primaryID {
			return opt.ID
		}
	}
	for _, opt := range profiles {
		if opt.Ready == nil || *opt.Ready {
			return opt.ID
		}
	}
	if len(profiles) > 0 {
		return profiles[0].ID
	}
	return ""
}

func mcpSingleLine(value string, maxRunes int) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if maxRunes <= 0 {
		return cleaned
	}
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func mcpProfileStatusText(opt mcpPlanOption) string {
	if opt.Ready != nil && !*opt.Ready {
		return "Not installed"
	}
	if opt.Environment == "built-in" || (opt.Backend != nil && !*opt.Backend) {
		return "Built-in"
	}
	if opt.Environment != "" {
		ver, _, _ := strings.Cut(opt.Environment, " · ")
		ver = mcpSingleLine(ver, 48)
		if ver != "" {
			return "Ready (" + ver + ")"
		}
	}
	if opt.Ready != nil && *opt.Ready {
		return "Ready"
	}
	return ""
}

type mcpStackGroup struct {
	ProviderID   string
	ProviderName string
	Profiles     []mcpPlanOption
	Primary      mcpPlanOption
	Recommended  bool
	AnyReady     bool
	Multi        bool
	AppsCount    int
	UsageCount   uint64
}

func mcpOptionProviderID(opt mcpPlanOption) string {
	if opt.ProviderID != "" {
		return opt.ProviderID
	}
	if before, _, ok := strings.Cut(opt.ID, "/"); ok && before != "" {
		return before
	}
	return opt.ID
}

func mcpOptionProviderName(opt mcpPlanOption) string {
	if strings.TrimSpace(opt.ProviderName) != "" {
		return strings.TrimSpace(opt.ProviderName)
	}
	if strings.TrimSpace(opt.Title) != "" {
		return strings.TrimSpace(opt.Title)
	}
	return mcpOptionProviderID(opt)
}

func mcpOptionVariant(opt mcpPlanOption, providerName string) string {
	if v := strings.TrimSpace(opt.Variant); v != "" {
		return v
	}
	title := strings.TrimSpace(opt.Title)
	pName := strings.TrimSpace(providerName)
	if pName != "" && strings.HasPrefix(title, pName) {
		trimmed := strings.TrimLeft(strings.TrimPrefix(title, pName), " \t·-—:/")
		if trimmed != "" {
			return trimmed
		}
	}
	if title != "" && title != pName {
		return title
	}
	if _, suffix, ok := strings.Cut(opt.ID, "/"); ok && suffix != "" {
		return suffix
	}
	return opt.ID
}

func mcpGroupProfileOptions(profiles []mcpPlanOption, rec *mcpPlanRecommendation) []mcpStackGroup {
	primaryID := ""
	if rec != nil {
		primaryID = rec.PrimaryID
	}
	index := map[string]int{}
	groups := make([]mcpStackGroup, 0, len(profiles))
	for _, opt := range profiles {
		pid := mcpOptionProviderID(opt)
		idx, ok := index[pid]
		if !ok {
			idx = len(groups)
			index[pid] = idx
			groups = append(groups, mcpStackGroup{
				ProviderID:   pid,
				ProviderName: mcpOptionProviderName(opt),
			})
		}
		g := &groups[idx]
		if g.ProviderName == "" && opt.ProviderName != "" {
			g.ProviderName = strings.TrimSpace(opt.ProviderName)
		}
		g.Profiles = append(g.Profiles, opt)
		if opt.Recommended || opt.ID == primaryID {
			g.Recommended = true
		}
		if opt.Ready == nil || *opt.Ready {
			g.AnyReady = true
		}
		if opt.AppsCount > g.AppsCount {
			g.AppsCount = opt.AppsCount
		}
		g.UsageCount += opt.UsageCount
	}
	for i := range groups {
		g := &groups[i]
		g.Multi = len(g.Profiles) > 1
		if g.Multi && g.Profiles[0].ProviderName == "" {
			// Legacy fallback: strip shared " · " prefix if provider_name was absent.
			if prefix, _, ok := strings.Cut(g.Profiles[0].Title, " · "); ok && prefix != "" {
				shared := true
				for _, opt := range g.Profiles[1:] {
					if opt.Title != prefix && !strings.HasPrefix(opt.Title, prefix+" · ") {
						shared = false
						break
					}
				}
				if shared {
					g.ProviderName = prefix
				}
			}
		}
		picked := false
		for _, opt := range g.Profiles {
			if (opt.Recommended || opt.ID == primaryID) && (opt.Ready == nil || *opt.Ready) {
				g.Primary = opt
				picked = true
				break
			}
		}
		if !picked && primaryID != "" {
			for _, opt := range g.Profiles {
				if opt.ID == primaryID {
					g.Primary = opt
					picked = true
					break
				}
			}
		}
		if !picked {
			for _, opt := range g.Profiles {
				if opt.Recommended {
					g.Primary = opt
					picked = true
					break
				}
			}
		}
		if !picked {
			for _, opt := range g.Profiles {
				if opt.Ready == nil || *opt.Ready {
					g.Primary = opt
					picked = true
					break
				}
			}
		}
		if !picked && len(g.Profiles) > 0 {
			g.Primary = g.Profiles[0]
		}
	}
	return groups
}

func mcpCollectStackProfiles(plan mcpPlanInput) ([]mcpPlanOption, bool) {
	if mcpIsSmartStackSelection(plan) {
		return mcpCollectSmartProfiles(plan), true
	}
	if len(plan.Choices) == 1 && plan.Choices[0].ID == "profile_id" && !plan.Choices[0].Multiple {
		return plan.Choices[0].Options, false
	}
	return nil, false
}

func mcpUsesGroupedStackChoice(plan mcpPlanInput) bool {
	profiles, _ := mcpCollectStackProfiles(plan)
	if len(profiles) == 0 {
		return false
	}
	groups := mcpGroupProfileOptions(profiles, plan.Recommendation)
	if len(groups) <= 1 {
		return false
	}
	for _, g := range groups {
		if g.Multi {
			return true
		}
	}
	return false
}

func mcpFindStackGroup(plan mcpPlanInput, providerID string) (mcpStackGroup, bool) {
	if providerID == "" {
		return mcpStackGroup{}, false
	}
	profiles, _ := mcpCollectStackProfiles(plan)
	for _, g := range mcpGroupProfileOptions(profiles, plan.Recommendation) {
		if g.ProviderID == providerID {
			return g, true
		}
	}
	return mcpStackGroup{}, false
}

func mcpFormatProfileLabelWithTitle(title string, opt mcpPlanOption, rec *mcpPlanRecommendation) string {
	title = mcpSingleLine(title, 80)
	if title == "" {
		title = opt.ID
	}
	meta := []string{}
	if status := mcpProfileStatusText(opt); status != "" {
		meta = append(meta, status)
	}
	if mcpIsPortableOption(opt) {
		meta = append(meta, "Cross-platform")
	}
	if opt.AppsCount == 1 {
		meta = append(meta, "1 app")
	} else if opt.AppsCount > 1 {
		meta = append(meta, fmt.Sprintf("%d apps", opt.AppsCount))
	} else if opt.UsageCount == 1 {
		meta = append(meta, "1 build")
	} else if opt.UsageCount > 1 {
		meta = append(meta, fmt.Sprintf("%d builds", opt.UsageCount))
	}
	label := title
	if len(meta) > 0 {
		label += " — " + strings.Join(meta, " · ")
	}
	if opt.Recommended || (rec != nil && opt.ID == rec.PrimaryID) {
		label += " [Recommended]"
	}
	return label
}

func mcpFormatProfileLabel(opt mcpPlanOption, rec *mcpPlanRecommendation) string {
	return mcpFormatProfileLabelWithTitle(opt.Title, opt, rec)
}

func mcpFormatStackGroupLabel(group mcpStackGroup, rec *mcpPlanRecommendation, smart bool) string {
	title := mcpSingleLine(group.ProviderName, 80)
	if title == "" {
		title = group.ProviderID
	}
	if !smart {
		return fmt.Sprintf("%s (%d variants)", title, len(group.Profiles))
	}
	statusOpt := group.Primary
	if group.AnyReady && statusOpt.Ready != nil && !*statusOpt.Ready {
		for _, opt := range group.Profiles {
			if opt.Ready == nil || *opt.Ready {
				statusOpt = opt
				break
			}
		}
	}
	meta := []string{}
	if status := mcpProfileStatusText(statusOpt); status != "" {
		meta = append(meta, status)
	}
	meta = append(meta, fmt.Sprintf("%d variants", len(group.Profiles)))
	if mcpIsPortableOption(statusOpt) {
		meta = append(meta, "Cross-platform")
	}
	if group.AppsCount == 1 {
		meta = append(meta, "1 app")
	} else if group.AppsCount > 1 {
		meta = append(meta, fmt.Sprintf("%d apps", group.AppsCount))
	} else if group.UsageCount == 1 {
		meta = append(meta, "1 build")
	} else if group.UsageCount > 1 {
		meta = append(meta, fmt.Sprintf("%d builds", group.UsageCount))
	}
	label := title
	if len(meta) > 0 {
		label += " — " + strings.Join(meta, " · ")
	}
	if group.Recommended {
		label += " [Recommended]"
	}
	return label
}

func mcpChoiceOptionIDs(choice mcpPlanChoice) []string {
	ids := make([]string, 0, len(choice.Options))
	for _, opt := range choice.Options {
		ids = append(ids, opt.ID)
	}
	return ids
}

func mcpUsesPortableTargetGroup(plan mcpPlanInput, choice mcpPlanChoice) bool {
	if choice.ID != "targets" || !choice.Multiple || plan.PrimaryOption == nil || len(plan.Spec.PreserveTargets) > 0 {
		return false
	}
	if !mcpIsPortableOption(*plan.PrimaryOption) {
		return false
	}
	return len(mcpNativeTargets(mcpChoiceOptionIDs(choice))) > 1
}

func mcpSuggestedMulti(suggested string, allowed map[string]bool) []string {
	if suggested == "" {
		return nil
	}
	parts := strings.Split(suggested, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" && allowed[part] && !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

func mcpPlanChoiceMessageForProvider(plan mcpPlanInput, variantProviderID string) string {
	const safetyNotice = "This does not approve API confirmations or omit project sources."
	project := mcpSingleLine(plan.Spec.Project, 120)
	if variantProviderID != "" {
		if group, ok := mcpFindStackGroup(plan, variantProviderID); ok && group.Multi {
			_, smart := mcpCollectStackProfiles(plan)
			header := "Choose implementation for " + mcpSingleLine(group.ProviderName, 80)
			if project != "" {
				header += fmt.Sprintf(" for %q", project)
			}
			var b strings.Builder
			b.WriteString(header + ":")
			for _, opt := range group.Profiles {
				variant := mcpSingleLine(mcpOptionVariant(opt, group.ProviderName), 80)
				b.WriteString("\n- " + variant)
				if smart {
					if status := mcpProfileStatusText(opt); status != "" {
						b.WriteString(" (" + status + ")")
					}
					if reason := mcpSingleLine(opt.Reason, 240); reason != "" {
						b.WriteString(": " + reason)
					}
				}
			}
			b.WriteString("\nChoose an implementation variant to continue. " + safetyNotice)
			return b.String()
		}
	}
	if mcpIsSmartStackSelection(plan) {
		profiles := mcpCollectSmartProfiles(plan)
		groups := mcpGroupProfileOptions(profiles, plan.Recommendation)
		primaryID := ""
		if plan.Recommendation != nil {
			primaryID = plan.Recommendation.PrimaryID
		}
		recommended := []mcpPlanOption{}
		for _, opt := range profiles {
			if opt.Recommended || opt.ID == primaryID {
				recommended = append(recommended, opt)
			}
		}
		if len(recommended) == 0 && len(profiles) > 0 {
			recommended = append(recommended, profiles[0])
		}
		var b strings.Builder
		primaryIsMulti := false
		if plan.Recommendation != nil && plan.Recommendation.Mode == "single" && len(recommended) > 0 {
			primary := recommended[0]
			header := "Recommended stack"
			if project != "" {
				header += fmt.Sprintf(" for %q", project)
			}
			displayTitle := mcpSingleLine(primary.Title, 80)
			if g, ok := mcpFindStackGroup(plan, mcpOptionProviderID(primary)); ok && g.Multi && len(groups) > 1 {
				primaryIsMulti = true
				displayTitle = mcpSingleLine(g.ProviderName, 80) + " — " + mcpSingleLine(mcpOptionVariant(primary, g.ProviderName), 80)
			}
			b.WriteString(header + ": " + displayTitle)
			if status := mcpProfileStatusText(primary); status != "" {
				b.WriteString(" (" + status + ")")
			}
			b.WriteString(".")
			reason := mcpSingleLine(primary.Reason, 240)
			if reason == "" && plan.Recommendation != nil {
				reason = mcpSingleLine(plan.Recommendation.Reason, 240)
			}
			if reason != "" {
				b.WriteString("\nReason: " + reason)
			}
			if mcpIsPortableOption(primary) && len(mcpDockerTargets(primary.Targets)) == 0 {
				b.WriteString("\nTargets: Cross-platform (Windows, Linux, macOS x64/ARM64) — configured automatically.")
			} else if !mcpIsPortableOption(primary) && len(primary.Targets) == 1 {
				b.WriteString("\nTarget: " + primary.Targets[0] + " — configured automatically.")
			}
		} else {
			header := "Recommended stacks"
			if project != "" {
				header += fmt.Sprintf(" for %q", project)
			}
			b.WriteString(header + ":")
			for i, opt := range recommended {
				if i >= 5 {
					break
				}
				b.WriteString("\n- " + mcpSingleLine(opt.Title, 80))
				if status := mcpProfileStatusText(opt); status != "" {
					b.WriteString(" (" + status + ")")
				}
				if reason := mcpSingleLine(opt.Reason, 240); reason != "" {
					b.WriteString(": " + reason)
				}
			}
		}
		if primaryIsMulti {
			b.WriteString("\nConfirm the stack to select its implementation variant in the next step, or choose another option. " + safetyNotice)
		} else {
			b.WriteString("\nConfirm the recommended stack or choose another option. " + safetyNotice)
		}
		return b.String()
	}
	if mcpUsesGroupedStackChoice(plan) {
		return "Choose a development stack for this project. Stacks with multiple implementations open a second step to choose the variant. " + safetyNotice
	}
	for _, choice := range plan.Choices {
		if mcpUsesPortableTargetGroup(plan, choice) {
			header := "Choose delivery targets"
			if project != "" {
				header += fmt.Sprintf(" for %q", project)
			}
			if plan.PrimaryOption != nil && plan.PrimaryOption.Title != "" {
				header += " (" + mcpSingleLine(plan.PrimaryOption.Title, 80) + ")"
			}
			return header + `. Select "portable" for a cross-platform desktop package (Windows, Linux, macOS x64/ARM64). ` + safetyNotice
		}
	}
	return "Choose the build environment and target settings for this project. " + safetyNotice
}

func mcpPlanChoiceSchema(plan mcpPlanInput) (map[string]interface{}, error) {
	return mcpPlanChoiceSchemaForProvider(plan, "")
}

// mcpInterfacesProperty stands beside the stack: only a backend stack can have a
// console client. One plain choice, so that every client can draw it.
func mcpInterfacesProperty(plan mcpPlanInput) map[string]interface{} {
	current := strings.Join(plan.Spec.Interfaces, ",")
	if current == "" {
		current = stackmanager.InterfaceGUI
	}
	return map[string]interface{}{
		"type":        "string",
		"title":       "Interface",
		"description": "How people use the module. The console interface needs a backend stack.",
		"enum":        []string{"gui", "gui,cli", "cli"},
		"enumNames":   []string{"Page in Multidex (GUI)", "Page and console (GUI + CLI)", "Console only (CLI)"},
		"default":     current,
	}
}

func mcpPlanChoiceSchemaForProvider(plan mcpPlanInput, variantProviderID string) (map[string]interface{}, error) {
	if len(plan.Choices) == 0 || len(plan.Choices) > 32 || plan.PlanRef == "" || len(plan.PlanRef) > 256 || plan.Revision < 1 {
		return nil, errors.New("invalid build plan choices")
	}
	seenChoice := map[string]bool{}
	for _, choice := range plan.Choices {
		if choice.ID == "" || len(choice.ID) > 128 || len(choice.Options) == 0 || len(choice.Options) > 128 {
			return nil, errors.New("invalid build plan choice")
		}
		if seenChoice[choice.ID] {
			return nil, errors.New("duplicate build plan choice")
		}
		seenChoice[choice.ID] = true
		seenOpt := map[string]bool{}
		for _, option := range choice.Options {
			if option.ID == "" || seenOpt[option.ID] {
				return nil, errors.New("invalid build plan option")
			}
			seenOpt[option.ID] = true
		}
	}
	if variantProviderID != "" {
		group, ok := mcpFindStackGroup(plan, variantProviderID)
		if !ok || !group.Multi {
			return nil, errors.New("invalid stack variant choice")
		}
		_, smart := mcpCollectStackProfiles(plan)
		options := make([]string, 0, len(group.Profiles))
		labels := make([]string, 0, len(group.Profiles))
		allowed := map[string]bool{}
		for _, opt := range group.Profiles {
			variant := mcpOptionVariant(opt, group.ProviderName)
			options = append(options, opt.ID)
			allowed[opt.ID] = true
			if smart {
				labels = append(labels, mcpFormatProfileLabelWithTitle(variant, opt, plan.Recommendation))
			} else {
				labels = append(labels, mcpSingleLine(variant, 80))
			}
		}
		provLabel := mcpSingleLine(group.ProviderName, 80)
		property := map[string]interface{}{
			"type":        "string",
			"title":       provLabel + " implementation",
			"description": "Choose the implementation variant for " + provLabel + ".",
			"enum":        options,
			"enumNames":   labels,
		}
		suggested := ""
		if smart {
			suggested = mcpSmartDefaultProfile(plan, group.Profiles)
		} else if len(plan.Choices) == 1 && allowed[plan.Choices[0].Suggested] {
			suggested = plan.Choices[0].Suggested
		} else if len(options) > 0 {
			suggested = options[0]
		}
		if suggested != "" {
			property["default"] = suggested
		}
		return map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{"profile_id": property},
			"required":             []string{"profile_id"},
			"additionalProperties": false,
		}, nil
	}
	if mcpIsSmartStackSelection(plan) {
		profiles := mcpCollectSmartProfiles(plan)
		if len(profiles) == 0 || len(profiles) > 128 {
			return nil, errors.New("invalid build plan choice")
		}
		groups := mcpGroupProfileOptions(profiles, plan.Recommendation)
		options := make([]string, 0, len(groups))
		labels := make([]string, 0, len(groups))
		useGroups := len(groups) > 1
		if useGroups {
			for _, group := range groups {
				if group.Multi {
					options = append(options, group.ProviderID)
					labels = append(labels, mcpFormatStackGroupLabel(group, plan.Recommendation, true))
				} else {
					options = append(options, group.Primary.ID)
					labels = append(labels, mcpFormatProfileLabel(group.Primary, plan.Recommendation))
				}
			}
		} else {
			for _, opt := range profiles {
				title := opt.Title
				if len(groups) == 1 && groups[0].Multi {
					title = mcpOptionVariant(opt, groups[0].ProviderName)
				}
				options = append(options, opt.ID)
				labels = append(labels, mcpFormatProfileLabelWithTitle(title, opt, plan.Recommendation))
			}
		}
		property := map[string]interface{}{
			"type":        "string",
			"title":       "Development stack",
			"description": "Confirm the recommended stack or choose another option (including static Web or another backend). Multi-variant stacks open a second step for the implementation variant.",
			"enum":        options,
			"enumNames":   labels,
		}
		if suggested := mcpSmartDefaultProfile(plan, profiles); suggested != "" {
			if useGroups {
				if g, ok := mcpFindStackGroup(plan, mcpOptionProviderID(mcpPlanOption{ID: suggested})); ok && g.Multi {
					suggested = g.ProviderID
				}
			}
			property["default"] = suggested
		}
		return map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{"profile_id": property, "interfaces": mcpInterfacesProperty(plan)},
			"required":             []string{"profile_id"},
			"additionalProperties": false,
		}, nil
	}
	if mcpUsesGroupedStackChoice(plan) {
		choice := plan.Choices[0]
		groups := mcpGroupProfileOptions(choice.Options, nil)
		options := make([]string, 0, len(groups))
		labels := make([]string, 0, len(groups))
		seen := map[string]bool{}
		for _, group := range groups {
			if group.Multi {
				options = append(options, group.ProviderID)
				labels = append(labels, mcpFormatStackGroupLabel(group, nil, false))
				seen[group.ProviderID] = true
			} else {
				options = append(options, group.Primary.ID)
				labels = append(labels, group.Primary.Title)
				seen[group.Primary.ID] = true
			}
		}
		property := map[string]interface{}{
			"type":        "string",
			"title":       choice.Title,
			"description": "Choose a development stack. Multi-variant stacks open a second step for the implementation variant.",
			"enum":        options,
			"enumNames":   labels,
		}
		suggested := choice.Suggested
		if suggested != "" && !seen[suggested] {
			if g, ok := mcpFindStackGroup(plan, mcpOptionProviderID(mcpPlanOption{ID: suggested})); ok && g.Multi {
				suggested = g.ProviderID
			}
		}
		if seen[suggested] {
			property["default"] = suggested
		}
		required := []string{}
		if choice.Required {
			required = append(required, choice.ID)
		}
		return map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{choice.ID: property, "interfaces": mcpInterfacesProperty(plan)},
			"required":             required,
			"additionalProperties": false,
		}, nil
	}
	properties := map[string]interface{}{}
	required := []string{}
	for _, choice := range plan.Choices {
		options := []string{}
		labels := []string{}
		seen := map[string]bool{}
		for _, option := range choice.Options {
			seen[option.ID] = true
			options = append(options, option.ID)
			labels = append(labels, option.Title)
		}
		if mcpUsesPortableTargetGroup(plan, choice) {
			docker := mcpDockerTargets(options)
			grouped := append([]string{"portable"}, docker...)
			property := map[string]interface{}{
				"type":        "array",
				"title":       choice.Title,
				"description": `Select "portable" for cross-platform desktop (Windows, Linux, macOS x64/ARM64) and/or Docker container targets.`,
				"minItems":    1,
				"maxItems":    len(grouped),
				"items":       map[string]interface{}{"type": "string", "enum": grouped},
				"default":     []string{"portable"},
			}
			properties[choice.ID] = property
			if choice.Required {
				required = append(required, choice.ID)
			}
			continue
		}
		property := map[string]interface{}{"type": "string", "title": choice.Title, "enum": options, "enumNames": labels}
		if choice.Multiple {
			property = map[string]interface{}{"type": "array", "title": choice.Title, "minItems": 1, "maxItems": len(options), "items": map[string]interface{}{"type": "string", "enum": options}}
			if defaults := mcpSuggestedMulti(choice.Suggested, seen); len(defaults) > 0 {
				property["default"] = defaults
			}
		} else if seen[choice.Suggested] {
			property["default"] = choice.Suggested
		}
		properties[choice.ID] = property
		if choice.ID == "profile_id" {
			properties["interfaces"] = mcpInterfacesProperty(plan)
		}
		if choice.Required {
			required = append(required, choice.ID)
		}
	}
	return map[string]interface{}{"type": "object", "properties": properties, "required": required, "additionalProperties": false}, nil
}

func (s *Server) mcpChoicePath(key string) (string, error) {
	if !mcpDevelopmentOwnerPattern.MatchString(key) || s.securityDir == "" {
		return "", errors.New("invalid continuation key")
	}
	dir := filepath.Join(s.securityDir, "mcp-development", "choices")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := mcpDevelopmentRealDirectory(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, key+".json"), nil
}

func (s *Server) mcpFreshPlanInput(workspace, planRef string) (mcpPlanInput, bool) {
	if s == nil || workspace == "" || planRef == "" || s.securityDir == "" {
		return mcpPlanInput{}, false
	}
	manager, err := s.developmentStackManager()
	if err != nil || manager == nil {
		return mcpPlanInput{}, false
	}
	view, err := manager.PlanStatus("mcp/"+workspace, planRef)
	if err != nil {
		return mcpPlanInput{}, false
	}
	raw, err := json.Marshal(view)
	if err != nil {
		return mcpPlanInput{}, false
	}
	var fresh mcpPlanInput
	if json.Unmarshal(raw, &fresh) != nil {
		return mcpPlanInput{}, false
	}
	return fresh, true
}

func mcpFindSmartProfile(plan mcpPlanInput, profileID string) (mcpPlanOption, bool) {
	for _, opt := range mcpCollectSmartProfiles(plan) {
		if opt.ID == profileID {
			return opt, true
		}
	}
	return mcpPlanOption{}, false
}

func mcpSingleReadyEnvironmentID(opt mcpPlanOption) string {
	if opt.Backend != nil && !*opt.Backend {
		return ""
	}
	if opt.Ready == nil || !*opt.Ready || len(opt.Environments) != 1 {
		return ""
	}
	return opt.Environments[0].ID
}

func mcpBuildTargets(targets, preserved []string) []string {
	if len(preserved) == 0 {
		return targets
	}
	skip := map[string]bool{}
	for _, id := range preserved {
		skip[id] = true
	}
	out := make([]string, 0, len(targets))
	for _, id := range targets {
		if !skip[id] {
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) mcpResolveMRTRAnswers(session *mcpSession, runtime *mcpDevelopmentRuntime, plan mcpPlanInput, validated map[string]interface{}) (map[string]string, error) {
	resolved := map[string]string{}
	var freshPlan mcpPlanInput
	hasFresh := false
	loadFresh := func() (mcpPlanInput, bool) {
		if !hasFresh && (runtime == nil || runtime.execute == nil) {
			freshPlan, hasFresh = s.mcpFreshPlanInput(session.Workspace, plan.PlanRef)
		}
		return freshPlan, hasFresh
	}
	if mcpIsSmartStackSelection(plan) {
		profileID, ok := validated["profile_id"].(string)
		if !ok || profileID == "" {
			return nil, errors.New("Stack selection must be a string")
		}
		resolved["profile_id"] = profileID
		opt, found := mcpFindSmartProfile(plan, profileID)
		if fresh, ok := loadFresh(); ok {
			if liveOpt, liveFound := mcpFindSmartProfile(fresh, profileID); liveFound {
				opt, found = liveOpt, true
			}
		}
		if found {
			nativeTargets := mcpNativeTargets(opt.Targets)
			dockerTargets := mcpDockerTargets(opt.Targets)
			if mcpIsPortableOption(opt) && len(dockerTargets) == 0 && len(nativeTargets) > 0 {
				resolved["targets"] = strings.Join(nativeTargets, ",")
			} else if !mcpIsPortableOption(opt) && len(opt.Targets) == 1 && opt.Targets[0] != "" {
				resolved["targets"] = opt.Targets[0]
			}
			if resolved["targets"] != "" && len(mcpNativeTargets(strings.Split(resolved["targets"], ","))) > 0 {
				if envID := mcpSingleReadyEnvironmentID(opt); envID != "" {
					resolved["environment_id"] = envID
				}
			}
		}
		return resolved, nil
	}
	for _, choice := range plan.Choices {
		values, present := validated[choice.ID]
		if !present {
			continue
		}
		if !choice.Multiple {
			str, ok := values.(string)
			if !ok {
				return nil, errors.New("Choice answer must be a string")
			}
			resolved[choice.ID] = str
			continue
		}
		items, ok := values.([]interface{})
		if !ok {
			return nil, errors.New("Multi-select answer must be an array")
		}
		portableGroup := mcpUsesPortableTargetGroup(plan, choice)
		nativeDefaults := mcpNativeTargets(mcpChoiceOptionIDs(choice))
		selected := []string{}
		seen := map[string]bool{}
		for _, item := range items {
			value, ok := item.(string)
			if !ok || strings.Contains(value, ",") || seen[value] {
				return nil, errors.New("Multi-select answer contains an invalid or duplicate option")
			}
			seen[value] = true
			if portableGroup && value == "portable" {
				for _, target := range nativeDefaults {
					if !seen[target] {
						seen[target] = true
						selected = append(selected, target)
					}
				}
				continue
			}
			selected = append(selected, value)
		}
		resolved[choice.ID] = strings.Join(selected, ",")
	}
	if resolved["targets"] != "" && resolved["environment_id"] == "" && plan.Spec.EnvironmentID == "" && !mcpHasChoice(plan, "environment_id") && plan.PrimaryOption != nil {
		buildTargets := mcpBuildTargets(strings.Split(resolved["targets"], ","), plan.Spec.PreserveTargets)
		if len(mcpNativeTargets(buildTargets)) > 0 {
			opt := *plan.PrimaryOption
			if fresh, ok := loadFresh(); ok && fresh.PrimaryOption != nil && fresh.PrimaryOption.ID == opt.ID {
				opt = *fresh.PrimaryOption
			}
			if envID := mcpSingleReadyEnvironmentID(opt); envID != "" {
				resolved["environment_id"] = envID
			}
		}
	}
	return resolved, nil
}

func (s *Server) mcpRequestPlanChoice(session *mcpSession, fingerprint string, plan mcpPlanInput) (*mcp.CallToolResult, error) {
	return s.mcpRequestPlanChoiceWithProvider(session, fingerprint, plan, "", "")
}

func (s *Server) mcpRequestPlanChoiceWithProvider(session *mcpSession, fingerprint string, plan mcpPlanInput, variantProviderID, interfaces string) (*mcp.CallToolResult, error) {
	schema, err := mcpPlanChoiceSchemaForProvider(plan, variantProviderID)
	if err != nil {
		return mcpSDKReceipt(agentToolFailure("invalid_plan", err.Error()))
	}
	if !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return mcpSDKReceipt(agentToolFailure("workspace_required", "A private development workspace is required"))
	}
	identityParts := []interface{}{session.Workspace, fingerprint, plan.PlanRef, plan.Revision}
	if variantProviderID != "" {
		identityParts = append(identityParts, "variant", variantProviderID)
	}
	identity, _ := json.Marshal(identityParts)
	hash := sha256.Sum256(identity)
	key := hex.EncodeToString(hash[:])
	path, err := s.mcpChoicePath(key)
	if err != nil {
		return mcpSDKReceipt(agentToolFailure("journal_failed", "Cannot persist the plan continuation"))
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return mcpSDKReceipt(agentToolFailure("host_unavailable", "Protected development storage is unavailable"))
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	var record mcpChoiceContinuation
	raw, err := securematerial.Read(path, mcpDevelopmentRecordLimit)
	if err == nil {
		if json.Unmarshal(raw, &record) != nil || record.Format != "mdx.mcp.choice/1" || record.Owner != session.Workspace || record.Fingerprint != fingerprint || record.VariantProviderID != variantProviderID {
			return mcpSDKReceipt(agentToolFailure("journal_failed", "Saved continuation cannot be verified"))
		}
		expired := time.Now().After(record.Expires)
		if expired && record.AnswerFingerprint != "" && !record.Declined {
			return mcpSDKReceipt(agentToolFailure("request_state_expired", "Build choices expired; inspect the existing plan and request a new revision"))
		}
		if expired || record.Declined {
			err = os.ErrNotExist // nothing was chosen: the user can be asked again
		}
	}
	if err == nil {
		schema, err = mcpPlanChoiceSchemaForProvider(record.Plan, record.VariantProviderID)
		if err != nil {
			return mcpSDKReceipt(agentToolFailure("invalid_plan", err.Error()))
		}
	} else if errors.Is(err, os.ErrNotExist) {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		record = mcpChoiceContinuation{Format: "mdx.mcp.choice/1", Owner: session.Workspace, Fingerprint: fingerprint, Token: base64.RawURLEncoding.EncodeToString(secret), Expires: time.Now().UTC().Add(mcpChoiceTTL), Phase: "projects.configure", Plan: plan, OperationID: "mrtr-" + key, VariantProviderID: variantProviderID, Interfaces: interfaces}
		raw, _ = json.Marshal(record)
		if err = securematerial.Write(path, raw, mcpDevelopmentRecordLimit); err != nil {
			return mcpSDKReceipt(agentToolFailure("journal_failed", "Build choices were not durably saved"))
		}
	} else {
		return mcpSDKReceipt(agentToolFailure("journal_failed", "Saved continuation cannot be read"))
	}
	return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"build_choices": &mcp.ElicitParams{Mode: "form", Message: mcpPlanChoiceMessageForProvider(record.Plan, record.VariantProviderID), RequestedSchema: schema}}, RequestState: key + "." + record.Token}, nil
}

func (s *Server) mcpResumePlanChoice(ctx context.Context, session *mcpSession, fingerprint, state string, responses mcp.InputResponseMap) (*mcp.CallToolResult, error) {
	invalid := func(message string) (*mcp.CallToolResult, error) {
		return mcpSDKReceipt(agentToolFailure("invalid_request_state", message))
	}
	key, token, ok := strings.Cut(state, ".")
	if !ok || len(token) != 43 || session == nil || !mcpDevelopmentOwnerPattern.MatchString(session.Workspace) {
		return invalid("The continuation or private workspace is invalid")
	}
	path, err := s.mcpChoicePath(key)
	if err != nil {
		return invalid("The continuation is invalid")
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return mcpSDKReceipt(agentToolFailure("host_unavailable", "Protected development storage is unavailable"))
	}
	runtime.mu.Lock()
	raw, err := securematerial.Read(path, mcpDevelopmentRecordLimit)
	var record mcpChoiceContinuation
	if err != nil || json.Unmarshal(raw, &record) != nil || record.Format != "mdx.mcp.choice/1" || record.Owner != session.Workspace || record.Fingerprint != fingerprint || record.Phase != "projects.configure" || subtle.ConstantTimeCompare([]byte(token), []byte(record.Token)) != 1 {
		runtime.mu.Unlock()
		return invalid("The continuation does not belong to this workspace and unchanged request")
	}
	if time.Now().After(record.Expires) {
		runtime.mu.Unlock()
		return mcpSDKReceipt(agentToolFailure("request_state_expired", "Build choices expired; inspect the existing operation before requesting a new plan"))
	}
	response, valid := responses["build_choices"].(*mcp.ElicitResult)
	if len(responses) != 1 || !valid || response == nil {
		runtime.mu.Unlock()
		return invalid("Return exactly the issued build_choices response")
	}
	if response.Action != "accept" && response.Action != "decline" && response.Action != "cancel" {
		runtime.mu.Unlock()
		return invalid("Invalid choice action")
	}
	answerBytes, _ := json.Marshal(response)
	answerHash := sha256.Sum256(answerBytes)
	answerFingerprint := hex.EncodeToString(answerHash[:])
	if record.AnswerFingerprint != "" && record.AnswerFingerprint != answerFingerprint {
		runtime.mu.Unlock()
		return mcpSDKReceipt(agentToolFailure("request_conflict", "This continuation already has different answers"))
	}
	schema, schemaErr := mcpPlanChoiceSchemaForProvider(record.Plan, record.VariantProviderID)
	var configureAnswers map[string]string
	nextProviderID, interfaces := "", record.Interfaces
	if response.Action == "accept" {
		if schemaErr != nil {
			runtime.mu.Unlock()
			return invalid("The saved choice schema is invalid")
		}
		// Validate decoded schema forms exactly like all shared native contracts.
		schemaBytes, _ := json.Marshal(schema)
		_ = json.Unmarshal(schemaBytes, &schema)
		// Suggested defaults help the client form, but are not an answer. The
		// continuation must echo the actual selections, including required ones.
		for _, property := range schema["properties"].(map[string]interface{}) {
			delete(property.(map[string]interface{}), "default")
		}
		validated, err := appcontract.ApplyDefaultsAndValidate(schema, response.Content)
		if err != nil {
			runtime.mu.Unlock()
			return mcpSDKReceipt(agentToolFailure("invalid_args", err.Error()))
		}
		if record.AnswerFingerprint != "" && record.NextProviderID != "" {
			nextProviderID = record.NextProviderID
		} else if record.AnswerFingerprint != "" && record.ConfigureAnswers != nil {
			configureAnswers = record.ConfigureAnswers
		} else {
			validatedMap, _ := validated.(map[string]interface{})
			if answer, _ := validatedMap["interfaces"].(string); answer != "" && answer != strings.Join(record.Plan.Spec.Interfaces, ",") {
				interfaces = answer
			}
			if record.VariantProviderID == "" && mcpUsesGroupedStackChoice(record.Plan) {
				if chosenID, _ := validatedMap["profile_id"].(string); chosenID != "" {
					if group, ok := mcpFindStackGroup(record.Plan, chosenID); ok && group.Multi {
						nextProviderID = group.ProviderID
					}
				}
			}
			if nextProviderID == "" {
				configureAnswers, err = s.mcpResolveMRTRAnswers(session, runtime, record.Plan, validatedMap)
				if err != nil {
					runtime.mu.Unlock()
					return invalid(err.Error())
				}
				if interfaces != "" {
					configureAnswers["interfaces"] = interfaces
				}
			}
		}
	}
	if record.AnswerFingerprint == "" {
		record.AnswerFingerprint = answerFingerprint
		record.Declined = response.Action != "accept"
		record.ConfigureAnswers = configureAnswers
		record.NextProviderID = nextProviderID
		record.Interfaces = interfaces
		raw, _ = json.Marshal(record)
		if err = securematerial.Write(path, raw, mcpDevelopmentRecordLimit); err != nil {
			runtime.mu.Unlock()
			return mcpSDKReceipt(agentToolFailure("journal_failed", "The answer was not durably recorded; no configuration was dispatched"))
		}
	}
	runtime.mu.Unlock()
	if record.Declined {
		return mcpSDKReceipt(agentToolFailure("choice_declined", "Build choices were declined; no configuration was applied"))
	}
	if record.NextProviderID != "" {
		return s.mcpRequestPlanChoiceWithProvider(session, fingerprint, record.Plan, record.NextProviderID, record.Interfaces)
	}
	args := map[string]interface{}{"plan_ref": record.Plan.PlanRef, "expected_revision": record.Plan.Revision, "answers": configureAnswers}
	receipt := s.mcpDevelopmentCall(ctx, session, "projects.configure", args, map[string]interface{}{"mdx/dedup_key": record.OperationID})
	if mcpReceiptPending(receipt) {
		receipt = s.mcpDevelopmentWait(ctx, session, record.OperationID, 250*time.Millisecond)
	}
	var next mcpPlanInput
	if receipt.OK && json.Unmarshal(receipt.Result, &next) == nil && next.State == "input_required" && len(next.Choices) > 0 {
		for _, choice := range next.Choices {
			if len(choice.Options) == 0 {
				return mcpSDKReceipt(receipt)
			}
		}
		return s.mcpRequestPlanChoice(session, fingerprint, next)
	}
	return mcpSDKReceipt(receipt)
}
