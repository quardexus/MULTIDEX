// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/acp"
)

// ModelEffortOptions describes picker choices for the selected model. Unknown
// means discovery did not establish any choices, not that thinking is disabled.
type ModelEffortOptions struct {
	Model   string                  `json:"model,omitempty"`
	Source  string                  `json:"source"`
	Options []agentkit.EffortOption `json:"options"`
	Error   string                  `json:"error,omitempty"`
}

type ProviderModelCatalog struct {
	Models        []string           `json:"models"`
	SelectedModel string             `json:"selected_model"`
	ModelDetails  []agentkit.Model   `json:"model_details,omitempty"`
	Effort        ModelEffortOptions `json:"effort"`
}

func (s *Registry) cliModelInstallation(ctx context.Context, id string) (agentkit.Installation, error) {
	for _, a := range s.cliAgents(ctx) {
		if a.ID != id {
			continue
		}
		if !a.Detected {
			return agentkit.Installation{}, agentkit.ErrAgentNotDetected
		}
		if !a.Supported || (!agentkit.SupportsModelDiscovery(a.Kind) && a.Protocol != agentkit.ProtocolACP) {
			return agentkit.Installation{}, agentkit.ErrNotSupported
		}
		return agentkit.Installation{
			ID: a.ID, Kind: a.Kind, DisplayName: a.Name, Surface: a.Surface,
			Protocol: a.Protocol, Path: a.Path, Version: a.Version, Detected: a.Detected,
			Args: a.Args, Env: a.Env,
		}, nil
	}
	return agentkit.Installation{}, agentkit.ErrAgentNotDetected
}

// cliModelLoad picks the cache policy: admission and continuations need fresh
// facts; the picker may show a stale catalog while it refreshes.
func (s *Registry) cliModelLoad(preview bool) func(context.Context, cliModelKey, func(context.Context) (agentkit.ModelCatalog, error)) (agentkit.ModelCatalog, error) {
	if preview {
		return s.cliModels.preview
	}
	return s.cliModels.load
}

func (s *Registry) listCLIModelCatalog(ctx context.Context, id string, preview bool) (agentkit.ModelCatalog, agentkit.Kind, error) {
	installation, err := s.cliModelInstallation(ctx, id)
	if err != nil {
		return agentkit.ModelCatalog{}, installation.Kind, err
	}
	listModels := s.deps.CLIModelCatalog
	if listModels == nil {
		if installation.Protocol == agentkit.ProtocolACP {
			listModels = func(ctx context.Context, inst agentkit.Installation) (agentkit.ModelCatalog, error) {
				return (acp.Driver{ClientInfo: acp.ClientInfo{Name: "multidex", Version: "1.0"}}).ListModels(ctx, inst, s.deps.WorkDir)
			}
		} else {
			listModels = agentkit.ListModels
		}
	}
	catalog, err := s.cliModelLoad(preview)(ctx, cliModelKey{installation: toCLIModelInstallationKey(installation)}, func(ctx context.Context) (agentkit.ModelCatalog, error) {
		return listModels(ctx, installation)
	})
	return catalog, installation.Kind, err
}

func (s *Registry) describeCLIModel(ctx context.Context, id, model string, preview bool) (agentkit.Model, error) {
	installation, err := s.cliModelInstallation(ctx, id)
	if err != nil {
		return agentkit.Model{}, err
	}
	describe := s.deps.CLIModelDetails
	if describe == nil {
		describe = agentkit.DescribeModel
	}
	catalog, err := s.cliModelLoad(preview)(ctx, cliModelKey{installation: toCLIModelInstallationKey(installation), model: model, details: true}, func(ctx context.Context) (agentkit.ModelCatalog, error) {
		selected, err := describe(ctx, installation, model)
		if err != nil {
			return agentkit.ModelCatalog{}, err
		}
		if selected.ID == "" {
			return agentkit.ModelCatalog{}, agentkit.ErrModelDiscoveryUnavailable
		}
		return agentkit.ModelCatalog{Models: []agentkit.Model{selected}}, nil
	})
	if err != nil {
		return agentkit.Model{}, err
	}
	return catalog.Models[0], nil
}

// DescribeModels is opt-in read-only discovery. Native catalogs never start a
// turn; HTTP capability probes never load a model or submit generation input.
// Its native facts are fresh: effort admission validates against them.
func (s *Registry) DescribeModels(ctx context.Context, providerID, model string) (ProviderModelCatalog, error) {
	return s.describeModels(ctx, providerID, model, false)
}

// DescribeModelsPreview is DescribeModels for the model picker: a native CLI
// catalog may be served stale (bounded by cliModelMaxStale) while it refreshes
// in the background, so reopening the picker never waits for the CLI.
func (s *Registry) DescribeModelsPreview(ctx context.Context, providerID, model string) (ProviderModelCatalog, error) {
	return s.describeModels(ctx, providerID, model, true)
}

// ListModelsPreview is ListModels for the model picker, with the same native
// catalog policy as DescribeModelsPreview.
func (s *Registry) ListModelsPreview(ctx context.Context, providerID string) ([]string, error) {
	if id, ok := strings.CutPrefix(providerID, "cli:"); ok {
		catalog, _, err := s.listCLIModelCatalog(ctx, id, true)
		if err != nil {
			return nil, err
		}
		return cliModelNames(catalog), nil
	}
	return s.ListModels(ctx, providerID)
}

func (s *Registry) describeModels(ctx context.Context, providerID, model string, preview bool) (ProviderModelCatalog, error) {
	result := ProviderModelCatalog{Models: []string{}, SelectedModel: model, Effort: ModelEffortOptions{Model: model, Source: "unknown", Options: []agentkit.EffortOption{}}}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if IsDeviceProvider(providerID) {
		return s.deviceCatalog(ctx, providerID, model)
	}
	if id, ok := strings.CutPrefix(providerID, "cli:"); ok {
		catalog, kind, err := s.listCLIModelCatalog(ctx, id, preview)
		if err != nil {
			return result, err
		}
		// AGY's model list contains names, not effort capabilities. Its read-only
		// model/effort reports resolve the native default and selected aliases.
		// Never turn the transport's flag enum into a model capability claim.
		selected := selectedCLIModel(catalog.Models, model)
		if kind == agentkit.KindAgyCLI && (selected == nil || !hasCLIModelEfforts(*selected)) {
			detail, detailErr := s.describeCLIModel(ctx, id, model, preview)
			if detailErr != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				result.Effort.Error = "Effort capabilities are unavailable for the selected model"
			} else {
				detail.Default = model == ""
				found := false
				for i := range catalog.Models {
					if model == "" {
						catalog.Models[i].Default = false
					}
					if catalog.Models[i].ID == detail.ID {
						catalog.Models[i], found = detail, true
					}
				}
				if !found {
					catalog.Models = append(catalog.Models, detail)
				}
				selected = &detail
			}
		}
		isACP := catalog.Source == "acp"
		result.ModelDetails = make([]agentkit.Model, 0, len(catalog.Models))
		for _, item := range catalog.Models {
			declared := item
			advertised := item.SupportedEfforts
			item.SupportedEfforts = nil
			for _, option := range advertised {
				if len(option.ID) <= 32 && (isACP || agentkit.ValidateModelEffort(kind, declared, option.ID) == nil) {
					item.SupportedEfforts = append(item.SupportedEfforts, option)
				}
			}
			if len(advertised) > 0 && len(item.SupportedEfforts) == 0 {
				supported := false
				item.SupportsEffort = &supported
			}
			result.ModelDetails = append(result.ModelDetails, item)
		}
		for i := range result.ModelDetails {
			item := &result.ModelDetails[i]
			result.Models = append(result.Models, item.ID)
			if selected != nil && item.ID == selected.ID {
				selected = item
			}
		}
		if selected != nil {
			result.Effort.Model = selected.ID
			if selected.SupportsEffort != nil && !*selected.SupportsEffort {
				result.Effort.Source = "model"
				return result, nil
			}
			if len(selected.SupportedEfforts) > 0 {
				result.Effort.Source = "model"
				for _, option := range selected.SupportedEfforts {
					if isACP || agentkit.ValidateModelEffort(kind, *selected, option.ID) == nil {
						result.Effort.Options = append(result.Effort.Options, option)
					}
				}
				return result, nil
			}
		}
		if !isACP && !agentkit.SupportsEffort(kind) {
			result.Effort.Source = "unsupported"
		}
		return result, nil
	}
	models, err := s.ListModels(ctx, providerID)
	if err != nil {
		return result, err
	}
	result.Models = models
	if id, ok := strings.CutPrefix(providerID, "api:"); ok && model == "" {
		if cfg, found := s.store.Get(id); found && cfg.Model == "" {
			return result, nil
		}
	}
	// Avoid a second model-list request when the local adapter resolves its
	// normal implicit default. Configured APIs keep their configured default.
	if model == "" && strings.HasPrefix(providerID, "local:") {
		model = pickChatModel(models)
	}
	provider, err := s.Resolve(ctx, providerID, model)
	if err != nil {
		return result, err
	}
	result.Effort = s.describeProviderEfforts(ctx, provider, model)
	return result, ctx.Err()
}

func hasCLIModelEfforts(model agentkit.Model) bool {
	return model.SupportsEffort != nil && !*model.SupportsEffort || len(model.SupportedEfforts) > 0
}

// An empty request means the CLI's default, never the first catalog entry.
// Conflicting defaults are not enough evidence to advertise or validate effort.
func selectedCLIModel(models []agentkit.Model, requested string) *agentkit.Model {
	var selected *agentkit.Model
	for i := range models {
		item := &models[i]
		if requested != "" && item.ID == requested || requested == "" && item.Default {
			if selected != nil {
				return nil
			}
			selected = item
		}
	}
	return selected
}

func namedEffortOptions(levels []string) []agentkit.EffortOption {
	options := make([]agentkit.EffortOption, 0, len(levels))
	seen := make(map[string]bool)
	for _, level := range levels {
		if level != "" && len(level) <= 32 && !seen[level] {
			options = append(options, agentkit.EffortOption{ID: level})
			seen[level] = true
		}
	}
	return options
}

func (s *Registry) describeProviderEfforts(ctx context.Context, provider ChatProvider, model string) ModelEffortOptions {
	result := ModelEffortOptions{Model: model, Source: "unsupported", Options: []agentkit.EffortOption{}}
	var cfg ProviderConfig
	var dialect string
	switch p := provider.(type) {
	case *anthropicProvider:
		cfg, dialect = p.cfg, "anthropic"
	case *openAIProvider:
		cfg, dialect = p.cfg, openAIEffortDialect(p.cfg.BaseURL)
		if dialect == "openai" || dialect == "gemini" {
			result.Model, result.Source = p.cfg.Model, "unknown"
			if levels := documentedModelEfforts(dialect, p.cfg.Model); len(levels) > 0 {
				result.Source = "documented"
				result.Options = namedEffortOptions(levels)
			}
			return result
		}
		if dialect != "openrouter" {
			return result
		}
	case *ollamaProvider:
		cfg, dialect = p.cfg, "ollama"
	default:
		return result
	}
	result.Model = cfg.Model
	raw, err := s.readEffortMetadata(ctx, cfg, dialect)
	if dialect == "anthropic" {
		if levels, known := anthropicModelEfforts(raw); err == nil && known {
			result.Source, result.Options = "model", namedEffortOptions(levels)
			return result
		}
		if isOfficialAnthropicEffortEndpoint(cfg.BaseURL) {
			if levels := documentedModelEfforts(dialect, cfg.Model); len(levels) > 0 {
				result.Source, result.Options = "documented", namedEffortOptions(levels)
				return result
			}
		}
		result.Source = "unknown"
		if err != nil {
			result.Error = "Effort capabilities are unavailable for the selected model"
		}
		return result
	}
	if err != nil {
		result.Source, result.Error = "unknown", "Effort capabilities are unavailable for the selected model"
		return result
	}
	result.Source = "model"
	if dialect == "openrouter" {
		for _, level := range effortLevelsForDialect(dialect) {
			if openRouterAcceptsEffort(raw, cfg.Model, level) {
				result.Options = append(result.Options, agentkit.EffortOption{ID: level})
			}
		}
		return result
	}
	var response struct {
		Thinking struct {
			Values []json.RawMessage `json:"values"`
		} `json:"thinking"`
	}
	if json.Unmarshal(raw, &response) == nil {
		var levels []string
		for _, value := range response.Thinking.Values {
			var level string
			if json.Unmarshal(value, &level) == nil && ollamaAcceptsEffort(raw, level) {
				levels = append(levels, level)
			}
		}
		result.Options = namedEffortOptions(levels)
	}
	return result
}
