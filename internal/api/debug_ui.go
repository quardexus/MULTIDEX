// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

// debug_ui.go is the bounded selector-action bridge between the unauthenticated
// diagnostic port and an explicitly live Multidex browser shell. A window is
// eligible only while its /api/v1/events SSE request is connected. The broker
// serializes one action at a time per window, maps a small semantic vocabulary
// onto the existing app debug tools, and never evaluates arbitrary JavaScript.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	debugUIActionEvent        = "debug_ui_action"
	maxDebugUIWindows         = 32
	maxDebugUIQueuedPerWindow = 32
	maxDebugUIActions         = 512
	maxDebugUIRetiredActions  = 200000
	maxDebugUIActionList      = 100
	maxDebugUIActionBody      = 64 << 10
	maxDebugUIResultBody      = 128 << 10
	maxDebugUISelectorBytes   = 2 << 10
	maxDebugUIFillBytes       = 16 << 10
	maxDebugUITextBytes       = 4 << 10
	maxDebugUIScrollOffset    = 10 << 20
	debugUIActionTimeout      = 45 * time.Second
)

const (
	debugUIQueued    = "queued"
	debugUIRunning   = "running"
	debugUIDone      = "done"
	debugUIFailed    = "failed"
	debugUIAmbiguous = "ambiguous"
	debugUITimeout   = "timeout"
	debugUIUnknown   = "unknown"
)

const debugUIScopeShell = "shell"

var debugUIWindowIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
var debugUIActionIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
var debugUIStyleNameRE = regexp.MustCompile(`^[-A-Za-z0-9_]{1,64}$`)

type debugUIBroker struct {
	mu          sync.Mutex
	windows     map[string]*debugUIWindow
	sequences   map[string]uint64
	actions     map[string]*debugUIAction
	actionOrder []string
	retired     map[[sha256.Size]byte]bool // IDs of dropped records
	epoch       string
	nextConn    uint64
	publish     func(string, interface{})
	closed      bool
}

type debugUIWindow struct {
	ID          string
	Module      string
	NativeID    string
	Epoch       string
	Generation  uint64
	ConnectedAt time.Time
	Seq         uint64
	Inflight    string
	Queue       []string
}

type debugUIAction struct {
	ID              string
	WindowID        string
	GenerationEpoch string
	Generation      uint64
	Seq             uint64
	Scope           string
	Module          string
	Action          string
	Tool            string
	Args            map[string]interface{}
	Mutating        bool
	Status          string
	Result          interface{}
	Error           string
	CreatedAt       time.Time
	StartedAt       time.Time
	EndedAt         time.Time
	timeout         time.Duration
	timer           *time.Timer
	named           bool // the caller chose the ID
}

type debugUIWindowView struct {
	WindowID         string `json:"window_id"`
	Kind             string `json:"kind"`
	App              string `json:"app,omitempty"`
	NativeWindowID   string `json:"native_window_id,omitempty"`
	Live             bool   `json:"live"`
	GenerationEpoch  string `json:"generation_epoch"`
	Generation       uint64 `json:"generation"`
	ConnectedAt      string `json:"connected_at"`
	LastSequence     uint64 `json:"last_sequence"`
	Queued           int    `json:"queued"`
	InflightActionID string `json:"inflight_action_id,omitempty"`
}

type debugUIActionView struct {
	ActionID        string                 `json:"action_id"`
	WindowID        string                 `json:"window_id"`
	GenerationEpoch string                 `json:"generation_epoch"`
	Generation      uint64                 `json:"generation"`
	Seq             uint64                 `json:"seq"`
	Scope           string                 `json:"scope,omitempty"`
	Module          string                 `json:"module"`
	Action          string                 `json:"action"`
	Tool            string                 `json:"tool"`
	Args            map[string]interface{} `json:"args"`
	Mutating        bool                   `json:"mutating"`
	Status          string                 `json:"status"`
	Result          interface{}            `json:"result,omitempty"`
	Error           string                 `json:"error,omitempty"`
	CreatedAt       string                 `json:"created_at"`
	StartedAt       string                 `json:"started_at,omitempty"`
	EndedAt         string                 `json:"ended_at,omitempty"`
}

type debugUIActionDispatch struct {
	WindowID        string                 `json:"window_id"`
	GenerationEpoch string                 `json:"generation_epoch"`
	Generation      uint64                 `json:"generation"`
	Seq             uint64                 `json:"seq"`
	ActionID        string                 `json:"action_id"`
	Scope           string                 `json:"scope,omitempty"`
	Module          string                 `json:"module"`
	Action          string                 `json:"action"`
	Tool            string                 `json:"tool"`
	Args            map[string]interface{} `json:"args"`
}

type debugUIRequestError struct {
	Status  int
	Message string
}

func (e *debugUIRequestError) Error() string { return e.Message }

func newDebugUIBroker(publish func(string, interface{})) *debugUIBroker {
	return &debugUIBroker{
		windows:   map[string]*debugUIWindow{},
		sequences: map[string]uint64{},
		actions:   map[string]*debugUIAction{},
		epoch:     randomSessionID(),
		publish:   publish,
	}
}

func (s *Server) getDebugUIBroker() *debugUIBroker {
	s.debugUIMu.Lock()
	defer s.debugUIMu.Unlock()
	if s.debugUI == nil {
		s.debugUI = newDebugUIBroker(func(name string, payload interface{}) {
			s.bus.Publish(name, payload)
		})
	}
	return s.debugUI
}

func (s *Server) closeDebugUIBroker() {
	s.debugUIMu.Lock()
	broker := s.debugUI
	s.debugUI = nil
	s.debugUIMu.Unlock()
	if broker != nil {
		broker.close()
	}
}

func validDebugUIWindowID(id string) bool { return debugUIWindowIDRE.MatchString(id) }

func (b *debugUIBroker) registerWindow(id string) (uint64, debugUIWindowView, error) {
	return b.registerModuleWindow(id, "", "")
}

// Module and native identity come from the desktop registry, never from a
// caller-supplied app name. Reconnecting cannot turn a scoped child into a shell.
func (b *debugUIBroker) registerModuleWindow(id, module, nativeID string) (uint64, debugUIWindowView, error) {
	return b.registerModuleWindowReplacing(id, module, nativeID, "", 0)
}

func (b *debugUIBroker) registerModuleWindowReplacing(id, module, nativeID, replaceID string, replaceGeneration uint64) (uint64, debugUIWindowView, error) {
	now := time.Now().UTC()
	var terminal []debugUIActionView
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, debugUIWindowView{}, errors.New("debug UI broker is closed")
	}
	previous := b.windows[id]
	replaced := b.windows[replaceID]
	if replaceID == id || replaced == nil || replaced.Generation != replaceGeneration {
		replaced = nil
	}
	if previous != nil && (previous.Module != module || previous.NativeID != nativeID) {
		b.mu.Unlock()
		return 0, debugUIWindowView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI window scope cannot change on reconnect"}
	}
	if previous == nil {
		if len(b.windows)-boolInt(replaced != nil) >= maxDebugUIWindows {
			b.mu.Unlock()
			return 0, debugUIWindowView{}, fmt.Errorf("too many live debug UI windows (maximum %d)", maxDebugUIWindows)
		}
	} else {
		// EventSource reconnects reuse their ephemeral window id. Superseding the
		// generation is one atomic ownership transition: no old Promise/result
		// may remain attached to the successor connection.
		terminal = b.terminalizeWindowLocked(
			previous,
			"browser window reconnected before returning the action result",
			"browser window reconnected before the action was dispatched",
			now,
		)
	}
	if replaced != nil {
		delete(b.windows, replaceID)
		terminal = append(terminal, b.terminalizeWindowLocked(replaced,
			"native window document replaced before returning the action result",
			"native window document replaced before the action was dispatched", now)...)
	}
	window := &debugUIWindow{ID: id, Module: module, NativeID: nativeID, Epoch: b.epoch, Seq: b.sequences[id]}
	b.windows[id] = window
	b.nextConn++
	window.Generation = b.nextConn
	window.ConnectedAt = now
	generation := window.Generation
	view := debugUIWindowSnapshot(window)
	b.mu.Unlock()
	traceDebugUI(id, "window connected", map[string]interface{}{
		"generation": generation, "superseded_actions": len(terminal),
	})
	for _, action := range terminal {
		traceDebugUI(id, "action became terminal on reconnect", map[string]interface{}{
			"action_id": action.ActionID, "seq": action.Seq, "status": action.Status,
		})
	}
	return generation, view, nil
}

func (b *debugUIBroker) disconnectWindow(id string, generation uint64) {
	now := time.Now().UTC()
	var terminal []debugUIActionView
	b.mu.Lock()
	window := b.windows[id]
	if window == nil || window.Generation != generation {
		b.mu.Unlock()
		return // an older SSE defer must never evict its reconnect successor
	}
	delete(b.windows, id)
	terminal = b.terminalizeWindowLocked(
		window,
		"browser window disconnected before returning the action result",
		"browser window disconnected before the action was dispatched",
		now,
	)
	b.mu.Unlock()

	traceDebugUI(id, "window disconnected", map[string]interface{}{
		"generation": generation, "terminal_actions": len(terminal),
	})
	for _, action := range terminal {
		traceDebugUI(id, "action became terminal on disconnect", map[string]interface{}{
			"action_id": action.ActionID, "seq": action.Seq, "status": action.Status,
		})
	}
}

// terminalizeWindowLocked closes every action owned by one SSE generation.
// A running mutation is ambiguous because the DOM side effect may already
// have happened; a read and every never-dispatched action are simply unknown.
// A timed-out inflight action is already terminal and keeps that outcome.
func (b *debugUIBroker) terminalizeWindowLocked(window *debugUIWindow, inflightReason, queuedReason string, now time.Time) []debugUIActionView {
	terminal := make([]debugUIActionView, 0, len(window.Queue)+1)
	b.sequences[window.ID] = window.Seq
	if window.Inflight != "" {
		if action := b.actions[window.Inflight]; action != nil && action.Status == debugUIRunning {
			status := debugUIUnknown
			if action.Mutating {
				status = debugUIAmbiguous
			}
			b.finishActionLocked(action, status, nil, inflightReason, now)
			terminal = append(terminal, debugUIActionSnapshot(action, true))
		}
	}
	for _, actionID := range window.Queue {
		if action := b.actions[actionID]; action != nil && action.Status == debugUIQueued {
			b.finishActionLocked(action, debugUIUnknown, nil, queuedReason, now)
			terminal = append(terminal, debugUIActionSnapshot(action, true))
		}
	}
	window.Inflight = ""
	window.Queue = nil
	return terminal
}

func (b *debugUIBroker) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	for _, action := range b.actions {
		if action.timer != nil {
			action.timer.Stop()
			action.timer = nil
		}
	}
	b.windows = map[string]*debugUIWindow{}
	b.mu.Unlock()
}

func (b *debugUIBroker) isCurrentWindow(id string, generation uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	window := b.windows[id]
	return window != nil && window.Generation == generation
}

func debugUIWindowSnapshot(window *debugUIWindow) debugUIWindowView {
	kind := "shell"
	if window.NativeID != "" {
		kind = "module"
	}
	return debugUIWindowView{
		WindowID:         window.ID,
		Kind:             kind,
		App:              window.Module,
		NativeWindowID:   window.NativeID,
		Live:             true,
		GenerationEpoch:  window.Epoch,
		Generation:       window.Generation,
		ConnectedAt:      window.ConnectedAt.Format(time.RFC3339Nano),
		LastSequence:     window.Seq,
		Queued:           len(window.Queue),
		InflightActionID: window.Inflight,
	}
}

func debugUIActionSnapshot(action *debugUIAction, includeResult bool) debugUIActionView {
	view := debugUIActionView{
		ActionID: action.ID, WindowID: action.WindowID,
		GenerationEpoch: action.GenerationEpoch, Generation: action.Generation, Seq: action.Seq,
		Scope: action.Scope, Module: action.Module, Action: action.Action, Tool: action.Tool,
		Args: action.Args, Mutating: action.Mutating, Status: action.Status,
		Error: action.Error, CreatedAt: action.CreatedAt.Format(time.RFC3339Nano),
	}
	if includeResult {
		view.Result = action.Result
	}
	if !action.StartedAt.IsZero() {
		view.StartedAt = action.StartedAt.Format(time.RFC3339Nano)
	}
	if !action.EndedAt.IsZero() {
		view.EndedAt = action.EndedAt.Format(time.RFC3339Nano)
	}
	return view
}

func (b *debugUIBroker) listWindows() []debugUIWindowView {
	b.mu.Lock()
	views := make([]debugUIWindowView, 0, len(b.windows))
	for _, window := range b.windows {
		views = append(views, debugUIWindowSnapshot(window))
	}
	b.mu.Unlock()
	sort.Slice(views, func(i, j int) bool { return views[i].WindowID < views[j].WindowID })
	return views
}

func (b *debugUIBroker) listActions(windowID string) []debugUIActionView {
	b.mu.Lock()
	views := make([]debugUIActionView, 0, maxDebugUIActionList)
	for i := len(b.actionOrder) - 1; i >= 0 && len(views) < maxDebugUIActionList; i-- {
		action := b.actions[b.actionOrder[i]]
		if action == nil || (windowID != "" && action.WindowID != windowID) {
			continue
		}
		views = append(views, debugUIActionSnapshot(action, false))
	}
	b.mu.Unlock()
	return views
}

func (b *debugUIBroker) getAction(id string) (debugUIActionView, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	action := b.actions[id]
	if action == nil {
		return debugUIActionView{}, false
	}
	return debugUIActionSnapshot(action, true), true
}

func (b *debugUIBroker) cancelAction(id string) (debugUIActionView, error) {
	b.mu.Lock()
	action := b.actions[id]
	if action == nil {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusNotFound, Message: "unknown debug UI action"}
	}
	if debugUIActionTerminal(action.Status) {
		view := debugUIActionSnapshot(action, true)
		b.mu.Unlock()
		return view, nil // cancellation is idempotent after a terminal outcome
	}
	if action.Status == debugUIRunning {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{
			Status: http.StatusConflict, Message: "running debug UI actions cannot be cancelled safely",
		}
	}
	window := b.windows[action.WindowID]
	if window != nil {
		for index, queuedID := range window.Queue {
			if queuedID == action.ID {
				window.Queue = append(window.Queue[:index], window.Queue[index+1:]...)
				break
			}
		}
	}
	b.finishActionLocked(action, debugUIFailed, nil, "cancelled before dispatch", time.Now().UTC())
	view := debugUIActionSnapshot(action, true)
	b.mu.Unlock()
	traceDebugUI(action.WindowID, "queued action cancelled", map[string]interface{}{
		"action_id": action.ID, "seq": action.Seq,
	})
	return view, nil
}

func debugUIActionTerminal(status string) bool {
	switch status {
	case debugUIDone, debugUIFailed, debugUIAmbiguous, debugUITimeout, debugUIUnknown:
		return true
	default:
		return false
	}
}

func (b *debugUIBroker) enqueue(windowID, requestedID, module, actionName, tool string, args map[string]interface{}, mutating bool, timeout time.Duration) (debugUIActionView, error) {
	return b.enqueueScoped(windowID, requestedID, "", module, actionName, tool, args, mutating, timeout)
}

// debugUIWindowExpectation pins a new action to the shell observed by its caller.
// Nil keeps the established unpinned debug API behavior.
type debugUIWindowExpectation struct {
	Epoch      string `json:"generation_epoch"`
	Generation uint64 `json:"generation"`
}

func (expected *debugUIWindowExpectation) matches(epoch string, generation uint64) bool {
	return expected == nil || (expected.Epoch == epoch && expected.Generation == generation)
}

func (b *debugUIBroker) enqueueScoped(windowID, requestedID, scope, module, actionName, tool string, args map[string]interface{}, mutating bool, timeout time.Duration) (debugUIActionView, error) {
	return b.enqueueScopedExpected(windowID, requestedID, scope, module, actionName, tool, args, mutating, timeout, nil)
}

func (b *debugUIBroker) enqueueScopedExpected(windowID, requestedID, scope, module, actionName, tool string, args map[string]interface{}, mutating bool, timeout time.Duration, expected *debugUIWindowExpectation) (debugUIActionView, error) {
	if expected != nil && (expected.Epoch == "" || expected.Generation == 0) {
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusBadRequest, Message: "a complete expected window epoch and generation are required"}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusServiceUnavailable, Message: "debug UI broker is closed"}
	}
	if requestedID != "" {
		if existing := b.actions[requestedID]; existing != nil {
			exact := existing.WindowID == windowID && existing.Scope == scope && existing.Module == module && existing.Action == actionName &&
				existing.Tool == tool && existing.Mutating == mutating && reflect.DeepEqual(existing.Args, args) && expected.matches(existing.GenerationEpoch, existing.Generation)
			if !exact {
				b.mu.Unlock()
				return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI action id was already used for a different command"}
			}
			view := debugUIActionSnapshot(existing, true)
			b.mu.Unlock()
			return view, nil // idempotent retry: never enqueue or dispatch twice
		}
		if b.retired[sha256.Sum256([]byte(requestedID))] {
			b.mu.Unlock()
			return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI action id was already used and its result is no longer kept"}
		}
	}
	window := b.windows[windowID]
	if window == nil {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusNotFound, Message: "debug UI window is not connected"}
	}
	// Compare under the same lock as enqueue. An existing caller action ID was
	// reconciled above against its original binding, even after a reconnect.
	if !expected.matches(window.Epoch, window.Generation) {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI window changed before the action was accepted"}
	}
	if window.NativeID != "" && (scope != "" || module != window.Module) {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusForbidden, Message: "detached UI window only accepts actions for its own app"}
	}
	if len(window.Queue)+boolInt(window.Inflight != "") >= maxDebugUIQueuedPerWindow {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusTooManyRequests, Message: "debug UI window action queue is full"}
	}
	// Action IDs are lifetime idempotency keys: a finished record makes room, the
	// ID its caller chose stays refused.
	if len(b.actions) >= maxDebugUIActions && !b.retireActionLocked() {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusTooManyRequests, Message: "debug UI action history is full"}
	}
	window.Seq++
	b.sequences[windowID] = window.Seq
	actionID := requestedID
	if actionID == "" {
		actionID = randomSessionID()
		for b.actions[actionID] != nil {
			actionID = randomSessionID()
		}
	}
	record := &debugUIAction{
		ID: actionID, WindowID: windowID, GenerationEpoch: window.Epoch,
		Generation: window.Generation, Seq: window.Seq,
		Scope: scope, Module: module, Action: actionName, Tool: tool, Args: args,
		Mutating: mutating, Status: debugUIQueued, CreatedAt: time.Now().UTC(), timeout: timeout, named: requestedID != "",
	}
	b.actions[actionID] = record
	b.actionOrder = append(b.actionOrder, actionID)
	window.Queue = append(window.Queue, actionID)
	dispatch := b.dispatchNextLocked(window)
	view := debugUIActionSnapshot(record, true)
	b.mu.Unlock()

	trace := map[string]interface{}{
		"action_id": actionID, "seq": record.Seq, "module": module,
		"action": actionName, "status": view.Status, "mutating": mutating,
	}
	if scope != "" {
		trace["scope"] = scope
	}
	traceDebugUI(windowID, "action accepted", trace)
	b.publishDispatch(dispatch)
	return view, nil
}

// retireActionLocked drops the oldest finished record. One that timed out in the
// window that still holds it is not finished: its late answer must find it.
func (b *debugUIBroker) retireActionLocked() bool {
	for i, id := range b.actionOrder {
		action := b.actions[id]
		if action != nil {
			window := b.windows[action.WindowID]
			if !debugUIActionTerminal(action.Status) || window != nil && window.Inflight == id {
				continue
			}
			if action.named {
				if len(b.retired) >= maxDebugUIRetiredActions {
					return false
				}
				if b.retired == nil {
					b.retired = map[[sha256.Size]byte]bool{}
				}
				b.retired[sha256.Sum256([]byte(id))] = true
			}
			delete(b.actions, id)
		}
		b.actionOrder = slices.Delete(b.actionOrder, i, i+1)
		return true
	}
	return false
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func (b *debugUIBroker) dispatchNextLocked(window *debugUIWindow) *debugUIActionDispatch {
	if window == nil || window.Inflight != "" {
		return nil
	}
	for len(window.Queue) > 0 {
		actionID := window.Queue[0]
		window.Queue = window.Queue[1:]
		action := b.actions[actionID]
		if action == nil || action.Status != debugUIQueued {
			continue
		}
		now := time.Now().UTC()
		action.Status = debugUIRunning
		action.StartedAt = now
		window.Inflight = action.ID
		action.timer = time.AfterFunc(action.timeout, func() { b.timeoutAction(action.ID) })
		return &debugUIActionDispatch{
			WindowID: action.WindowID, GenerationEpoch: action.GenerationEpoch,
			Generation: action.Generation, Seq: action.Seq, ActionID: action.ID,
			Scope: action.Scope, Module: action.Module, Action: action.Action, Tool: action.Tool, Args: action.Args,
		}
	}
	return nil
}

func (b *debugUIBroker) publishDispatch(dispatch *debugUIActionDispatch) {
	if dispatch == nil {
		return
	}
	trace := map[string]interface{}{
		"action_id": dispatch.ActionID, "seq": dispatch.Seq,
		"module": dispatch.Module, "action": dispatch.Action,
	}
	if dispatch.Scope != "" {
		trace["scope"] = dispatch.Scope
	}
	traceDebugUI(dispatch.WindowID, "action dispatched", trace)
	b.publish(debugUIActionEvent, *dispatch)
}

func (b *debugUIBroker) finishActionLocked(action *debugUIAction, status string, result interface{}, message string, now time.Time) {
	if action.timer != nil {
		action.timer.Stop()
		action.timer = nil
	}
	action.Status = status
	action.Result = result
	action.Error = message
	action.EndedAt = now
}

func (b *debugUIBroker) timeoutAction(actionID string) {
	var view debugUIActionView
	b.mu.Lock()
	action := b.actions[actionID]
	if action == nil || action.Status != debugUIRunning {
		b.mu.Unlock()
		return
	}
	b.finishActionLocked(action, debugUITimeout, nil, "browser window did not return an action result before the deadline", time.Now().UTC())
	// The browser Promise may still be executing a mutating DOM operation.
	// Preserve strict FIFO ownership until that Promise reports late or its SSE
	// generation disconnects; timeout is an operator outcome, not cancellation.
	view = debugUIActionSnapshot(action, true)
	b.mu.Unlock()
	traceDebugUI(action.WindowID, "action timed out", map[string]interface{}{
		"action_id": view.ActionID, "seq": view.Seq, "mutating": view.Mutating,
	})
}

func (b *debugUIBroker) completeAction(actionID, windowID, generationEpoch string, generation, seq uint64, result debugToolResult, failureCode string) (debugUIActionView, error) {
	if encoded, err := json.Marshal(map[string]interface{}{"result": result, "code": failureCode}); err != nil || len(encoded) > maxDebugUIResultBody {
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusRequestEntityTooLarge, Message: "debug UI result exceeds the 128 KiB limit"}
	}
	var dispatch *debugUIActionDispatch
	b.mu.Lock()
	action := b.actions[actionID]
	if action == nil {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusNotFound, Message: "unknown debug UI action"}
	}
	if action.WindowID != windowID || action.GenerationEpoch != generationEpoch ||
		action.Generation != generation || action.Seq != seq {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI result does not match the action window, generation and sequence"}
	}
	if action.Status == debugUITimeout {
		// A late result acknowledges that the browser Promise is no longer
		// running. Keep the timeout immutable, but release the FIFO for the next
		// queued action. A reconnect/disconnect has already revoked ownership and
		// therefore still receives the conflict below.
		window := b.windows[windowID]
		if window != nil && window.Inflight == action.ID {
			window.Inflight = ""
			dispatch = b.dispatchNextLocked(window)
			view := debugUIActionSnapshot(action, true)
			b.mu.Unlock()
			traceDebugUI(windowID, "late action result acknowledged", map[string]interface{}{
				"action_id": actionID, "seq": seq, "status": action.Status,
			})
			b.publishDispatch(dispatch)
			return view, nil
		}
	}
	if action.Status != debugUIRunning {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI action is already terminal or was not dispatched"}
	}
	window := b.windows[windowID]
	if window == nil || window.Inflight != action.ID {
		b.mu.Unlock()
		return debugUIActionView{}, &debugUIRequestError{Status: http.StatusConflict, Message: "debug UI window no longer owns this action"}
	}
	status := debugUIDone
	message := ""
	value := result.Result
	if !result.OK {
		status = debugUIFailed
		message = strings.TrimSpace(result.Error)
		if message == "" {
			message = "browser action failed without an error message"
		}
		switch strings.TrimSpace(failureCode) {
		case "ambiguous":
			status = debugUIAmbiguous
		case "timeout":
			status = debugUITimeout
		case "", "failed":
			// Backward compatibility for a shell that predates structured codes.
			if strings.HasPrefix(message, "Ambiguous selector") {
				status = debugUIAmbiguous
			} else if strings.HasPrefix(message, "Timed out") {
				status = debugUITimeout
			}
		default:
			b.mu.Unlock()
			return debugUIActionView{}, &debugUIRequestError{Status: http.StatusBadRequest, Message: "unknown debug UI result code"}
		}
		value = nil
	}
	b.finishActionLocked(action, status, value, message, time.Now().UTC())
	window.Inflight = ""
	dispatch = b.dispatchNextLocked(window)
	view := debugUIActionSnapshot(action, true)
	b.mu.Unlock()

	traceDebugUI(windowID, "action result accepted", map[string]interface{}{
		"action_id": actionID, "seq": seq, "status": status,
	})
	b.publishDispatch(dispatch)
	return view, nil
}

func debugUIEventTarget(payload interface{}) (string, uint64, bool) {
	switch value := payload.(type) {
	case debugUIActionDispatch:
		return value.WindowID, value.Generation, true
	case *debugUIActionDispatch:
		if value == nil {
			return "", 0, false
		}
		return value.WindowID, value.Generation, true
	default:
		return "", 0, false
	}
}

func decodeDebugUIBody(w http.ResponseWriter, r *http.Request, limit int64, target interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request must contain exactly one JSON object")
		}
		return fmt.Errorf("trailing request data: %w", err)
	}
	return nil
}

func debugUIStringArg(args map[string]interface{}, key string, required bool, maxBytes int) (string, error) {
	value, exists := args[key]
	if !exists {
		if required {
			return "", fmt.Errorf("%s is required", key)
		}
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	if key == "selector" || key == "key" || key == "state" || key == "block" {
		text = strings.TrimSpace(text)
	}
	if required && text == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	if len(text) > maxBytes {
		return "", fmt.Errorf("%s exceeds the %d-byte limit", key, maxBytes)
	}
	return text, nil
}

func rejectUnknownDebugUIArgs(args map[string]interface{}, allowed ...string) error {
	allow := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		allow[key] = true
	}
	for key := range args {
		if !allow[key] {
			return fmt.Errorf("unknown %s action argument %q", "debug UI", key)
		}
	}
	return nil
}

func debugUIStylesArg(args map[string]interface{}) ([]string, error) {
	raw, exists := args["styles"]
	if !exists {
		return nil, nil
	}
	items, ok := raw.([]interface{})
	if !ok || len(items) > 20 {
		return nil, errors.New("styles must be an array of at most 20 CSS property names")
	}
	styles := make([]string, 0, len(items))
	for _, item := range items {
		name, ok := item.(string)
		if !ok || !debugUIStyleNameRE.MatchString(name) {
			return nil, errors.New("styles contains an invalid CSS property name")
		}
		styles = append(styles, name)
	}
	return styles, nil
}

func normalizeDebugUIAction(name string, args map[string]interface{}) (tool string, normalized map[string]interface{}, mutating bool, timeout time.Duration, err error) {
	name = strings.TrimSpace(name)
	if args == nil {
		args = map[string]interface{}{}
	}
	normalized = map[string]interface{}{}
	timeout = debugUIActionTimeout
	selectorAction := func(allowed ...string) (string, error) {
		if err := rejectUnknownDebugUIArgs(args, allowed...); err != nil {
			return "", err
		}
		selector, err := debugUIStringArg(args, "selector", true, maxDebugUISelectorBytes)
		if err != nil {
			return "", err
		}
		normalized["selector"] = selector
		normalized["require_unique"] = true
		return selector, nil
	}

	switch name {
	case "snapshot":
		if err = rejectUnknownDebugUIArgs(args, "styles"); err != nil {
			break
		}
		var styles []string
		styles, err = debugUIStylesArg(args)
		if err == nil && len(styles) > 0 {
			normalized["styles"] = styles
		}
		normalized["include_html"] = false
		tool = "app.inspect"
	case "query":
		if err = rejectUnknownDebugUIArgs(args, "selector", "styles", "limit"); err != nil {
			break
		}
		var selector string
		selector, err = debugUIStringArg(args, "selector", true, maxDebugUISelectorBytes)
		if err != nil {
			break
		}
		normalized["selector"] = selector
		normalized["query_all"] = true
		limit := 20
		if raw, exists := args["limit"]; exists {
			number, ok := raw.(float64)
			if !ok || number != float64(int(number)) || number < 1 || number > 50 {
				err = errors.New("limit must be an integer between 1 and 50")
				break
			}
			limit = int(number)
		}
		normalized["limit"] = limit
		var styles []string
		styles, err = debugUIStylesArg(args)
		if err == nil && len(styles) > 0 {
			normalized["styles"] = styles
		}
		normalized["include_html"] = false
		tool = "app.inspect"
	case "click":
		_, err = selectorAction("selector")
		tool, mutating = "app.click", true
	case "fill":
		if _, err = selectorAction("selector", "text", "clear"); err != nil {
			break
		}
		var text string
		// An empty string is a valid fill when clear is true: it is the only
		// deterministic way for the debug bridge to clear an editable control.
		text, err = debugUIStringArg(args, "text", false, maxDebugUIFillBytes)
		if err != nil {
			break
		}
		clear := true
		if raw, exists := args["clear"]; exists {
			var ok bool
			clear, ok = raw.(bool)
			if !ok {
				err = errors.New("clear must be a boolean")
				break
			}
		}
		normalized["text"] = text
		normalized["clear"] = clear
		tool, mutating = "app.type", true
	case "press":
		if _, err = selectorAction("selector", "key", "code", "ctrl", "alt", "shift", "meta"); err != nil {
			break
		}
		var key, code string
		key, err = debugUIStringArg(args, "key", true, 64)
		if err != nil {
			break
		}
		code, err = debugUIStringArg(args, "code", false, 64)
		if err != nil {
			break
		}
		normalized["key"] = key
		if code != "" {
			normalized["code"] = code
		}
		for _, modifier := range []string{"ctrl", "alt", "shift", "meta"} {
			if raw, exists := args[modifier]; exists {
				value, ok := raw.(bool)
				if !ok {
					err = fmt.Errorf("%s must be a boolean", modifier)
					break
				}
				normalized[modifier] = value
			}
		}
		tool, mutating = "app.key", true
	case "scroll_into_view":
		if _, err = selectorAction("selector", "block"); err != nil {
			break
		}
		var block string
		block, err = debugUIStringArg(args, "block", false, 16)
		if err != nil {
			break
		}
		if block == "" {
			block = "center"
		}
		if block != "start" && block != "center" && block != "end" && block != "nearest" {
			err = errors.New("block must be start, center, end, or nearest")
			break
		}
		normalized["block"] = block
		tool, mutating = "app.scroll", true
	case "wait_for":
		if _, err = selectorAction("selector", "state", "text", "timeout_ms"); err != nil {
			break
		}
		var state, text string
		state, err = debugUIStringArg(args, "state", false, 16)
		if err != nil {
			break
		}
		if state == "" {
			state = "visible"
		}
		if state != "visible" && state != "hidden" && state != "attached" && state != "detached" {
			err = errors.New("state must be visible, hidden, attached, or detached")
			break
		}
		text, err = debugUIStringArg(args, "text", false, maxDebugUITextBytes)
		if err != nil {
			break
		}
		waitMS := 5000
		if raw, exists := args["timeout_ms"]; exists {
			number, ok := raw.(float64)
			if !ok || number != float64(int(number)) || number < 100 || number > 30000 {
				err = errors.New("timeout_ms must be an integer between 100 and 30000")
				break
			}
			waitMS = int(number)
		}
		normalized["state"] = state
		normalized["timeout_ms"] = waitMS
		if text != "" {
			normalized["text"] = text
		}
		timeout = time.Duration(waitMS)*time.Millisecond + 20*time.Second
		tool = "app.wait"
	default:
		err = fmt.Errorf("unknown debug UI action %q", name)
	}
	if err != nil {
		return "", nil, false, 0, err
	}
	return tool, normalized, mutating, timeout, nil
}

func normalizeDebugUIShellAction(name string, args map[string]interface{}) (string, map[string]interface{}, error) {
	name = strings.TrimSpace(name)
	if args == nil {
		args = map[string]interface{}{}
	}
	selector := func(allowed ...string) (string, error) {
		value, err := debugUIStringArg(args, "selector", true, maxDebugUISelectorBytes)
		if err != nil {
			return "", err
		}
		for _, candidate := range allowed {
			if value == candidate {
				return value, nil
			}
		}
		return "", errors.New("shell selector is not allowlisted for this action")
	}
	switch name {
	case "query":
		if err := rejectUnknownDebugUIArgs(args, "selector"); err != nil {
			return "", nil, err
		}
		value, err := selector("#agent-panel", "#agentMessages", "#agentHistory", "#agentStatus", "#agentSettings", "#agentProviderDisplay", "#agentModelSelect", "#agentBuiltinDownload", "#providerSettings", "#providerBuiltin", "#section-settings", ".main-content",
			"#agentCtxLogOpen", "#section-contextlog", "#contextLogBody", ".ctxlog", ".ctxlog-meta",
			".ctxlog-entry--checkpoint", ".ctxlog-entry--checkpoint > .ctxlog-content", ".agent-mode-chip--context", ".agent-worker", ".agent-worker .agent-file-body",
			`.ctxlog-entry[data-field="dispatch/1"]`, `.ctxlog-entry[data-field="reasoning"]`, `.ctxlog-entry[data-field="final"]`,
			`.ctxlog-entry[data-field="dispatch/1"] > .ctxlog-content`, `.ctxlog-entry[data-field="reasoning"] > .ctxlog-content`, `.ctxlog-entry[data-field="final"] > .ctxlog-content`)
		if err != nil {
			return "", nil, err
		}
		return "shell.query", map[string]interface{}{"selector": value}, nil
	case "scroll":
		if err := rejectUnknownDebugUIArgs(args, "selector", "position", "offset"); err != nil {
			return "", nil, err
		}
		value, err := selector("#agentMessages", "#agentHistoryList", "#agentSettings", ".main-content")
		if err != nil {
			return "", nil, err
		}
		position, err := debugUIStringArg(args, "position", true, 16)
		if err != nil {
			return "", nil, err
		}
		if position != "top" && position != "bottom" && position != "offset" {
			return "", nil, errors.New("shell scroll position must be top, bottom, or offset")
		}
		result := map[string]interface{}{"selector": value, "position": position}
		offset, exists := args["offset"]
		if position != "offset" {
			if exists {
				return "", nil, errors.New("shell scroll offset is valid only with position offset")
			}
			return "shell.scroll", result, nil
		}
		number, ok := offset.(float64)
		if !exists || !ok || number != float64(int(number)) || number < 0 || number > maxDebugUIScrollOffset {
			return "", nil, fmt.Errorf("shell scroll offset must be an integer between 0 and %d", maxDebugUIScrollOffset)
		}
		result["offset"] = int(number)
		return "shell.scroll", result, nil
	case "click":
		if err := rejectUnknownDebugUIArgs(args, "selector"); err != nil {
			return "", nil, err
		}
		value, err := selector("#agent-fab", "#agent-close", "#agent-history-toggle", "#agent-gear", `.nav-item[data-section="settings"]`,
			"#agentCtxLogOpen", ".ctxlog-entry--checkpoint > summary", ".agent-worker summary", `.ctxlog-entry[data-field="dispatch/1"] > summary`, `.ctxlog-entry[data-field="reasoning"] > summary`, `.ctxlog-entry[data-field="final"] > summary`)
		if err != nil {
			return "", nil, err
		}
		return "shell.click", map[string]interface{}{"selector": value}, nil
	default:
		return "", nil, errors.New("shell debug UI scope supports only query, scroll, or click")
	}
}

func (s *Server) handleDebugUIWindows(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, map[string]interface{}{"windows": s.getDebugUIBroker().listWindows()})
}

func (s *Server) handleDebugUIActions(w http.ResponseWriter, r *http.Request) {
	windowID := strings.TrimSpace(r.URL.Query().Get("window_id"))
	if windowID != "" && !validDebugUIWindowID(windowID) {
		jsonErr(w, "invalid debug UI window id", http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]interface{}{"actions": s.getDebugUIBroker().listActions(windowID)})
}

func (s *Server) handleDebugUIGetAction(w http.ResponseWriter, r *http.Request) {
	action, ok := s.getDebugUIBroker().getAction(r.PathValue("id"))
	if !ok {
		jsonErr(w, "unknown debug UI action", http.StatusNotFound)
		return
	}
	jsonOK(w, action)
}

func (s *Server) handleDebugUICancelAction(w http.ResponseWriter, r *http.Request) {
	action, err := s.getDebugUIBroker().cancelAction(r.PathValue("id"))
	if err != nil {
		var requestErr *debugUIRequestError
		if errors.As(err, &requestErr) {
			jsonErr(w, requestErr.Message, requestErr.Status)
			return
		}
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, action)
}

func (s *Server) handleDebugUICreateAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpectedWindow *debugUIWindowExpectation `json:"expected_window,omitempty"`
		ActionID       string                    `json:"action_id,omitempty"`
		WindowID       string                    `json:"window_id"`
		Scope          string                    `json:"scope,omitempty"`
		Module         string                    `json:"module"`
		Action         string                    `json:"action"`
		Args           map[string]interface{}    `json:"args"`
	}
	if err := decodeDebugUIBody(w, r, maxDebugUIActionBody, &body); err != nil {
		jsonErr(w, "invalid debug UI action: "+err.Error(), http.StatusBadRequest)
		return
	}
	body.WindowID = strings.TrimSpace(body.WindowID)
	body.ActionID = strings.TrimSpace(body.ActionID)
	body.Scope = strings.TrimSpace(body.Scope)
	body.Module = strings.TrimSpace(body.Module)
	if !validDebugUIWindowID(body.WindowID) {
		jsonErr(w, "invalid debug UI window id", http.StatusBadRequest)
		return
	}
	if body.ActionID != "" && !debugUIActionIDRE.MatchString(body.ActionID) {
		jsonErr(w, "invalid debug UI action id", http.StatusBadRequest)
		return
	}
	if body.Scope != "" && body.Scope != debugUIScopeShell {
		jsonErr(w, "invalid debug UI scope", http.StatusBadRequest)
		return
	}
	if body.Scope == debugUIScopeShell {
		if body.Module != "" {
			jsonErr(w, "shell debug UI actions do not accept module", http.StatusBadRequest)
			return
		}
		tool, args, err := normalizeDebugUIShellAction(body.Action, body.Args)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		action, err := s.getDebugUIBroker().enqueueScopedExpected(body.WindowID, body.ActionID, debugUIScopeShell, "", body.Action, tool, args, tool == "shell.click", debugUIActionTimeout, body.ExpectedWindow)
		if err != nil {
			var requestErr *debugUIRequestError
			if errors.As(err, &requestErr) {
				jsonErr(w, requestErr.Message, requestErr.Status)
				return
			}
			jsonErr(w, err.Error(), http.StatusInternalServerError)
			return
		}
		jsonStatus(w, http.StatusAccepted, action)
		return
	}
	if !validModuleAlias(body.Module) {
		jsonErr(w, "invalid module name", http.StatusBadRequest)
		return
	}
	if s.dexus == nil {
		jsonErr(w, "module runtime is unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, err := s.dexus.GetModuleConfig(body.Module); err != nil {
		jsonErr(w, "module not found", http.StatusNotFound)
		return
	}
	tool, args, mutating, timeout, err := normalizeDebugUIAction(body.Action, body.Args)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	action, err := s.getDebugUIBroker().enqueueScopedExpected(body.WindowID, body.ActionID, "", body.Module, strings.TrimSpace(body.Action), tool, args, mutating, timeout, body.ExpectedWindow)
	if err != nil {
		var requestErr *debugUIRequestError
		if errors.As(err, &requestErr) {
			jsonErr(w, requestErr.Message, requestErr.Status)
			return
		}
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonStatus(w, http.StatusAccepted, action)
}

func (s *Server) handleDebugUIActionResult(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WindowID        string      `json:"window_id"`
		GenerationEpoch string      `json:"generation_epoch"`
		Generation      uint64      `json:"generation"`
		Seq             uint64      `json:"seq"`
		OK              bool        `json:"ok"`
		Result          interface{} `json:"result,omitempty"`
		Error           string      `json:"error,omitempty"`
		Code            string      `json:"code,omitempty"`
	}
	if err := decodeDebugUIBody(w, r, maxDebugUIResultBody, &body); err != nil {
		jsonErr(w, "invalid debug UI result: "+err.Error(), http.StatusBadRequest)
		return
	}
	body.WindowID = strings.TrimSpace(body.WindowID)
	body.GenerationEpoch = strings.TrimSpace(body.GenerationEpoch)
	if !validDebugUIWindowID(body.WindowID) || !debugUIActionIDRE.MatchString(body.GenerationEpoch) ||
		body.Generation == 0 || body.Seq == 0 {
		jsonErr(w, "invalid debug UI result identity", http.StatusBadRequest)
		return
	}
	action, err := s.getDebugUIBroker().completeAction(
		r.PathValue("id"), body.WindowID, body.GenerationEpoch, body.Generation, body.Seq, debugToolResult{
			OK: body.OK, Result: body.Result, Error: body.Error,
		}, body.Code)
	if err != nil {
		var requestErr *debugUIRequestError
		if errors.As(err, &requestErr) {
			jsonErr(w, requestErr.Message, requestErr.Status)
			return
		}
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, action)
}
