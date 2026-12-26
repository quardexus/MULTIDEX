// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
)

type claudeSteeringInput struct {
	id           string
	message      json.RawMessage
	acknowledged bool
	started      bool
	ack          chan struct{}
}

// Claude may coalesce several queued user messages into one result. Track
// their identities and receipts, never an assumed one-input/one-result count.
type claudeNativeSteering struct {
	bridge    *claudeQuestionBridge
	onSteer   func(NativeSteerer)
	mu        sync.Mutex
	inputs    []*claudeSteeringInput
	covered   int
	active    bool
	published bool
	closed    bool
}

func newClaudeNativeSteering(bridge *claudeQuestionBridge, onSteer func(NativeSteerer)) *claudeNativeSteering {
	message, _ := json.Marshal(bridge.userFrame()["message"])
	return &claudeNativeSteering{bridge: bridge, onSteer: onSteer, covered: -1,
		inputs: []*claudeSteeringInput{{id: bridge.turnID, message: message, ack: make(chan struct{})}}}
}

// A replay receipt is emitted when Claude processes the queued input, which
// may be after the whole current answer. Caller cancellation remains bounded.
func (*claudeNativeSteering) SteerTimeout() time.Duration { return 0 }

func (steering *claudeNativeSteering) Steer(ctx context.Context, messages []Message) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrNativeSteerUnavailable, err)
	}
	if len(messages) == 0 {
		return fmt.Errorf("%w: empty Claude input", ErrNativeSteerUnavailable)
	}
	content, err := claudeSteeringContent(ctx, messages)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNativeSteerUnavailable, err)
	}
	id, ok := agentkit.NewNativeSessionID(agentkit.KindClaude)
	if !ok {
		return fmt.Errorf("%w: cannot identify Claude input", ErrNativeSteerUnavailable)
	}
	message, err := json.Marshal(map[string]any{"role": "user", "content": content})
	if err != nil {
		return fmt.Errorf("%w: invalid Claude input", ErrNativeSteerUnavailable)
	}
	frame, err := json.Marshal(map[string]any{"type": "user", "session_id": steering.bridge.threadID, "uuid": id,
		"parent_tool_use_id": nil, "message": json.RawMessage(message)})
	if err != nil {
		return fmt.Errorf("%w: invalid Claude frame", ErrNativeSteerUnavailable)
	}
	input := &claudeSteeringInput{id: id, message: message, ack: make(chan struct{})}
	steering.mu.Lock()
	if !steering.active || steering.closed || ctx.Err() != nil || steering.bridge.ctx.Err() != nil {
		steering.mu.Unlock()
		return ErrNativeSteerUnavailable
	}
	// Enqueue and result closure share this gate: either this frame belongs to
	// the still-open process, or the caller receives definite unavailability.
	select {
	case steering.bridge.outbound <- frame:
		steering.inputs = append(steering.inputs, input)
	default:
		steering.mu.Unlock()
		return fmt.Errorf("%w: Claude input queue is full", ErrNativeSteerUnavailable)
	}
	steering.mu.Unlock()
	select {
	case <-input.ack:
		return nil
	case <-ctx.Done():
	case <-steering.bridge.ctx.Done():
	}
	// An exact receipt racing cancellation still proves delivery; all other
	// post-enqueue outcomes are uncertain and must not be automatically replayed.
	steering.mu.Lock()
	acknowledged := input.acknowledged
	steering.mu.Unlock()
	if acknowledged {
		return nil
	}
	return ErrNativeSteerUncertain
}

func claudeSteeringContent(ctx context.Context, messages []Message) (any, error) {
	attachments := messageAttachments(messages)
	text := nativeDeltaText(messages)
	if len(attachments) == 0 {
		return text, nil
	}
	blocks := []any{map[string]any{"type": "text", "text": text}}
	for _, attachment := range attachments {
		encoded, err := attachmentBase64(ctx, attachment)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": attachment.MediaType, "data": encoded,
		}})
	}
	return blocks, nil
}

func sameClaudeSteeringMessage(left, right json.RawMessage) bool {
	var a, b any
	return json.Unmarshal(left, &a) == nil && json.Unmarshal(right, &b) == nil && reflect.DeepEqual(a, b)
}

// observe runs before the ordinary Claude parser. Foreign native tool-result
// user messages are not receipts. A result, however, must identify a known
// input and can only cover its acknowledged ordered prefix.
func (steering *claudeNativeSteering) observe(line []byte) error {
	var event struct {
		Type            string          `json:"type"`
		SessionID       string          `json:"session_id"`
		UUID            string          `json:"uuid"`
		UserMessageUUID string          `json:"user_message_uuid"`
		ParentToolUseID json.RawMessage `json:"parent_tool_use_id"`
		Message         json.RawMessage `json:"message"`
		IsError         *bool           `json:"is_error"`
		Event           struct {
			Type string `json:"type"`
		} `json:"event"`
	}
	if json.Unmarshal(line, &event) != nil {
		return nil
	}
	var id string
	switch event.Type {
	case "user":
		id = event.UUID
	case "stream_event":
		if event.Event.Type != "message_start" {
			return nil
		}
		id = event.UserMessageUUID
	case "result":
		if event.IsError == nil {
			return nil
		}
		id = event.UserMessageUUID
	default:
		return nil
	}
	steering.mu.Lock()
	index := -1
	for i, input := range steering.inputs {
		if id != "" && input.id == id {
			index = i
			break
		}
	}
	nested := len(event.ParentToolUseID) != 0 && string(event.ParentToolUseID) != "null"
	var failure error
	closeInput, publish := false, false
	if index >= 0 && (event.SessionID != steering.bridge.threadID || nested) {
		failure = fmt.Errorf("%w: Claude input correlation changed session or parent", ErrNativeSteerUncertain)
	} else if index < 0 && event.Type != "result" {
		// Native tools and nested agents can emit unrelated user messages.
	} else if nested {
		// Nested agents do not settle the main input stream.
	} else if event.Type == "result" {
		if index < 0 {
			if id == "" && !steering.published && len(steering.inputs) == 1 {
				// Older CLIs without input correlation never acquire a handle.
				closeInput = true
			} else {
				failure = fmt.Errorf("%w: Claude result has no known input correlation", ErrNativeSteerUncertain)
			}
		} else if len(steering.inputs) == 1 && !steering.published {
			// Authentication/quota failures can precede the first echo; older
			// CLIs may never echo at all. No steering input was accepted here,
			// so preserve the ordinary parser's original provider result.
			steering.covered, closeInput = index, true
		} else {
			for i := 0; i <= index; i++ {
				if !steering.inputs[i].acknowledged {
					failure = fmt.Errorf("%w: Claude result preceded an exact input receipt", ErrNativeSteerUncertain)
					break
				}
			}
			if failure == nil {
				// Claude takes an input in between two steps and answers it with
				// the running one: the only result names the first of them.
				for index+1 < len(steering.inputs) && steering.inputs[index+1].acknowledged {
					index++
				}
				steering.covered = max(steering.covered, index)
				closeInput = steering.covered == len(steering.inputs)-1
				if *event.IsError && !closeInput {
					failure = fmt.Errorf("%w: Claude failed with queued input unsettled", ErrNativeSteerUncertain)
				}
			}
		}
	} else if index >= 0 {
		input := steering.inputs[index]
		if event.Type == "user" {
			if !sameClaudeSteeringMessage(input.message, event.Message) {
				failure = fmt.Errorf("%w: Claude echoed changed input", ErrNativeSteerUncertain)
			} else if !input.acknowledged {
				input.acknowledged = true
				close(input.ack)
			}
		} else {
			input.started = true
		}
		initial := steering.inputs[0]
		if failure == nil && initial.acknowledged && initial.started && !steering.published && !steering.closed {
			steering.active, steering.published, publish = true, true, true
		}
	}
	if failure != nil || closeInput {
		steering.closed, steering.active = true, false
	}
	steering.mu.Unlock()
	if failure != nil {
		return steering.bridge.fail(failure)
	}
	if closeInput {
		steering.bridge.close()
	}
	if publish && steering.onSteer != nil {
		steering.onSteer(steering)
	}
	return nil
}

// A clean process exit is not proof that its queued messages were processed.
func (steering *claudeNativeSteering) finish() error {
	steering.mu.Lock()
	pending := len(steering.inputs) > 1 && steering.covered < len(steering.inputs)-1
	steering.closed, steering.active = true, false
	steering.mu.Unlock()
	if pending {
		return steering.bridge.fail(fmt.Errorf("%w: Claude ended with queued input unsettled", ErrNativeSteerUncertain))
	}
	return steering.bridge.err()
}
