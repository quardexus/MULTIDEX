// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"errors"
	"fmt"
	"strings"
)

// ErrBuiltinUnavailable matches every BuiltinUnavailableError (errors.Is).
var ErrBuiltinUnavailable = errors.New("built-in model unavailable")

// Why the engine page could not serve a built-in model call.
const (
	// This Multidex build carries no built-in engine at all.
	BuiltinUnavailableNoEngine = "engine_absent"
	// The engine page is not connected: never started, closed, crashed or
	// replaced by a newer page.
	BuiltinUnavailableNotConnected = "engine_not_connected"
	// The engine page disconnected while the call was in progress.
	BuiltinUnavailableDisconnected = "engine_disconnected"
)

// BuiltinUnavailableError refuses or ends a built-in (builtin:*) model call
// because the engine page that Multidex starts and owns cannot serve it.
// Built-in models run only in that page, so the call is never handed to
// another endpoint. In particular 127.0.0.1:1234, the port of the retired
// bonsai-local-api bridge, is the default port of LM Studio and of other
// OpenAI-compatible servers: a conversation must never reach them unless the
// user configured them as a provider.
//
// The error names the model. It is retryable while the engine exists: the
// same call can succeed once the engine runs and the model is loaded again.
type BuiltinUnavailableError struct {
	Provider string // the requested route, e.g. "builtin:q1"
	Model    string // the build's display name, e.g. "Bonsai 27B Q1"
	Reason   string // one of the BuiltinUnavailable* reasons
	Cause    error  // the engine host condition, if any
}

// Error keeps a fixed, machine-readable head ("builtin_unavailable:" and the
// quoted model name): the chat shows a translated message from it.
func (e *BuiltinUnavailableError) Error() string {
	model := e.Model
	if model == "" {
		model = e.Provider
	}
	why, next := "its engine page is not connected", "Start the built-in engine, load the model and retry"
	switch e.Reason {
	case BuiltinUnavailableNoEngine:
		why, next = "this Multidex build has no built-in engine", "Choose another model"
	case BuiltinUnavailableDisconnected:
		why = "its engine page disconnected during the request"
	}
	return fmt.Sprintf("builtin_unavailable: model=%q provider=%s; built-in model %s is unavailable because %s. The request was not sent to any other endpoint. %s",
		model, e.Provider, model, why, next)
}

func (e *BuiltinUnavailableError) Unwrap() error { return e.Cause }

func (e *BuiltinUnavailableError) Is(target error) bool { return target == ErrBuiltinUnavailable }

// Retryable reports whether the same call can succeed later without another
// route: the engine exists and only has to run with the model loaded.
func (e *BuiltinUnavailableError) Retryable() bool { return e.Reason != BuiltinUnavailableNoEngine }

// BuiltinUnavailableFromError returns the refusal only when it is the sole
// cause: a joined cleanup or storage failure keeps its ordinary presentation.
func BuiltinUnavailableFromError(err error) *BuiltinUnavailableError {
	for depth := 0; err != nil && depth < 64; depth++ {
		if unavailable, ok := err.(*BuiltinUnavailableError); ok {
			return unavailable
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) != 1 {
				return nil
			}
			err = causes[0]
			continue
		}
		err = errors.Unwrap(err)
	}
	return nil
}

func newBuiltinUnavailable(host *BuiltinHost, providerID, reason string, cause error) *BuiltinUnavailableError {
	return &BuiltinUnavailableError{Provider: providerID, Model: builtinRouteModelName(host, providerID), Reason: reason, Cause: cause}
}

// builtinRouteModelName names the build a builtin: route asks for, as the
// model picker shows it. Without an engine only the legacy entry has a name.
func builtinRouteModelName(host *BuiltinHost, providerID string) string {
	id := strings.TrimPrefix(providerID, "builtin:")
	if host != nil {
		if variant, ok := host.ResolveRequestedVariantID(id); ok {
			return host.variant(variant).Label
		}
	}
	if id == "" || id == builtinID {
		return builtinName
	}
	return providerID
}
