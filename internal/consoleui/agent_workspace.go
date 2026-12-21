// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import "context"

// ModuleConsoleInfo summarizes Protocol 1.1 console capability for a module.
type ModuleConsoleInfo struct {
	Module          string   `json:"module"`
	ProtocolVersion string   `json:"protocol_version"`
	Supported       bool     `json:"supported"`
	Declared        bool     `json:"declared"`
	Probed          bool     `json:"probed"`
	Running         bool     `json:"running"`
	Mode            string   `json:"mode,omitempty"`
	Renderer        string   `json:"renderer,omitempty"`
	Features        []string `json:"features,omitempty"`
}

// ModuleVersionRef names one archived package exactly as a preview showed it.
type ModuleVersionRef struct {
	Version string `json:"version"`
	Channel string `json:"channel"`
	SHA256  string `json:"sha256,omitempty"`
}

// ModulePrunePreview is what deleting the old archived versions would remove.
type ModulePrunePreview struct {
	Delete []ModuleVersionRef `json:"delete"`
	Size   int64              `json:"delete_size"`
}

// ModuleConsoleWorkspace is an optional extension exposing Protocol 1.1 module
// console capabilities and archived version pruning.
type ModuleConsoleWorkspace interface {
	ModuleConsoleCapability(ctx context.Context, name string) (ModuleConsoleInfo, error)
	PreviewModuleVersionPrune(ctx context.Context, name string) (ModulePrunePreview, error)
	// PruneModuleVersions deletes only the confirmed versions.
	PruneModuleVersions(ctx context.Context, name string, confirmed []ModuleVersionRef) (int, error)
}

// MCPSettingsSnapshot exposes the loopback MCP listener, its 8 permission
// groups, and the optional diagnostic debug port.
type MCPSettingsSnapshot struct {
	MCPPort     int  `json:"mcp_port"`
	DebugPort   int  `json:"debug_port"`
	Read        bool `json:"read"`
	Development bool `json:"development"`
	AppAPI      bool `json:"app_api"`
	AppUI       bool `json:"app_ui"`
	Install     bool `json:"install"`
	MainAgent   bool `json:"main_agent"`
	HostControl bool `json:"host_control"`
	Maintenance bool `json:"maintenance"`
}

// MCPSettingsPatch updates any subset of MCP / debug platform settings.
type MCPSettingsPatch struct {
	MCPPort     *int  `json:"mcp_port,omitempty"`
	DebugPort   *int  `json:"debug_port,omitempty"`
	Read        *bool `json:"read,omitempty"`
	Development *bool `json:"development,omitempty"`
	AppAPI      *bool `json:"app_api,omitempty"`
	AppUI       *bool `json:"app_ui,omitempty"`
	Install     *bool `json:"install,omitempty"`
	MainAgent   *bool `json:"main_agent,omitempty"`
	HostControl *bool `json:"host_control,omitempty"`
	Maintenance *bool `json:"maintenance,omitempty"`
}

// PlatformMCPWorkspace is an optional extension for MCP & debug settings.
type PlatformMCPWorkspace interface {
	MCPSettings(ctx context.Context) (MCPSettingsSnapshot, error)
	SaveMCPSettings(ctx context.Context, patch MCPSettingsPatch) error
}

// AgentProviderOption describes a selectable provider and its known models/efforts.
type AgentProviderOption struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Surface string   `json:"surface"`
	Online  bool     `json:"online"`
	Models  []string `json:"models,omitempty"`
	Efforts []string `json:"efforts,omitempty"`
}

// BusApprovalItem describes one pending App Bus plan waiting for user consent.
type BusApprovalItem struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Caller  string `json:"caller,omitempty"`
}

// AgentCatalogSnapshot summarizes agent providers, active defaults, memory, and
// pending bus approvals.
type AgentCatalogSnapshot struct {
	Providers       []AgentProviderOption `json:"providers"`
	DefaultProvider string                `json:"default_provider,omitempty"`
	DefaultModel    string                `json:"default_model,omitempty"`
	SmartMemory     bool                  `json:"smart_memory"`
	PendingPlans    []BusApprovalItem     `json:"pending_plans,omitempty"`
}

// AgentConversationSummary is one row in the conversation switcher.
type AgentConversationSummary struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	State    string `json:"state,omitempty"`
}

// AgentToolStep renders one compact tool invocation in a turn.
type AgentToolStep struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// AgentPlanStep renders one plan checklist item.
type AgentPlanStep struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// AgentQuestionOpt describes one selectable answer option.
type AgentQuestionOpt struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AgentQuestionItem is one question inside a blocking user.ask prompt.
type AgentQuestionItem struct {
	ID          string             `json:"id"`
	Header      string             `json:"header,omitempty"`
	Question    string             `json:"question"`
	MultiSelect bool               `json:"multi_select,omitempty"`
	Options     []AgentQuestionOpt `json:"options,omitempty"`
}

// AgentPendingQuestion represents one unanswered user.ask record.
type AgentPendingQuestion struct {
	QuestionID     string              `json:"question_id"`
	ConversationID string              `json:"conversation_id"`
	Questions      []AgentQuestionItem `json:"questions"`
}

// AgentTurnView is the secret-free transcript representation of one turn.
type AgentTurnView struct {
	ID        string          `json:"id"`
	State     string          `json:"state"`
	UserText  string          `json:"user_text"`
	Output    string          `json:"output"`
	Reasoning string          `json:"reasoning,omitempty"`
	Error     string          `json:"error,omitempty"`
	Provider  string          `json:"provider,omitempty"`
	Model     string          `json:"model,omitempty"`
	Effort    string          `json:"effort,omitempty"`
	Steps     []AgentToolStep `json:"steps,omitempty"`
}

// AgentConversationDetail holds one conversation's transcript and active state.
type AgentConversationDetail struct {
	ID           string                 `json:"id"`
	Title        string                 `json:"title"`
	Provider     string                 `json:"provider,omitempty"`
	Model        string                 `json:"model,omitempty"`
	Effort       string                 `json:"effort,omitempty"`
	Mode         string                 `json:"mode,omitempty"`
	State        string                 `json:"state,omitempty"`
	ActiveTurnID string                 `json:"active_turn_id,omitempty"`
	Turns        []AgentTurnView        `json:"turns"`
	Plan         []AgentPlanStep        `json:"plan,omitempty"`
	Questions    []AgentPendingQuestion `json:"questions,omitempty"`
}

// AgentTurnRequest submits a new user message into a conversation.
type AgentTurnRequest struct {
	ConversationID string `json:"conversation_id"`
	Text           string `json:"text"`
	Provider       string `json:"provider"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	Mode           string `json:"mode,omitempty"`
}

// AgentQuestionAnswer answers one pending user.ask card.
type AgentQuestionAnswer struct {
	ConversationID string              `json:"conversation_id"`
	QuestionID     string              `json:"question_id"`
	Answers        map[string][]string `json:"answers"`
}

// AgentStreamEvent carries incremental updates while a turn runs.
type AgentStreamEvent struct {
	Conversation AgentConversationDetail `json:"conversation"`
	Done         bool                    `json:"done"`
	Err          string                  `json:"err,omitempty"`
	// unsent is the text of a turn the host refused to start.
	unsent string
}

// AgentWorkspace is an optional extension enabling full [2 Agent] chat parity
// in Multidex --console mode. Minimal Workspace stubs (and standalone Dexus)
// omit it and keep [2 Providers] [3 Sharing] [4 Settings].
type AgentWorkspace interface {
	AgentCatalog(ctx context.Context) (AgentCatalogSnapshot, error)
	ListConversations(ctx context.Context) ([]AgentConversationSummary, error)
	GetConversation(ctx context.Context, id string) (AgentConversationDetail, error)
	CreateConversation(ctx context.Context, title string) (AgentConversationDetail, error)
	DeleteConversation(ctx context.Context, id string) error
	StartAgentTurn(ctx context.Context, req AgentTurnRequest, onEvent func(AgentStreamEvent)) error
	StopAgentTurn(ctx context.Context, conversationID string) error
	AnswerAgentQuestion(ctx context.Context, req AgentQuestionAnswer) error
	SetSmartMemory(ctx context.Context, enabled bool) error
	DecideBusApproval(ctx context.Context, id string, allow bool) error
}
