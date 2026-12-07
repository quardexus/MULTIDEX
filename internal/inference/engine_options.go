// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"errors"
	"log"
	"unicode/utf8"
)

// The reservation is an engine admission primitive, independent of any agent or benchmark flow.
var ErrEngineReservationBusy = errors.New("the built-in engine is reserved")
var ErrEngineReservationUnavailable = errors.New("the built-in engine reservation is no longer valid")

type generationSamplingOverride struct {
	temperature, topP float64
	topK              int
	seed              int64
	reservation       *engineReservation
}
type engineReservationCallContextKey struct{}

func engineReservationCall(ctx context.Context) (generationSamplingOverride, bool) {
	if ctx == nil {
		return generationSamplingOverride{}, false
	}
	v, ok := ctx.Value(engineReservationCallContextKey{}).(generationSamplingOverride)
	return v, ok
}
func samplingForProviderContext(ctx context.Context, providerID string, profile GenerationProfile) (float64, float64, int, int64) {
	if v, ok := engineReservationCall(ctx); ok && profile == ProfileChat {
		return v.temperature, v.topP, v.topK, v.seed
	}
	return profileSamplingForProvider(providerID, profile)
}

// TraceObserver observes lifecycle transitions; it receives no prompt or session state.
type TraceObserver func(category, message string, data map[string]interface{})
type flowTraceEmitter = TraceObserver
type providerTraceContextKey struct{}

func WithTraceObserver(ctx context.Context, observer TraceObserver) context.Context {
	return context.WithValue(ctx, providerTraceContextKey{}, observer)
}
func flowTraceEmitterFromContext(ctx context.Context) flowTraceEmitter {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(providerTraceContextKey{}).(TraceObserver)
	return v
}
func emitFlowTrace(emit flowTraceEmitter, category, message string, data map[string]interface{}) {
	if emit != nil {
		emit(category, message, data)
	}
}
func trace(_ string, category, message string, data map[string]interface{}) {
	log.Printf("inference: %s: %s %v", category, message, data)
}
func runeBoundaryBefore(s string, index int) int {
	if index >= len(s) {
		return len(s)
	}
	for index > 0 && !utf8.RuneStart(s[index]) {
		index--
	}
	return index
}
func withEngineReservation(ctx context.Context, reservation *engineReservation) context.Context {
	return context.WithValue(ctx, engineReservationCallContextKey{}, generationSamplingOverride{reservation: reservation})
}
