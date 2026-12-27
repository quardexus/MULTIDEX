// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/quardexus/agentkit"
)

// devicePrefix marks providers of the owner's other devices:
// "device:<contour>.<device>:<provider id on that device>".
const devicePrefix = "device:"

// IsDeviceProvider reports whether a provider lives on another device.
func IsDeviceProvider(id string) bool { return strings.HasPrefix(id, devicePrefix) }

// DeviceModels reaches the models of other devices.
type DeviceModels interface {
	CompleteOnDevice(ctx context.Context, provider string, request DeviceRequest, onDelta, onReasoning func(string)) (Result, error)
	DeviceCatalog(ctx context.Context, provider, model string) (ProviderModelCatalog, error)
}

// DeviceRequest is the part of a call that travels to another device. ID names
// one logical call: a repeated question after a lost connection carries it
// again and is not computed twice.
type DeviceRequest struct {
	ID           string            `json:"id"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model,omitempty"`
	Effort       string            `json:"effort,omitempty"`
	Profile      GenerationProfile `json:"profile,omitempty"`
	ManagedTools bool              `json:"managed_tools,omitempty"`
	ToolNames    []string          `json:"tool_names,omitempty"`
	System       string            `json:"system,omitempty"`
	Messages     []Message         `json:"messages"`
}

// LentRequest is the question of another device as a provider of this one gets
// it. A command line agent works in an empty folder of its own; Claude and Codex
// also start without their tools (see KeepsItsTools).
func LentRequest(request DeviceRequest) Request {
	out := Request{Provider: request.Provider, Model: request.Model, Effort: request.Effort, Profile: request.Profile,
		ManagedTools: request.ManagedTools, ToolNames: request.ToolNames, System: request.System, Messages: request.Messages}
	switch {
	case request.Provider == "cli:agy":
		out.CLIIsolation = CLIIsolationFreshStructured
	case strings.HasPrefix(request.Provider, "cli:"):
		out.CLIIsolation = CLIIsolationFreshNoTools
	}
	return out
}

// CanLend reports whether a provider can answer other devices.
func CanLend(provider string) bool {
	request := LentRequest(DeviceRequest{Provider: provider})
	return request.CLIIsolation == "" || validCLIIsolation(request)
}

// KeepsItsTools reports whether a lent agent can still read files or run
// commands as the user of this computer. It may answer only a device that this
// one acts for anyway.
func KeepsItsTools(provider string) bool {
	return strings.HasPrefix(provider, "cli:") && provider != "cli:claude" && provider != "cli:codex"
}

// SetDeviceModels connects or, with nil, disconnects the other devices.
func (r *Registry) SetDeviceModels(models DeviceModels) {
	if models == nil {
		r.devices.Store(nil)
		return
	}
	r.devices.Store(&models)
}

func (r *Registry) deviceModels() (DeviceModels, error) {
	if models := r.devices.Load(); models != nil {
		return *models, nil
	}
	return nil, errors.New("models of other devices are available only while Plexus is on")
}

func (r *Registry) completeOnDevice(ctx context.Context, request Request) (Result, error) {
	models, err := r.deviceModels()
	if err != nil {
		return Result{}, err
	}
	if len(messageAttachments(request.Messages)) != 0 {
		return Result{}, unsupportedAttachments("another device", "files stay on the device they were added on")
	}
	if request.Native != nil || request.CLIIsolation != "" || request.StructuredOutput != nil {
		return Result{}, fmt.Errorf("provider %q does not support native sessions, isolation or structured output", request.Provider)
	}
	if err := recordDispatch(ctx, request.OnDispatch, "opaque", map[string]string{
		"reason": "the model runs on another device", "scope": "caller input only",
	}); err != nil {
		return Result{}, err
	}
	if request.OnMode != nil {
		request.OnMode("")
	}
	nothing := func(string) {}
	if request.OnDelta == nil {
		request.OnDelta = nothing
	}
	if request.OnReasoning == nil {
		request.OnReasoning = nothing
	}
	started := time.Now()
	result, err := models.CompleteOnDevice(ctx, request.Provider, DeviceRequest{Model: request.Model, Effort: request.Effort, Profile: request.Profile,
		ManagedTools: request.ManagedTools, ToolNames: request.ToolNames, System: request.System, Messages: request.Messages}, request.OnDelta, request.OnReasoning)
	result.DurationMS = time.Since(started).Milliseconds()
	return result, err
}

// deviceProvider stands for a model of another device where only a name and
// the checks that need no call are wanted.
type deviceProvider struct {
	registry  *Registry
	id, model string
}

func (p *deviceProvider) Label() string { return p.id }

func (p *deviceProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	result, err := p.registry.completeOnDevice(ctx, Request{Provider: p.id, Model: p.model, System: system, Messages: msgs, OnDelta: onDelta})
	return result.Text, err
}

func (r *Registry) deviceCatalog(ctx context.Context, provider, model string) (ProviderModelCatalog, error) {
	empty := ProviderModelCatalog{Models: []string{}, SelectedModel: model, Effort: ModelEffortOptions{Model: model, Source: "unknown", Options: []agentkit.EffortOption{}}}
	models, err := r.deviceModels()
	if err != nil {
		return empty, err
	}
	catalog, err := models.DeviceCatalog(ctx, provider, model)
	if err != nil {
		return empty, err
	}
	return catalog, nil
}
