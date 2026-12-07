// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import "encoding/json"

// LMStudioNativeMetadata is the deliberately small, evidence-only projection
// of LM Studio's native /api/v1/models response. LoadedContext is zero when
// the response does not prove a positive context for the configured route.
// It never falls back to a model's theoretical max_context_length.
type LMStudioNativeMetadata struct {
	Recognized            bool
	SupportsReasoningOff  bool
	SupportsVision        *bool
	LoadedContext         int
	LoadedContextRelation string
}

type lmStudioModelsResponse struct {
	Models []lmStudioModel `json:"models"`
}

type lmStudioModel struct {
	Type            string                   `json:"type"`
	Key             string                   `json:"key"`
	Capabilities    lmStudioCapabilities     `json:"capabilities"`
	LoadedInstances []lmStudioLoadedInstance `json:"loaded_instances"`
}

type lmStudioCapabilities struct {
	Reasoning lmStudioReasoning `json:"reasoning"`
	Vision    *bool             `json:"vision"`
}

type lmStudioReasoning struct {
	AllowedOptions []string `json:"allowed_options"`
}

type lmStudioLoadedInstance struct {
	ID     string               `json:"id"`
	Config lmStudioLoadedConfig `json:"config"`
}

type lmStudioLoadedConfig struct {
	ContextLength int `json:"context_length"`
}

// ParseLMStudioNativeMetadata parses only the documented native models shape.
// A configured ID first matches an exact LLM key. Otherwise it may match one
// unique exact loaded-instance alias. Ambiguous records, non-LLM records and
// malformed JSON return the zero value rather than guessing a capability.
func ParseLMStudioNativeMetadata(raw []byte, configuredModelID string) LMStudioNativeMetadata {
	if configuredModelID == "" {
		return LMStudioNativeMetadata{}
	}
	var response lmStudioModelsResponse
	if err := json.Unmarshal(raw, &response); err != nil || response.Models == nil {
		return LMStudioNativeMetadata{}
	}

	keyMatches := make([]lmStudioModel, 0, 1)
	for _, model := range response.Models {
		if model.Type == "llm" && model.Key == configuredModelID {
			keyMatches = append(keyMatches, model)
		}
	}
	if len(keyMatches) == 1 {
		model := keyMatches[0]
		loadedContext, relation := lmStudioLoadedContext(model.LoadedInstances)
		return LMStudioNativeMetadata{
			Recognized:            true,
			SupportsReasoningOff:  lmStudioAdvertisesReasoningOff(model),
			SupportsVision:        model.Capabilities.Vision,
			LoadedContext:         loadedContext,
			LoadedContextRelation: relation,
		}
	}
	// More than one exact key is not a reliable route; do not use a possibly
	// stale duplicate's capability or capacity.
	if len(keyMatches) > 1 {
		return LMStudioNativeMetadata{}
	}

	type aliasMatch struct {
		model    lmStudioModel
		instance lmStudioLoadedInstance
	}
	aliases := make([]aliasMatch, 0, 1)
	for _, model := range response.Models {
		if model.Type != "llm" {
			continue
		}
		for _, instance := range model.LoadedInstances {
			if instance.ID == configuredModelID {
				aliases = append(aliases, aliasMatch{model: model, instance: instance})
			}
		}
	}
	if len(aliases) != 1 {
		return LMStudioNativeMetadata{}
	}
	match := aliases[0]
	return LMStudioNativeMetadata{
		Recognized:            true,
		SupportsReasoningOff:  lmStudioAdvertisesReasoningOff(match.model),
		SupportsVision:        match.model.Capabilities.Vision,
		LoadedContext:         lmStudioPositiveContext(match.instance.Config.ContextLength),
		LoadedContextRelation: "exact",
	}
}

func lmStudioAdvertisesReasoningOff(model lmStudioModel) bool {
	for _, option := range model.Capabilities.Reasoning.AllowedOptions {
		if option == "off" {
			return true
		}
	}
	return false
}

// lmStudioLoadedContext requires a usable value for every selected loaded
// instance. Differing windows yield only their guaranteed lower bound; picking
// one larger value could silently overstate the capacity of the routed worker.
func lmStudioLoadedContext(instances []lmStudioLoadedInstance) (int, string) {
	if len(instances) == 0 {
		return 0, ""
	}
	minimum := 0
	maximum := 0
	for _, instance := range instances {
		context := lmStudioPositiveContext(instance.Config.ContextLength)
		if context == 0 {
			return 0, ""
		}
		if minimum == 0 || context < minimum {
			minimum = context
		}
		if context > maximum {
			maximum = context
		}
	}
	if minimum == maximum {
		return minimum, "exact"
	}
	return minimum, "lower_bound"
}

func lmStudioPositiveContext(value int) int {
	if value <= 0 {
		return 0
	}
	return value
}
