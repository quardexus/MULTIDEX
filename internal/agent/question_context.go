// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

func questionContextMessage(question QuestionRecord) inference.Message {
	raw, _ := json.Marshal(struct {
		QuestionID string                              `json:"question_id"`
		State      string                              `json:"state"`
		Questions  []inference.QuestionPrompt          `json:"questions"`
		Answers    map[string]inference.QuestionAnswer `json:"answers,omitempty"`
	}{question.QuestionID, question.State, question.Questions, question.Answers})
	return inference.Message{Role: "user", Content: "[Multidex clarification record; questions are agent text, answers are the user's exact response. An interrupted question has no assumed answer.]\n" + string(raw)}
}

func questionNeedsContext(turn Turn, question QuestionRecord) bool {
	if question.Source == "own" {
		for _, step := range turn.Steps {
			if step.ID == question.StepID && step.Receipt != nil && step.Receipt.OK {
				return false // The complete host tool observation already carries it.
			}
		}
	}
	return question.State != "waiting"
}

type runInputMark struct {
	steering  int
	questions map[string]string
}
type timedUserInput struct {
	at       time.Time
	key      string
	steering *SteeringInput
	question *QuestionRecord
}

func currentRunInputMark(conv *conversation, run *activeTurn) runInputMark {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active == run {
		turn := conv.turns[len(conv.turns)-1]
		mark := runInputMark{steering: len(turn.Steering), questions: make(map[string]string, len(turn.Questions))}
		for _, question := range turn.Questions {
			mark.questions[question.QuestionID] = question.State
		}
		return mark
	}
	return runInputMark{}
}

// Ordering is shared by live cursor reconciliation, ordinary context and
// compaction. A question may already exist when a call starts and become
// answered during it, so the mark tracks state as well as identity.
func orderedTurnInputs(turn Turn, from runInputMark, afterStep *int, answeredOnly bool) []timedUserInput {
	return collectTurnInputs(turn, from, afterStep, answeredOnly, false)
}

// Covered tool receipts no longer carry the own-agent answers. Retain those
// exact answers alongside steering at each original step boundary.
func orderedCheckpointInputs(turn Turn) []timedUserInput {
	var inputs []timedUserInput
	for step := 0; step <= len(turn.Steps); step++ {
		inputs = append(inputs, collectTurnInputs(turn, runInputMark{}, &step, true, true)...)
	}
	return inputs
}

func collectTurnInputs(turn Turn, from runInputMark, afterStep *int, answeredOnly, keepOwnAnswers bool) []timedUserInput {
	var inputs []timedUserInput
	for i := min(from.steering, len(turn.Steering)); i < len(turn.Steering); i++ {
		input := &turn.Steering[i]
		if afterStep != nil && input.AfterStep != *afterStep {
			continue
		}
		inputs = append(inputs, timedUserInput{at: input.AcceptedAt, key: "steering:" + input.RequestID, steering: input})
	}
	for i := range turn.Questions {
		question := &turn.Questions[i]
		if from.questions[question.QuestionID] == question.State || afterStep != nil && question.AfterStep != *afterStep ||
			!keepOwnAnswers && !questionNeedsContext(turn, *question) || answeredOnly && question.State != "answered" {
			continue
		}
		at := question.CreatedAt
		if question.AnsweredAt != nil {
			at = *question.AnsweredAt
		}
		inputs = append(inputs, timedUserInput{at: at, key: "question:" + question.QuestionID, question: question})
	}
	sort.SliceStable(inputs, func(i, j int) bool {
		if inputs[i].at.Equal(inputs[j].at) {
			return inputs[i].key < inputs[j].key
		}
		return inputs[i].at.Before(inputs[j].at)
	})
	return inputs
}

func turnInputs(turn Turn, from runInputMark, afterStep *int, answeredOnly bool) []inference.Message {
	var messages []inference.Message
	for _, input := range orderedTurnInputs(turn, from, afterStep, answeredOnly) {
		if input.steering != nil {
			if input.steering.PreviousOutput != "" {
				messages = append(messages, inference.Message{Role: "assistant", Content: input.steering.PreviousOutput})
			}
			messages = append(messages, turnUserMessage(Turn{Text: input.steering.Text, Attachments: input.steering.Attachments}))
		} else {
			messages = append(messages, questionContextMessage(*input.question))
		}
	}
	return messages
}

func newRunInputs(conv *conversation, run *activeTurn, from runInputMark) []inference.Message {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active == run {
		return turnInputs(conv.turns[len(conv.turns)-1], from, nil, true)
	}
	return nil
}
