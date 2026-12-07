// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sync"
)

// Dispatch is a host-visible attempt recorded synchronously before its effect.
// Data has a transport-specific JSON schema; it contains no authentication
// headers or environment. A record proves neither provider acceptance nor the
// native CLI/GUI's unobservable downstream model requests.
type Dispatch struct {
	Transport string          `json:"transport"`
	Data      json.RawMessage `json:"data"`
	Capacity  *CallCapacity   `json:"capacity,omitempty"`
}

type dispatchReporter interface {
	setDispatchSink(func(Dispatch) error)
}

type capacityReporter interface {
	resetCallCapacity()
	callCapacity() *CallCapacity
}

// Each resolved adapter owns its sink, never the shared native engine.
type dispatchRecorder struct {
	dispatchMu   sync.RWMutex
	dispatchSink func(Dispatch) error
	capacity     *CallCapacity
}

func (r *dispatchRecorder) setDispatchSink(sink func(Dispatch) error) {
	r.dispatchMu.Lock()
	r.dispatchSink = sink
	r.dispatchMu.Unlock()
}
func (r *dispatchRecorder) getDispatchSink() func(Dispatch) error {
	r.dispatchMu.RLock()
	defer r.dispatchMu.RUnlock()
	return r.dispatchSink
}
func (r *dispatchRecorder) resetCallCapacity() {
	r.dispatchMu.Lock()
	r.capacity = nil
	r.dispatchMu.Unlock()
}
func (r *dispatchRecorder) setCallCapacity(capacity *CallCapacity) {
	r.dispatchMu.Lock()
	r.capacity = cloneCallCapacity(capacity)
	r.dispatchMu.Unlock()
}
func (r *dispatchRecorder) callCapacity() *CallCapacity {
	r.dispatchMu.RLock()
	defer r.dispatchMu.RUnlock()
	return cloneCallCapacity(r.capacity)
}
func (r *dispatchRecorder) recordDispatch(ctx context.Context, transport string, data interface{}) error {
	return r.recordDispatchWithCapacity(ctx, transport, data, nil)
}
func (r *dispatchRecorder) recordDispatchWithCapacity(ctx context.Context, transport string, data interface{}, capacity *CallCapacity) error {
	r.setCallCapacity(capacity)
	return recordDispatchWithCapacity(ctx, r.getDispatchSink(), transport, data, capacity)
}

// Identity, rather than storage error wording, excludes every inference retry.
type dispatchRecordError struct{ cause error }

func (e *dispatchRecordError) Error() string {
	return fmt.Sprintf("record provider dispatch: %v", e.cause)
}
func (e *dispatchRecordError) Unwrap() error { return e.cause }
func isDispatchRecordError(err error) bool {
	var recordErr *dispatchRecordError
	return errors.As(err, &recordErr)
}
func recordDispatch(ctx context.Context, sink func(Dispatch) error, transport string, data interface{}) error {
	return recordDispatchWithCapacity(ctx, sink, transport, data, nil)
}

func recordDispatchWithCapacity(ctx context.Context, sink func(Dispatch) error, transport string, data interface{}, capacity *CallCapacity) error {
	if sink == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return &dispatchRecordError{err}
	}
	if err = sink(Dispatch{Transport: transport, Data: raw, Capacity: cloneCallCapacity(capacity)}); err != nil {
		return &dispatchRecordError{err}
	}
	return ctx.Err()
}

func (r *dispatchRecorder) recordHTTPDispatch(req *http.Request, body []byte, capacity *CallCapacity) error {
	r.setCallCapacity(capacity)
	if r.getDispatchSink() == nil {
		return nil
	}
	safeURL := *req.URL
	safeURL.User, safeURL.RawQuery, safeURL.Fragment = nil, "", ""
	safeURL.ForceQuery = false
	return recordDispatchWithCapacity(req.Context(), r.getDispatchSink(), "http", struct {
		Method string `json:"method"`
		URL    string `json:"url"`
		Body   string `json:"body"`
	}{req.Method, safeURL.String(), string(body)}, capacity)
}

type dispatchInstructionFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (r *dispatchRecorder) recordCLIDispatch(ctx context.Context, agent string, cmd *exec.Cmd, stdin, instructionPath string, environment map[string]string, extraFiles ...string) error {
	if r.getDispatchSink() == nil {
		return nil
	}
	var files []dispatchInstructionFile
	for _, path := range append([]string{instructionPath}, extraFiles...) {
		if path == "" {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return &dispatchRecordError{err}
		}
		files = append(files, dispatchInstructionFile{path, string(content)})
	}
	return r.recordDispatch(ctx, "cli", struct {
		Agent                string                    `json:"agent"`
		Executable           string                    `json:"executable"`
		Args                 []string                  `json:"args"`
		Stdin                string                    `json:"stdin"`
		Cwd                  string                    `json:"cwd"`
		EnvironmentOverrides map[string]string         `json:"environment_overrides,omitempty"`
		InstructionFiles     []dispatchInstructionFile `json:"instruction_files,omitempty"`
	}{agent, cmd.Path, append([]string{}, cmd.Args[1:]...), stdin, cmd.Dir, environment, files})
}

type nativeDispatchKey struct{}

type nativeDispatchContextValue struct {
	sink     func(Dispatch) error
	capacity *CallCapacity
	recorder *dispatchRecorder
}

func (r *dispatchRecorder) nativeDispatchContext(ctx context.Context) context.Context {
	return r.nativeDispatchContextWithCapacity(ctx, r.callCapacity())
}
func (r *dispatchRecorder) nativeDispatchContextWithCapacity(ctx context.Context, capacity *CallCapacity) context.Context {
	return context.WithValue(ctx, nativeDispatchKey{}, nativeDispatchContextValue{
		sink: r.getDispatchSink(), capacity: cloneCallCapacity(capacity), recorder: r,
	})
}
func recordNativeDispatch(ctx context.Context, payload []byte) error {
	value, _ := ctx.Value(nativeDispatchKey{}).(nativeDispatchContextValue)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Commit facts at the same pre-send boundary as the native dispatch. A
	// failed admission or epoch check never reaches here and remains unknown.
	if value.recorder != nil {
		value.recorder.setCallCapacity(value.capacity)
	}
	return recordDispatchWithCapacity(ctx, value.sink, "native", struct {
		Body string `json:"body"`
	}{string(payload)}, value.capacity)
}

func cloneCallCapacity(capacity *CallCapacity) *CallCapacity {
	return capacity.Clone()
}

// Clone returns an independent capacity snapshot safe to retain across
// provider callbacks and archive writes.
func (capacity *CallCapacity) Clone() *CallCapacity {
	if capacity == nil {
		return nil
	}
	clone := *capacity
	if capacity.ContextWindow != nil {
		fact := *capacity.ContextWindow
		if fact.ObservedAtUnixMS != nil {
			value := *fact.ObservedAtUnixMS
			fact.ObservedAtUnixMS = &value
		}
		if fact.ValidUntilUnixMS != nil {
			value := *fact.ValidUntilUnixMS
			fact.ValidUntilUnixMS = &value
		}
		clone.ContextWindow = &fact
	}
	if capacity.OutputCap != nil {
		fact := *capacity.OutputCap
		if fact.ObservedAtUnixMS != nil {
			value := *fact.ObservedAtUnixMS
			fact.ObservedAtUnixMS = &value
		}
		if fact.ValidUntilUnixMS != nil {
			value := *fact.ValidUntilUnixMS
			fact.ValidUntilUnixMS = &value
		}
		clone.OutputCap = &fact
	}
	return &clone
}
