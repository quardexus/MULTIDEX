// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

func (state *model) startProviderForm(provider Provider) {
	state.providerForm = &providerForm{provider: provider}
	field := providerFields[0]
	state.input = &inputState{kind: inputAuthor, title: state.providerFieldTitle(provider, 0), value: []rune(providerFieldValue(provider, 0)), secret: field.secret}
}

func (state model) handleInputKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	input := state.input
	switch key.String() {
	case "esc", "ctrl+c":
		state.input = nil
		return state, nil
	case "ctrl+s":
		if input.multiline {
			return state.submitInput()
		}
		return state, nil
	case "enter":
		if !input.multiline {
			return state.submitInput()
		}
	}
	if !input.edit(key) {
		input.errorText = state.t("The text is limited to 1 MiB")
	}
	return state, nil
}

// edit applies one editing key; false means that the text is full.
func (input *inputState) edit(key tea.KeyMsg) bool {
	if !input.cursorReady {
		input.cursor, input.cursorReady = len(input.value), true
	}
	input.cursor = clamp(input.cursor, 0, len(input.value))
	switch key.String() {
	case "backspace":
		if input.cursor > 0 {
			input.value = append(input.value[:input.cursor-1], input.value[input.cursor:]...)
			input.cursor--
		}
	case "delete":
		if input.cursor < len(input.value) {
			input.value = append(input.value[:input.cursor], input.value[input.cursor+1:]...)
		}
	case "left", "ctrl+b":
		input.cursor = max(0, input.cursor-1)
	case "right", "ctrl+f":
		input.cursor = min(len(input.value), input.cursor+1)
	case "home", "ctrl+a":
		input.cursor = inputLineStart(input.value, input.cursor)
	case "end", "ctrl+e":
		input.cursor = inputLineEnd(input.value, input.cursor)
	case "up":
		if input.multiline {
			input.cursor = moveInputCursorVertical(input.value, input.cursor, -1)
		}
	case "down":
		if input.multiline {
			input.cursor = moveInputCursorVertical(input.value, input.cursor, 1)
		}
	case "ctrl+u":
		input.value, input.cursor = nil, 0
	case "tab":
		if input.multiline {
			input.insert([]rune("  "))
		}
	case "enter":
		if input.multiline {
			input.insert([]rune{'\n'})
		}
	default:
		if len(key.Runes) > 0 && !key.Alt {
			text := typedText(key)
			if !input.multiline {
				text = strings.ReplaceAll(text, "\n", " ")
			}
			if len(string(input.value))+len(text) > 1<<20 {
				return false
			}
			input.insert([]rune(text))
		}
	}
	return true
}

func (input *inputState) insert(value []rune) {
	input.value = append(input.value, make([]rune, len(value))...)
	copy(input.value[input.cursor+len(value):], input.value[input.cursor:len(input.value)-len(value)])
	copy(input.value[input.cursor:], value)
	input.cursor += len(value)
	input.errorText = ""
}

func inputLineStart(value []rune, cursor int) int {
	for cursor > 0 && value[cursor-1] != '\n' {
		cursor--
	}
	return cursor
}

func inputLineEnd(value []rune, cursor int) int {
	for cursor < len(value) && value[cursor] != '\n' {
		cursor++
	}
	return cursor
}

func moveInputCursorVertical(value []rune, cursor, direction int) int {
	start := inputLineStart(value, cursor)
	column := cursor - start
	if direction < 0 {
		if start == 0 {
			return cursor
		}
		previousEnd := start - 1
		previousStart := inputLineStart(value, previousEnd)
		return min(previousEnd, previousStart+column)
	}
	end := inputLineEnd(value, cursor)
	if end == len(value) {
		return cursor
	}
	nextStart := end + 1
	return min(inputLineEnd(value, nextStart), nextStart+column)
}

func (state model) submitInput() (tea.Model, tea.Cmd) { //nolint:gocyclo
	input := state.input
	text := strings.TrimSpace(string(input.value))
	switch input.kind {
	case inputInstall:
		if text == "" {
			input.errorText = state.t("Enter the path")
			return state, nil
		}
		state.input = nil
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.InstallPackage(ctx, text)
			return packageMsg{action: "install", name: text, err: err}
		})
	case inputAuthor:
		state.input = nil
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SetAuthorName(ctx, text)
			return providerMsg{err: err}
		})
	case inputStoreURL:
		if text == "" {
			input.errorText = state.t("Enter the address")
			return state, nil
		}
		state.input = nil
		sharing := state.workspace.Sharing
		sharing.DefaultStoreURL = text
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveSharingSettings(ctx, sharing)
			return workspaceActionMsg{action: "sharing-settings", err: err}
		})
	case inputModuleSearch:
		state.moduleFilter = text
		state.selected = 0
		state.input = nil
		return state, nil
	case inputMCPPort:
		port, err := strconv.Atoi(text)
		if err != nil || port < 0 || port > 65535 {
			input.errorText = state.t("The port is a number from 0 to 65535")
			return state, nil
		}
		state.input = nil
		if mw, ok := state.mcpWorkspace(); ok {
			return state, state.command(func(ctx context.Context) tea.Msg {
				if err := mw.SaveMCPSettings(ctx, MCPSettingsPatch{MCPPort: &port}); err != nil {
					return agentActionMsg{err: err}
				}
				snap, err := mw.MCPSettings(ctx)
				return mcpSettingsMsg{snapshot: snap, err: err}
			})
		}
		return state, nil
	case inputDebugPort:
		port, err := strconv.Atoi(text)
		if err != nil || port < 0 || port > 65535 {
			input.errorText = state.t("The port is a number from 0 to 65535")
			return state, nil
		}
		state.input = nil
		if mw, ok := state.mcpWorkspace(); ok {
			return state, state.command(func(ctx context.Context) tea.Msg {
				if err := mw.SaveMCPSettings(ctx, MCPSettingsPatch{DebugPort: &port}); err != nil {
					return agentActionMsg{err: err}
				}
				snap, err := mw.MCPSettings(ctx)
				return mcpSettingsMsg{snapshot: snap, err: err}
			})
		}
		return state, nil
	case inputActionField:
		if state.actions.form == nil {
			state.input = nil
			return state, nil
		}
		return state.submitActionField(input)
	case inputModuleConfig:
		workspace, managed := state.managementWorkspace()
		if !managed || input.name == "" {
			input.errorText = state.t("This host does not manage the Library.")
			return state, nil
		}
		var config ModuleConfig
		decoder := json.NewDecoder(strings.NewReader(string(input.value)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&config); err != nil {
			input.errorText = state.t("Invalid module config JSON") + ": " + err.Error()
			return state, nil
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			input.errorText = state.t("Enter one JSON value")
			return state, nil
		}
		if config.Env == nil {
			config.Env = map[string]string{}
		}
		// The trusted snapshot, not editable JSON, defines which keys are
		// secret. Values remain write-only and the backend preserves them.
		if existing, loaded := state.moduleManagement[input.name]; loaded {
			config.SecretEnvKeys = append([]string(nil), existing.Config.SecretEnvKeys...)
			for _, key := range config.SecretEnvKeys {
				delete(config.Env, key)
			}
		}
		state.input = nil
		restore := *input
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveModuleConfig(ctx, input.name, config)
			return moduleManagementActionMsg{module: input.name, action: "config", input: &restore, err: err}
		})
	case inputVersionExport:
		exporter, ok := state.options.Workspace.(VersionExportWorkspace)
		if !ok || input.name == "" || input.aux == "" {
			input.errorText = state.t("This host cannot export versions")
			return state, nil
		}
		if text == "" {
			input.errorText = state.t("Enter the path")
			return state, nil
		}
		state.input = nil
		restore := *input
		return state, state.command(func(ctx context.Context) tea.Msg {
			var path string
			var err error
			if aware, ok := state.options.Workspace.(ChannelVersionExportWorkspace); ok {
				path, err = aware.ExportModuleVersionChannel(ctx, input.name, input.aux, input.channel, text)
			} else {
				path, err = exporter.ExportModuleVersion(ctx, input.name, input.aux, text)
			}
			return moduleManagementActionMsg{module: input.name, action: "export", detail: state.t("Saved: %s", path), input: &restore, err: err}
		})
	}
	return state, nil
}

var providerFields = []struct {
	name   string
	secret bool
}{
	{"Name", false}, {"Type: openai, anthropic or ollama", false}, {"Address of the API", false},
	{"Model", false}, {"API key; an empty line keeps the saved one", true},
	{"Extra headers as JSON; an empty line keeps the saved ones", true},
	{"Most tokens in an answer, 0 for the provider's own limit", false}, {"Time limit in seconds, 0 for none", false},
}

func (state model) handleProviderFormKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	form := state.providerForm
	if state.input == nil {
		field := providerFields[form.step]
		state.input = &inputState{kind: inputAuthor, title: state.providerFieldTitle(form.provider, form.step), value: []rune(providerFieldValue(form.provider, form.step)), secret: field.secret}
		return state, nil
	}
	// Provider forms reuse the editor but commit each field locally.
	switch key.String() {
	case "esc", "ctrl+c":
		state.input, state.providerForm = nil, nil
		return state, nil
	case "enter":
		if err := setProviderField(&form.provider, form.step, strings.TrimSpace(string(state.input.value))); err != nil {
			state.input.errorText = err.Error()
			return state, nil
		}
		state.input = nil
		form.step++
		if form.step >= len(providerFields) {
			state.providerForm = nil
			workspace, provider := state.options.Workspace, form.provider
			return state, state.command(func(ctx context.Context) tea.Msg {
				saved, err := workspace.SaveProvider(ctx, provider)
				return providerMsg{provider: saved, err: err}
			})
		}
		next := providerFields[form.step]
		state.input = &inputState{
			kind: inputAuthor, title: state.providerFieldTitle(form.provider, form.step),
			value: []rune(providerFieldValue(form.provider, form.step)), secret: next.secret,
		}
	default:
		state.input.edit(key)
	}
	state.providerForm = form
	return state, nil
}

func providerFieldValue(provider Provider, step int) string {
	switch step {
	case 0:
		return provider.Name
	case 1:
		return provider.Type
	case 2:
		return provider.BaseURL
	case 3:
		return provider.Model
	case 6:
		return strconv.Itoa(provider.MaxTokens)
	case 7:
		return strconv.Itoa(provider.TimeoutSeconds)
	default:
		return ""
	}
}

func setProviderField(provider *Provider, step int, text string) error {
	switch step {
	case 0:
		provider.Name = text
	case 1:
		provider.Type = strings.ToLower(strings.TrimSpace(text))
		if provider.Type != "openai" && provider.Type != "anthropic" && provider.Type != "ollama" {
			return fmt.Errorf("provider type must be openai, anthropic, or ollama")
		}
	case 2:
		provider.BaseURL = text
	case 3:
		provider.Model = text
	case 4:
		provider.APIKey = text
	case 5:
		headers, err := parseExtraHeaders(text)
		if err != nil {
			return err
		}
		provider.ExtraHeaders = headers
	case 6:
		value, err := strconv.Atoi(text)
		if err != nil {
			return fmt.Errorf("max tokens must be a number")
		}
		provider.MaxTokens = value
	case 7:
		value, err := strconv.Atoi(text)
		if err != nil {
			return fmt.Errorf("timeout must be a number")
		}
		provider.TimeoutSeconds = value
	}
	return nil
}

func (state model) providerFieldTitle(provider Provider, step int) string {
	title := state.t(providerFields[step].name)
	if step == 5 && len(provider.HeaderKeys) > 0 {
		title += "; " + state.t("saved: %s", strings.Join(provider.HeaderKeys, ", "))
	}
	return title
}

func parseExtraHeaders(text string) (map[string]string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if len(text) > 64*1024 {
		return nil, fmt.Errorf("extra headers JSON is too large")
	}
	var headers map[string]string
	decoder := json.NewDecoder(strings.NewReader(text))
	if err := decoder.Decode(&headers); err != nil {
		return nil, fmt.Errorf("invalid extra headers JSON: %w", err)
	}
	if headers == nil {
		return nil, fmt.Errorf("extra headers must be a JSON object")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("extra headers must contain exactly one JSON object")
	}
	if len(headers) > 64 {
		return nil, fmt.Errorf("extra headers are limited to 64 fields")
	}
	for name, value := range headers {
		if !validHeaderName(name) {
			return nil, fmt.Errorf("invalid extra header name %q", name)
		}
		if len(value) > 8192 || containsUnsafeHeaderValue(value) {
			return nil, fmt.Errorf("invalid value for extra header %q", name)
		}
	}
	return headers, nil
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 256 {
		return false
	}
	for _, char := range []byte(name) {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", rune(char)) {
			continue
		}
		return false
	}
	return true
}

func containsUnsafeHeaderValue(value string) bool {
	for _, char := range []byte(value) {
		if char == '\t' || char >= 0x20 && char != 0x7f {
			continue
		}
		return true
	}
	return false
}
