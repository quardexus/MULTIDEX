// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
)

const messageQueueSchema = "mdx-agent-message-queue/1"
const maxQueuedMessages = 32

// QueueItem is a bounded projection; actions always address request_id, never
// reconstruct a message from its preview. Accepted/cancelled identities remain
// in the durable journal even after their large input bodies are released.
type QueueItem struct {
	RequestID         string            `json:"request_id"`
	Text              string            `json:"text"`
	TextTruncated     bool              `json:"text_truncated,omitempty"`
	Attachments       []Attachment      `json:"attachments,omitempty"`
	Provider          string            `json:"provider"`
	Model             string            `json:"model,omitempty"`
	Effort            string            `json:"effort,omitempty"`
	State             string            `json:"state"`
	Error             string            `json:"error,omitempty"`
	QueuedAt          time.Time         `json:"queued_at"`
	TurnID            string            `json:"turn_id,omitempty"`
	Durable           bool              `json:"durable"`
	DeliveryUncertain bool              `json:"delivery_uncertain,omitempty"`
	EffortAdjustment  *EffortAdjustment `json:"effort_adjustment,omitempty"`
}

type QueueView struct {
	Items          []QueueItem `json:"items"`
	Revision       uint64      `json:"queue_revision"`
	SteerSupported bool        `json:"steer_supported"`
}

type queuedMessage struct {
	// Scope a requested effort change to the route phase where Force accepted
	// it. A fallback can happen before the next safe point, even to the same
	// provider/model with a different effort.
	SteeringEffort    bool              `json:"steering_effort,omitempty"`
	SteeringFallback  bool              `json:"steering_fallback,omitempty"`
	InputHash         string            `json:"input_hash"`
	Request           SendRequest       `json:"request"`
	Files             []Attachment      `json:"files,omitempty"`
	State             string            `json:"state"`
	Error             string            `json:"error,omitempty"`
	QueuedAt          time.Time         `json:"queued_at"`
	TurnID            string            `json:"turn_id,omitempty"`
	DeliveryUncertain bool              `json:"delivery_uncertain,omitempty"`
	EffortAdjustment  *EffortAdjustment `json:"effort_adjustment,omitempty"`
}

type messageQueue struct {
	Schema   string          `json:"schema"`
	Revision uint64          `json:"revision"`
	Items    []queuedMessage `json:"items"`
}

func queueInputHash(request SendRequest) string {
	request.Provider, request.Model = strings.TrimSpace(request.Provider), strings.TrimSpace(request.Model)
	if len(request.Attachments) == 0 {
		request.Attachments = nil
	}
	raw, _ := json.Marshal(request)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func queueTerminal(state string) bool { return state == "accepted" || state == "cancelled" }

func queueNeedsDispatchLocked(conv *conversation) bool {
	for _, item := range conv.queue.Items {
		if item.State == "queued" || item.State == "steering" || item.State == "dispatching" || item.State == "steer_dispatching" {
			return true
		}
	}
	return false
}

func queueItem(item queuedMessage) QueueItem {
	text, truncated := clipUTF8(item.Request.Text, 2048)
	return QueueItem{RequestID: item.Request.RequestID, Text: text, TextTruncated: truncated,
		Attachments: append([]Attachment(nil), item.Files...), Provider: item.Request.Provider,
		Model: item.Request.Model, Effort: item.Request.Effort, State: item.State, Error: item.Error,
		QueuedAt: item.QueuedAt, TurnID: item.TurnID, Durable: true, DeliveryUncertain: item.DeliveryUncertain,
		EffortAdjustment: cloneEffortAdjustment(item.EffortAdjustment)}
}

func finishQueuedMessage(item *queuedMessage, state, turnID string) {
	if state == "cancelled" && item.DeliveryUncertain && turnID == "" {
		// Dismissing the queue item cannot erase which native turn may already
		// have received it. Recovery must retain this uncertainty tombstone.
		turnID = item.TurnID
	}
	item.State, item.TurnID = state, turnID
	if state == "accepted" {
		item.DeliveryUncertain = false
	} else {
		item.EffortAdjustment = nil
	}
	if !item.DeliveryUncertain {
		item.Error = ""
	}
	// The accepted turn owns the exact body. Tombstones need only its immutable
	// identity/hash; retaining every uploaded body here would grow without bound.
	item.Request.Text, item.Request.Attachments, item.Files = "", nil, nil
	item.Request.Instructions = nil
}

func cloneMessageQueue(q messageQueue) messageQueue {
	q.Schema = messageQueueSchema
	q.Items = append([]queuedMessage(nil), q.Items...)
	for i := range q.Items {
		q.Items[i].Request.Instructions = cloneTaskInstructionInput(q.Items[i].Request.Instructions)
		q.Items[i].EffortAdjustment = cloneEffortAdjustment(q.Items[i].EffortAdjustment)
	}
	return q
}

func (s *Service) loadMessageQueue(id string, turns []Turn) (messageQueue, error) {
	q := messageQueue{Schema: messageQueueSchema}
	err := readJSON(filepath.Join(s.store.root, id, "message-queue.json"), &q)
	if os.IsNotExist(err) {
		return q, nil
	}
	if err != nil {
		return q, err
	}
	if q.Schema != messageQueueSchema || q.Revision == 0 {
		return q, fmt.Errorf("invalid message queue")
	}
	seen := map[string]bool{}
	changed := false
	for i := range q.Items {
		item := &q.Items[i]
		if !legacyIDPattern.MatchString(item.Request.RequestID) || seen[item.Request.RequestID] || len(item.InputHash) != 64 || item.QueuedAt.IsZero() {
			return q, fmt.Errorf("invalid queued request identity")
		}
		seen[item.Request.RequestID] = true
		switch item.State {
		case "queued", "steering", "dispatching", "steer_dispatching", "accepted", "failed", "cancelled":
		default:
			return q, fmt.Errorf("invalid queued request state")
		}
		if item.DeliveryUncertain && item.State != "failed" && item.State != "cancelled" {
			return q, fmt.Errorf("invalid uncertain delivery state")
		}
		if item.EffortAdjustment != nil && (item.State != "accepted" || item.TurnID == "" ||
			validateEffortAdjustment(item.EffortAdjustment, &FallbackRoute{Provider: item.Request.Provider, Model: item.Request.Model, Effort: item.Request.Effort}) != nil) {
			return q, fmt.Errorf("invalid queued effort adjustment")
		}
		if queueTerminal(item.State) {
			continue
		}
		if !ValidTaskInstructions(item.Request.Instructions) || !utf8.ValidString(item.Request.Text) || len(item.Request.Text) > maxInputBytes || validateTurnAttachments(item.Files) != nil {
			return q, fmt.Errorf("invalid queued input")
		}
		if turnID, found, matches, adjustment := queuedTurnReceipt(turns, item.Request); found {
			if matches {
				item.EffortAdjustment = adjustment
				finishQueuedMessage(item, "accepted", turnID)
			} else {
				item.State, item.Error = "failed", "request_id already belongs to different input"
			}
			changed = true
		} else if item.State == "steer_dispatching" {
			// Native turn/steer has no idempotency key. A crash after this claim
			// can lose the remote acknowledgement, never proof of non-delivery.
			item.State, item.DeliveryUncertain = "failed", true
			item.Error = "Native message delivery could not be confirmed after restart; it was not sent again."
			changed = true
		} else if item.State == "dispatching" || item.State == "steering" {
			// A claim without a saved turn/input did not reach durable admission.
			item.State, item.TurnID = "queued", ""
			changed = true
		}
	}
	if changed {
		q.Revision++
		err = s.store.commit(filepath.Join(s.store.root, id, "message-queue.json"), q)
	}
	return q, err
}

// queueWrites serializes the journal and claim boundary. It is never held
// across provider validation/admission or event callbacks.
func (s *Service) saveMessageQueue(conv *conversation, q messageQueue) error {
	q.Revision++
	q.Schema = messageQueueSchema
	if err := s.store.commit(filepath.Join(s.store.root, conv.meta.ID, "message-queue.json"), q); err != nil {
		return &Error{Code: "storage", Detail: err.Error()}
	}
	conv.mu.Lock()
	conv.queue = q
	conv.mu.Unlock()
	return nil
}

func queueViewLocked(conv *conversation, terminal bool) QueueView {
	view := QueueView{Items: []QueueItem{}, Revision: conv.queue.Revision, SteerSupported: steerSupportedLocked(conv)}
	for _, item := range conv.queue.Items {
		if terminal || !queueTerminal(item.State) {
			view.Items = append(view.Items, queueItem(item))
		}
	}
	return view
}

func steerSupportedLocked(conv *conversation) bool {
	return conv.active != nil && !conv.live.Stopping && !conv.active.steeringClosed && len(conv.turns) > 0 &&
		(ownAgentTurn(conv.turns[len(conv.turns)-1]) || conv.active.nativeSteering != nil && conv.active.nativeSteering.handle != nil)
}

func (s *Service) messageQueueSession(id string, cancel bool) (*conversation, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	s.ensureConversationRecovery(id)
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.legacy != nil || conv.meta.Internal != nil {
		return nil, &Error{Code: "read_only", Detail: "queued messages require a regular writable conversation"}
	}
	if conv.turnsUnavailableLocked() || !cancel && conv.storageError != "" {
		return nil, &Error{Code: "storage", Detail: conv.storageError}
	}
	return conv, nil
}

func (s *Service) QueuedMessages(id string) (QueueView, error) {
	conv, err := s.messageQueueSession(id, false)
	if err != nil {
		return QueueView{}, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	return queueViewLocked(conv, true), nil
}

func (s *Service) QueueMessage(id string, request SendRequest) (QueueItem, error) {
	request.Instructions = cloneTaskInstructionInput(request.Instructions)
	if err := ValidateFallbackRoute(request.Fallback); err != nil {
		return QueueItem{}, err
	}
	request.Fallback = cloneFallback(request.Fallback)
	conv, err := s.messageQueueSession(id, false)
	if err != nil {
		return QueueItem{}, err
	}
	inputHash := queueInputHash(request)
	// Immutable input identity is checked before dynamic route/capability lookup.
	conv.mu.Lock()
	for _, item := range conv.queue.Items {
		if item.Request.RequestID == request.RequestID {
			conv.mu.Unlock()
			if item.InputHash != inputHash {
				return QueueItem{}, &Error{Code: "conflict", Detail: "queued request_id already belongs to different input"}
			}
			return queueItem(item), nil
		}
	}
	request = queueRouteLocked(conv, request)
	if err := s.nativeImportAdmissionError(conv, request); err != nil {
		conv.mu.Unlock()
		return QueueItem{}, err
	}
	conv.mu.Unlock()
	mode, err := subagents.ResolveMode(subagents.Mode(request.AgentMode), request.Provider)
	if err != nil {
		return QueueItem{}, &Error{Code: "invalid", Detail: err.Error()}
	}
	request.AgentMode = string(mode)
	if !ValidTaskInstructions(request.Instructions) || !legacyIDPattern.MatchString(request.RequestID) || !utf8.ValidString(request.Text) || len(request.Text) > maxInputBytes || strings.TrimSpace(request.Text) == "" && len(request.Attachments) == 0 ||
		!utf8.ValidString(request.Effort) || len(request.Effort) > 32 || request.Effort != strings.TrimSpace(request.Effort) || len(request.Provider) > 256 || len(request.Model) > 256 || !utf8.ValidString(request.Model) {
		return QueueItem{}, &Error{Code: "invalid", Detail: "request_id, bounded text or attachments and a valid provider route are required"}
	}
	files, err := s.resolveAttachments(id, request.Attachments)
	if err != nil {
		return QueueItem{}, err
	}
	primaryCapabilityError := s.validateEffort(s.ctx, request.Provider, request.Model, request.Effort)
	conv.mu.Lock()
	contextFiles := append([]Attachment(nil), files...)
	for _, turn := range conv.turns {
		contextFiles = append(contextFiles, turnAttachments(turn)...)
	}
	conv.mu.Unlock()
	if primaryCapabilityError == nil {
		primaryCapabilityError = s.validateAttachments(s.ctx, request.Provider, request.Model, conv.meta.Mode, contextFiles)
	}
	if primaryCapabilityError != nil {
		if request.Fallback == nil || s.ctx.Err() != nil {
			return QueueItem{}, primaryCapabilityError
		}
		backup := request.Fallback
		if err = s.validateEffort(s.ctx, backup.Provider, backup.Model, backup.Effort); err != nil {
			return QueueItem{}, err
		}
		if err = s.validateAttachments(s.ctx, backup.Provider, backup.Model, conv.meta.Mode, contextFiles); err != nil {
			return QueueItem{}, err
		}
	}

	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return QueueItem{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if _, err := s.lookup(id); err != nil {
		s.admissions.RUnlock()
		return QueueItem{}, err
	}
	conv.queueWrites.Lock()
	conv.mu.Lock()
	q := cloneMessageQueue(conv.queue)
	conv.mu.Unlock()
	var item queuedMessage
	count := 0
	for _, old := range q.Items {
		if old.Request.RequestID == request.RequestID {
			conv.queueWrites.Unlock()
			s.admissions.RUnlock()
			if old.InputHash != inputHash {
				return QueueItem{}, &Error{Code: "conflict", Detail: "queued request_id already belongs to different input"}
			}
			return queueItem(old), nil
		}
		if !queueTerminal(old.State) {
			count++
		}
	}
	if count >= maxQueuedMessages {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return QueueItem{}, &Error{Code: "invalid", Detail: "message queue is full (32 pending messages)"}
	}
	item = queuedMessage{InputHash: inputHash, Request: request, Files: files, State: "queued", QueuedAt: time.Now().UTC()}
	conv.mu.Lock()
	turnID, found, matches, adjustment := queuedTurnReceipt(conv.turns, request)
	conv.mu.Unlock()
	if found {
		if !matches {
			conv.queueWrites.Unlock()
			s.admissions.RUnlock()
			return QueueItem{}, &Error{Code: "conflict", Detail: "request_id already belongs to different input"}
		}
		item.EffortAdjustment = adjustment
		finishQueuedMessage(&item, "accepted", turnID)
	}
	q.Items = append(q.Items, item)
	err = s.saveMessageQueue(conv, q)
	conv.queueWrites.Unlock()
	s.admissions.RUnlock()
	if err != nil {
		return QueueItem{}, err
	}
	s.publishQueueChange(conv)
	s.wakeMessageQueue(conv)
	return queueItem(item), nil
}

func queueRouteLocked(conv *conversation, request SendRequest) SendRequest {
	request.Provider, request.Model = strings.TrimSpace(request.Provider), strings.TrimSpace(request.Model)
	explicitProvider := request.Provider != ""
	var base SendRequest
	if len(conv.turns) > 0 {
		t := conv.turns[len(conv.turns)-1]
		route := executionRoute(t)
		base = SendRequest{Provider: route.Provider, Model: route.Model, Effort: route.Effort}
	}
	if conv.meta.Instance != nil && conv.meta.Instance.Provider != "" {
		spec := conv.meta.Instance
		base = SendRequest{Provider: spec.Provider, Model: spec.Model, Effort: spec.Effort}
	}
	if request.Provider == "" {
		request.Provider = base.Provider
	}
	if !explicitProvider && request.Provider == base.Provider {
		if request.Model == "" {
			request.Model = base.Model
		}
		if request.Effort == "" && request.Model == base.Model {
			request.Effort = base.Effort
		}
	}
	request.Attachments = append([]string(nil), request.Attachments...)
	request.Fallback = cloneFallback(request.Fallback)
	return request
}

func (s *Service) CancelQueuedMessage(id, requestID string) (QueueItem, error) {
	return s.changeQueuedMessage(id, requestID, false)
}
func (s *Service) SteerQueuedMessage(id, requestID string) (QueueItem, error) {
	return s.changeQueuedMessage(id, requestID, true)
}

func (s *Service) changeQueuedMessage(id, requestID string, steer bool) (QueueItem, error) {
	conv, err := s.messageQueueSession(id, !steer)
	if err != nil {
		return QueueItem{}, err
	}
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return QueueItem{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	conv.queueWrites.Lock()
	conv.mu.Lock()
	q := cloneMessageQueue(conv.queue)
	var active *Turn
	if conv.active != nil {
		t := conv.turns[len(conv.turns)-1]
		active = &t
	}
	supported := steerSupportedLocked(conv)
	conv.mu.Unlock()
	index := -1
	for i := range q.Items {
		if q.Items[i].Request.RequestID == requestID {
			index = i
			break
		}
	}
	if index < 0 {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return QueueItem{}, &Error{Code: "not_found", Detail: "queued message not found"}
	}
	item := &q.Items[index]
	if !queueTerminal(item.State) {
		conv.mu.Lock()
		turnID, found, matches, adjustment := queuedTurnReceipt(conv.turns, item.Request)
		conv.mu.Unlock()
		if found && matches {
			item.EffortAdjustment = adjustment
			finishQueuedMessage(item, "accepted", turnID)
			if err := s.saveMessageQueue(conv, q); err != nil {
				conv.queueWrites.Unlock()
				s.admissions.RUnlock()
				return QueueItem{}, err
			}
		}
	}
	if queueTerminal(item.State) {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		if !steer && item.State == "accepted" {
			return QueueItem{}, &Error{Code: "conflict", Detail: "message was already admitted; stop its turn explicitly"}
		}
		return queueItem(*item), nil
	}
	if item.State == "dispatching" || item.State == "steer_dispatching" {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return QueueItem{}, &Error{Code: "conflict", Detail: "message admission is already in progress"}
	}
	if steer {
		if item.DeliveryUncertain {
			conv.queueWrites.Unlock()
			s.admissions.RUnlock()
			return QueueItem{}, &Error{Code: "conflict", Detail: "native delivery may already have occurred; this request_id cannot be sent again"}
		}
		if active != nil {
			if !taskInstructionsMatch(*active, item.Request.Instructions) {
				conv.queueWrites.Unlock()
				s.admissions.RUnlock()
				return QueueItem{}, &Error{Code: "steer_profile_mismatch", Detail: "a running turn keeps its task profile; this message remains queued for its own turn"}
			}
			if !supported {
				conv.queueWrites.Unlock()
				s.admissions.RUnlock()
				return QueueItem{}, &Error{Code: "steer_unavailable", Detail: "this provider cannot accept messages during its active run; the message remains queued"}
			}
			route := executionRoute(*active)
			if item.Request.Provider != route.Provider || item.Request.Model != route.Model || item.Request.Fallback != nil {
				conv.queueWrites.Unlock()
				s.admissions.RUnlock()
				return QueueItem{}, &Error{Code: "steer_route_mismatch", Detail: "a running turn keeps its provider and model; this message remains queued for its selected route"}
			}
			if len(active.Steering) >= maxQueuedMessages {
				conv.queueWrites.Unlock()
				s.admissions.RUnlock()
				return QueueItem{}, &Error{Code: "invalid", Detail: "this turn already accepted 32 follow-up messages"}
			}
			item.State, item.TurnID = "steering", active.ID
			item.SteeringEffort = item.Request.Effort != route.Effort
			item.SteeringFallback = active.FallbackSwitch != nil
		} else {
			item.State, item.TurnID = "queued", ""
		}
		item.Error = ""
	} else {
		finishQueuedMessage(item, "cancelled", "")
	}
	result := queueItem(*item)
	err = s.saveMessageQueue(conv, q)
	conv.queueWrites.Unlock()
	s.admissions.RUnlock()
	if err != nil {
		return QueueItem{}, err
	}
	s.publishQueueChange(conv)
	s.wakeMessageQueue(conv)
	return result, nil
}

func (s *Service) publishQueueChange(conv *conversation) {
	conv.mu.Lock()
	event := Event{SessionID: conv.meta.ID, Revision: conv.revision}
	conv.mu.Unlock()
	s.publish(event)
}

// ResumeQueuedMessages is called after a host finishes wiring its tool and
// provider adapters. New remains disk-only, including crash recovery.
func (s *Service) ResumeQueuedMessages() {
	s.mu.RLock()
	conversations := make([]*conversation, 0, len(s.sessions))
	for _, conv := range s.sessions {
		conversations = append(conversations, conv)
	}
	s.mu.RUnlock()
	for _, conv := range conversations {
		conv.mu.Lock()
		pending := false
		for _, item := range conv.queue.Items {
			pending = pending || !queueTerminal(item.State)
		}
		conv.mu.Unlock()
		if pending {
			s.wakeMessageQueue(conv)
		}
	}
}

func (s *Service) wakeMessageQueue(conv *conversation) {
	if s.isClosed() {
		return
	}
	conv.mu.Lock()
	if !queueNeedsDispatchLocked(conv) {
		conv.mu.Unlock()
		return
	}
	if conv.queueWake == nil {
		conv.queueWake = make(chan struct{}, 1)
		go s.runMessageQueue(conv)
	}
	wake := conv.queueWake
	conv.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// queueRetryPause is the wait after so many refusals in a row.
func queueRetryPause(tick time.Duration, refusals int) time.Duration {
	return min(tick<<min(max(refusals-1, 0), 6), 60*tick)
}

func (s *Service) runMessageQueue(conv *conversation) {
	tick := cmp.Or(s.queueTick, time.Second)
	timer := time.NewTicker(tick)
	defer timer.Stop()
	var again time.Time
	refusals := 0
	conv.mu.Lock()
	wake := conv.queueWake
	conv.mu.Unlock()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-wake:
		case <-timer.C:
			if time.Now().Before(again) {
				continue
			}
		}
		if s.ctx.Err() != nil {
			return
		}
		if s.dispatchQueuedMessage(conv) {
			refusals, again = 0, time.Time{}
		} else {
			refusals++
			again = time.Now().Add(queueRetryPause(tick, refusals))
		}
		conv.mu.Lock()
		if !queueNeedsDispatchLocked(conv) {
			conv.queueWake = nil
			conv.mu.Unlock()
			return
		}
		conv.mu.Unlock()
	}
}

// dispatchQueuedMessage starts the next waiting message. It returns false when the
// message was refused for a reason that may pass.
func (s *Service) dispatchQueuedMessage(conv *conversation) bool {
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return true
	}
	conv.queueWrites.Lock()
	conv.mu.Lock()
	if conv.active != nil || conv.storageError != "" {
		run := conv.active
		var scope *nativeSteeringCall
		requestID := ""
		if run != nil && conv.storageError == "" && !conv.live.Stopping {
			scope = run.nativeSteering
			if scope != nil && scope.handle != nil {
				for _, item := range conv.queue.Items {
					if item.State == "steering" && item.TurnID == run.id {
						requestID = item.Request.RequestID
						break
					}
				}
			}
		}
		conv.mu.Unlock()
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		if requestID != "" {
			s.dispatchNativeSteering(conv, run, scope, requestID)
		}
		return true
	}
	q := cloneMessageQueue(conv.queue)
	conv.mu.Unlock()
	index := -1
	for i, item := range q.Items {
		if item.State == "queued" || item.State == "steering" || item.State == "dispatching" || item.State == "steer_dispatching" {
			index = i
			break
		}
	}
	if index < 0 {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return true
	}
	item := q.Items[index]
	conv.mu.Lock()
	turnID, found, matches, adjustment := queuedTurnReceipt(conv.turns, item.Request)
	conv.mu.Unlock()
	if found || item.State == "steer_dispatching" {
		if found && matches {
			q.Items[index].EffortAdjustment = adjustment
			finishQueuedMessage(&q.Items[index], "accepted", turnID)
		} else if found {
			q.Items[index].State, q.Items[index].Error = "failed", "request_id already belongs to different input"
		} else {
			// No active turn remains, hence no live native RPC can own this
			// claim. Its missing local receipt is still not proof of non-delivery.
			q.Items[index].State, q.Items[index].DeliveryUncertain = "failed", true
			q.Items[index].Error = "Native message delivery could not be confirmed; it was not sent again."
		}
		err := s.saveMessageQueue(conv, q)
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		if err != nil {
			return false
		}
		s.publishQueueChange(conv)
		s.wakeMessageQueue(conv)
		return true
	}
	q.Items[index].State, q.Items[index].TurnID = "dispatching", ""
	err := s.saveMessageQueue(conv, q)
	conv.queueWrites.Unlock()
	s.admissions.RUnlock()
	if err != nil {
		return false
	}
	// Claim is durable. Cancellation after this point cannot promise that no
	// turn was admitted. No queue lock is held across external callbacks.
	receipt, err := s.Start(conv.meta.ID, item.Request)
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return true
	}
	conv.queueWrites.Lock()
	conv.mu.Lock()
	q = cloneMessageQueue(conv.queue)
	conv.mu.Unlock()
	current := &q.Items[index]
	if err == nil && receipt.Durable {
		finishQueuedMessage(current, "accepted", receipt.TurnID)
	} else {
		current.State = "queued"
		var failure *Error
		if errors.As(err, &failure) && (failure.Code == "invalid" || failure.Code == "conflict" || failure.Code == "not_found" || failure.Code == "read_only" || failure.Code == "unsupported_attachment" || failure.Code == "capability_unsupported") {
			current.State = "failed"
		}
		if err != nil {
			current.Error, _ = clipUTF8(err.Error(), 1024)
		} else {
			current.Error = "acceptance is not durable yet"
		}
	}
	err = s.saveMessageQueue(conv, q)
	conv.queueWrites.Unlock()
	s.admissions.RUnlock()
	if err != nil {
		return false
	}
	if current.State != item.State || current.Error != item.Error {
		s.publishQueueChange(conv)
	}
	if current.State == "queued" {
		return false
	}
	s.wakeMessageQueue(conv)
	return true
}

func equalQueuedRequest(a, b SendRequest) bool {
	if !equalQuestionReply(a.questionReply, b.questionReply) {
		return false
	}
	a.questionReply, b.questionReply = nil, nil
	if len(a.Attachments) == 0 {
		a.Attachments = nil
	}
	if len(b.Attachments) == 0 {
		b.Attachments = nil
	}
	ma, _ := subagents.ResolveMode(subagents.Mode(a.AgentMode), a.Provider)
	mb, _ := subagents.ResolveMode(subagents.Mode(b.AgentMode), b.Provider)
	a.AgentMode, b.AgentMode = string(ma), string(mb)
	return reflect.DeepEqual(a, b)
}

func queuedTurnReceipt(turns []Turn, request SendRequest) (string, bool, bool, *EffortAdjustment) {
	for _, turn := range turns {
		if accepted, ok := acceptedTurnRequest(turn, request.RequestID); ok {
			matches := equalQueuedRequest(accepted, request)
			for _, input := range turn.Steering {
				if matches && input.RequestID == request.RequestID {
					return turn.ID, true, true, cloneEffortAdjustment(input.EffortAdjustment)
				}
			}
			return turn.ID, true, matches, nil
		}
	}
	return "", false, false, nil
}
