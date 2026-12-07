// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

const maxQuestionGroups = 16
const maxQuestionHistoryBytes = 128 << 10

type QuestionRecord struct {
	QuestionID     string                              `json:"question_id"`
	SessionID      string                              `json:"session_id"`
	TurnID         string                              `json:"turn_id"`
	StepID         string                              `json:"step_id,omitempty"`
	AfterStep      int                                 `json:"after_step"`
	Source         string                              `json:"source"`
	State          string                              `json:"state"`
	Questions      []inference.QuestionPrompt          `json:"questions"`
	Blocking       bool                                `json:"blocking"`
	NativeThreadID string                              `json:"native_thread_id,omitempty"`
	NativeTurnID   string                              `json:"native_turn_id,omitempty"`
	NativeItemID   string                              `json:"native_item_id,omitempty"`
	CreatedAt      time.Time                           `json:"created_at"`
	AnsweredAt     *time.Time                          `json:"answered_at,omitempty"`
	RequestID      string                              `json:"request_id,omitempty"`
	Answers        map[string]inference.QuestionAnswer `json:"answers,omitempty"`
	Error          string                              `json:"error,omitempty"`
	Revision       uint64                              `json:"revision"`
	Durable        bool                                `json:"durable"`
	Answerable     bool                                `json:"answerable,omitempty"` // derived view, never an execution authority
}

type QuestionResponse struct {
	RequestID string                              `json:"request_id"`
	Answers   map[string]inference.QuestionAnswer `json:"answers"`
}

type QuestionList struct {
	Questions []QuestionRecord `json:"questions"`
	Truncated bool             `json:"truncated,omitempty"`
}

func cloneQuestions(records []QuestionRecord, durable uint64) []QuestionRecord {
	out := append([]QuestionRecord(nil), records...)
	for i := range out {
		out[i].Questions = cloneQuestionPrompts(out[i].Questions)
		out[i].Answers = cloneQuestionAnswers(out[i].Answers)
		out[i].Durable = out[i].Revision <= durable
		if out[i].AnsweredAt != nil {
			value := *out[i].AnsweredAt
			out[i].AnsweredAt = &value
		}
	}
	return out
}

func cloneQuestionPrompts(prompts []inference.QuestionPrompt) []inference.QuestionPrompt {
	out := append([]inference.QuestionPrompt(nil), prompts...)
	for i := range out {
		out[i].Options = append([]inference.QuestionOption(nil), out[i].Options...)
	}
	return out
}

func cloneQuestionAnswers(answers map[string]inference.QuestionAnswer) map[string]inference.QuestionAnswer {
	if answers == nil {
		return nil
	}
	out := make(map[string]inference.QuestionAnswer, len(answers))
	for key, value := range answers {
		out[key] = inference.QuestionAnswer{Answers: append([]string(nil), value.Answers...)}
	}
	return out
}

func boundedQuestionText(text string, limit int, required bool) bool {
	return utf8.ValidString(text) && len(text) <= limit && (!required || strings.TrimSpace(text) != "")
}

func validateQuestionPrompts(prompts []inference.QuestionPrompt) error {
	// Claude's native AskUserQuestion supports four prompts. The own-agent
	// user.ask schema deliberately keeps its smaller three-question form.
	if len(prompts) < 1 || len(prompts) > 4 {
		return fmt.Errorf("questions must contain one to four prompts")
	}
	seen := map[string]bool{}
	for _, prompt := range prompts {
		if !legacyIDPattern.MatchString(prompt.ID) || seen[prompt.ID] || !boundedQuestionText(prompt.Header, 160, false) ||
			!boundedQuestionText(prompt.Question, 2048, true) || len(prompt.Options) > 8 || len(prompt.Options) == 0 && !prompt.AllowOther {
			return fmt.Errorf("invalid question id, text or options")
		}
		seen[prompt.ID] = true
		labels := map[string]bool{}
		for _, option := range prompt.Options {
			if !boundedQuestionText(option.Label, 256, true) || !boundedQuestionText(option.Description, 1024, false) || labels[option.Label] {
				return fmt.Errorf("question options require distinct bounded labels and descriptions")
			}
			labels[option.Label] = true
		}
	}
	raw, _ := json.Marshal(prompts)
	if len(raw) > 8<<10 {
		return fmt.Errorf("question prompt exceeds 8 KiB")
	}
	return nil
}

func validateQuestionAnswers(prompts []inference.QuestionPrompt, response QuestionResponse) error {
	if !legacyIDPattern.MatchString(response.RequestID) || len(response.Answers) != len(prompts) {
		return fmt.Errorf("request_id and an answer for every question are required")
	}
	for _, prompt := range prompts {
		answer, ok := response.Answers[prompt.ID]
		if !ok || len(answer.Answers) == 0 || len(answer.Answers) > 8 || !prompt.Multiple && len(answer.Answers) != 1 {
			return fmt.Errorf("invalid answer count for question %q", prompt.ID)
		}
		seen := map[string]bool{}
		for _, text := range answer.Answers {
			if !boundedQuestionText(text, 4096, true) || seen[text] {
				return fmt.Errorf("answers require distinct bounded nonempty text")
			}
			seen[text] = true
			if !prompt.AllowOther {
				found := false
				for _, option := range prompt.Options {
					found = found || text == option.Label
				}
				if !found {
					return fmt.Errorf("question %q requires one of its listed options", prompt.ID)
				}
			}
		}
	}
	raw, _ := json.Marshal(response)
	if len(raw) > 16<<10 {
		return fmt.Errorf("question answers exceed 16 KiB")
	}
	return nil
}

func validateTurnQuestions(turn Turn) error {
	if len(turn.Questions) > maxQuestionGroups {
		return fmt.Errorf("too many question groups")
	}
	seen, answered := map[string]bool{}, map[string]bool{}
	for _, question := range turn.Questions {
		if !strings.HasPrefix(question.QuestionID, "question-") || !legacyIDPattern.MatchString(question.QuestionID) || seen[question.QuestionID] ||
			!sessionName.MatchString(question.SessionID) || question.TurnID != turn.ID || question.CreatedAt.IsZero() || question.Revision == 0 || question.Revision > turn.Revision ||
			question.AfterStep < 0 || question.AfterStep > len(turn.Steps) || question.Source != "own" && question.Source != "native" || validateQuestionPrompts(question.Questions) != nil {
			return fmt.Errorf("invalid saved user question")
		}
		seen[question.QuestionID] = true
		switch question.State {
		case "waiting", "interrupted":
			if question.RequestID != "" || question.AnsweredAt != nil || len(question.Answers) != 0 {
				return fmt.Errorf("unanswered question contains answer receipt")
			}
		case "answered":
			if question.AnsweredAt == nil || question.AnsweredAt.IsZero() || answered[question.RequestID] || validateQuestionAnswers(question.Questions, QuestionResponse{question.RequestID, question.Answers}) != nil {
				return fmt.Errorf("invalid saved question answer")
			}
			answered[question.RequestID] = true
		default:
			return fmt.Errorf("invalid question state")
		}
	}
	return questionHistorySize(turn.Questions)
}

func questionHistorySize(questions []QuestionRecord) error {
	raw, _ := json.Marshal(questions)
	if len(raw) > maxQuestionHistoryBytes {
		return fmt.Errorf("question history exceeds 128 KiB in this turn")
	}
	return nil
}

func waitingQuestions(turn Turn) bool {
	for _, question := range turn.Questions {
		if question.State == "waiting" {
			return true
		}
	}
	return false
}

func interruptTurnQuestions(turn *Turn, reason string) {
	turn.Questions = cloneQuestions(turn.Questions, 0)
	for i := range turn.Questions {
		if turn.Questions[i].State == "waiting" {
			turn.Questions[i].State, turn.Questions[i].Error = "interrupted", reason
			turn.Questions[i].Revision = turn.Revision
		}
	}
}

func (s *Service) questionConversation(id string) (*conversation, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	s.ensureConversationRecovery(id)
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.legacy != nil || systemWorker(conv.meta) {
		return nil, &Error{Code: "read_only", Detail: "this conversation does not support interactive questions"}
	}
	if conv.storageError != "" {
		return nil, &Error{Code: "storage", Detail: conv.storageError}
	}
	return conv, nil
}

func (s *Service) Questions(id string) (QuestionList, error) {
	conv, err := s.questionConversation(id)
	if err != nil {
		return QuestionList{}, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	list := QuestionList{Questions: []QuestionRecord{}}
	for i := len(conv.turns) - 1; i >= 0; i-- {
		questions := projectTurnQuestions(conv, conv.turns[i])
		for j := len(questions) - 1; j >= 0; j-- {
			if len(list.Questions) == 64 {
				list.Truncated = true
				break
			}
			list.Questions = append(list.Questions, questions[j])
		}
		if list.Truncated {
			break
		}
	}
	return list, nil
}

func (s *Service) Question(id, questionID string) (QuestionRecord, error) {
	conv, err := s.questionConversation(id)
	if err != nil {
		return QuestionRecord{}, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	for _, turn := range conv.turns {
		for _, question := range projectTurnQuestions(conv, turn) {
			if question.QuestionID == questionID {
				return cloneQuestions([]QuestionRecord{question}, conv.durable)[0], nil
			}
		}
	}
	return QuestionRecord{}, &Error{Code: "not_found", Detail: "question not found"}
}

// AnswerQuestion commits before waking either the Multidex tool or native RPC.
// Their cancellation does not erase a user's already persisted answer.
func (s *Service) AnswerQuestion(id, questionID string, response QuestionResponse) (QuestionRecord, error) {
	conv, err := s.questionConversation(id)
	if err != nil {
		return QuestionRecord{}, err
	}
	var result QuestionRecord
	var wake chan struct{}
	var continuation *SendRequest
	var profile inference.GenerationProfile
	err = func() error {
		s.admissions.RLock()
		defer s.admissions.RUnlock()
		if s.isClosed() {
			return &Error{Code: "closed", Detail: "conversation service is closed"}
		}
		conv.writes.Lock()
		defer conv.writes.Unlock()
		conv.mu.Lock()
		if conv.storageError != "" {
			message := conv.storageError
			conv.mu.Unlock()
			return &Error{Code: "storage", Detail: message}
		}
		for turnIndex, old := range conv.turns {
			for questionIndex, question := range old.Questions {
				if question.QuestionID != questionID {
					continue
				}
				question = projectQuestion(conv, old, question)
				if err := validateQuestionAnswers(question.Questions, response); err != nil {
					conv.mu.Unlock()
					return &Error{Code: "invalid", Detail: err.Error()}
				}
				if question.State == "answered" {
					if question.RequestID != response.RequestID || !reflect.DeepEqual(question.Answers, response.Answers) {
						conv.mu.Unlock()
						return &Error{Code: "conflict", Detail: "this question already has a different answer receipt"}
					}
					result = cloneQuestions([]QuestionRecord{question}, conv.durable)[0]
					conv.mu.Unlock()
					if !result.Durable {
						return &Error{Code: "storage", Detail: "answer is not durably saved"}
					}
					return nil
				}
				if question.State == "interrupted" && question.Answerable {
					question.State, question.RequestID, question.Error = "answered", response.RequestID, ""
					question.Answers = cloneQuestionAnswers(response.Answers)
					question.Answerable, question.Durable = false, false
					route := executionTurn(old)
					continuation = &SendRequest{RequestID: response.RequestID, Text: questionContextMessage(question).Content,
						Provider: route.Provider, Model: route.Model, Effort: route.Effort, AgentMode: route.AgentMode,
						Fallback: cloneFallback(old.Fallback), questionReply: &question}
					profile = old.RequestedProfile
					conv.mu.Unlock()
					return nil
				}
				if question.State != "waiting" || conv.active == nil || conv.active.id != old.ID || conv.live.Stopping {
					conv.mu.Unlock()
					return &Error{Code: "conflict", Detail: "this question is no longer waiting for an answer"}
				}
				for _, prior := range conv.turns {
					if _, exists := acceptedTurnRequest(prior, response.RequestID); exists {
						conv.mu.Unlock()
						return &Error{Code: "conflict", Detail: "answer request_id already belongs to another input"}
					}
					for _, other := range prior.Questions {
						if other.RequestID == response.RequestID {
							conv.mu.Unlock()
							return &Error{Code: "conflict", Detail: "answer request_id already belongs to another question"}
						}
					}
				}
				run := conv.active
				turn := old
				turn.Questions = cloneQuestions(turn.Questions, 0)
				answer := &turn.Questions[questionIndex]
				now := time.Now().UTC()
				answer.State, answer.RequestID, answer.AnsweredAt = "answered", response.RequestID, &now
				answer.Answers = cloneQuestionAnswers(response.Answers)
				answer.Revision = conv.revision + 1
				if err := questionHistorySize(turn.Questions); err != nil {
					conv.mu.Unlock()
					return &Error{Code: "invalid", Detail: err.Error()}
				}
				conv.revision++
				turn.Revision = conv.revision
				conv.turns[turnIndex] = turn
				if !waitingQuestions(turn) {
					conv.live.Phase = ""
				}
				conv.mu.Unlock()
				if err := s.saveQuestionTurn(conv, run, turn); err != nil {
					return err
				}
				conv.mu.Lock()
				wake = run.questionWaiters[questionID]
				delete(run.questionWaiters, questionID)
				result = cloneQuestions([]QuestionRecord{*answer}, conv.durable)[0]
				conv.mu.Unlock()
				return nil
			}
		}
		conv.mu.Unlock()
		return &Error{Code: "not_found", Detail: "question not found"}
	}()
	if err != nil {
		return QuestionRecord{}, err
	}
	if continuation != nil {
		// Admission rechecks the question while holding the write gate. The answer
		// and continuation are one durable record; an acknowledgement retry cannot
		// start another turn, even across a process restart.
		s.admissions.RLock()
		accepted, err := s.admitPrepared(id, *continuation, profile, false)
		s.admissions.RUnlock()
		if err != nil {
			return QuestionRecord{}, err
		}
		if !accepted.Replayed {
			s.publish(Event{SessionID: id, TurnID: accepted.TurnID, Revision: accepted.Revision})
		}
		return s.Question(id, questionID)
	}
	if wake != nil {
		close(wake)
	}
	s.publishQueueChange(conv)
	return result, nil
}

// Caller holds the durable-write gate and conv.writes, but not conv.mu.
func (s *Service) saveQuestionTurn(conv *conversation, run *activeTurn, turn Turn) error {
	err := s.store.save(conv.meta.ID, turn)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if err != nil {
		conv.storageError = err.Error()
		if conv.active == run {
			run.cause = "storage_error"
			run.cancel()
		}
		return &Error{Code: "storage", Detail: err.Error()}
	}
	conv.durable = turn.Revision
	return nil
}

func (s *Service) askQuestion(ctx context.Context, conv *conversation, run *activeTurn, proposed QuestionRecord) (QuestionRecord, error) {
	if err := validateQuestionPrompts(proposed.Questions); err != nil {
		return QuestionRecord{}, &Error{Code: "invalid", Detail: err.Error()}
	}
	var wake chan struct{}
	var existing *QuestionRecord
	err := func() error {
		s.admissions.RLock()
		defer s.admissions.RUnlock()
		if s.isClosed() || ctx.Err() != nil {
			return context.Canceled
		}
		conv.writes.Lock()
		defer conv.writes.Unlock()
		conv.mu.Lock()
		if conv.active != run || conv.live.Stopping || conv.storageError != "" {
			conv.mu.Unlock()
			return context.Canceled
		}
		turn := conv.turns[len(conv.turns)-1]
		for _, question := range turn.Questions {
			if question.QuestionID != proposed.QuestionID {
				continue
			}
			if !reflect.DeepEqual(question.Questions, proposed.Questions) {
				conv.mu.Unlock()
				return &Error{Code: "conflict", Detail: "question identity already has different prompts"}
			}
			copy := cloneQuestions([]QuestionRecord{question}, conv.durable)[0]
			existing = &copy
			wake = run.questionWaiters[question.QuestionID]
			conv.mu.Unlock()
			return nil
		}
		if len(turn.Questions) >= maxQuestionGroups {
			conv.mu.Unlock()
			return &Error{Code: "invalid", Detail: "this turn already asked 16 question groups"}
		}
		// Apply content quality only to a new admission. Existing durable
		// records (including old provider mistakes) remain readable/answerable.
		if err := inference.ValidateQuestionContent(proposed.Questions); err != nil {
			conv.mu.Unlock()
			return &Error{Code: "invalid", Detail: err.Error()}
		}
		proposed.SessionID, proposed.TurnID, proposed.AfterStep = conv.meta.ID, run.id, len(turn.Steps)
		proposed.State, proposed.CreatedAt, proposed.Revision = "waiting", time.Now().UTC(), conv.revision+1
		proposed.Questions = cloneQuestionPrompts(proposed.Questions)
		turn.Questions = append(cloneQuestions(turn.Questions, 0), proposed)
		if err := questionHistorySize(turn.Questions); err != nil {
			conv.mu.Unlock()
			return &Error{Code: "invalid", Detail: err.Error()}
		}
		conv.revision++
		turn.Revision = conv.revision
		conv.turns[len(conv.turns)-1] = turn
		conv.live.Phase = "waiting_user"
		if run.questionWaiters == nil {
			run.questionWaiters = map[string]chan struct{}{}
		}
		wake = make(chan struct{})
		run.questionWaiters[proposed.QuestionID] = wake
		conv.mu.Unlock()
		return s.saveQuestionTurn(conv, run, turn)
	}()
	if err != nil {
		return QuestionRecord{}, err
	}
	if existing != nil && existing.State != "waiting" {
		if existing.State == "answered" && existing.Durable {
			return *existing, nil
		}
		return QuestionRecord{}, &Error{Code: "conflict", Detail: "question is no longer waiting"}
	}
	s.publishQueueChange(conv)
	select {
	case <-ctx.Done():
		s.interruptQuestion(conv, run, proposed.QuestionID, ctx.Err().Error())
		return QuestionRecord{}, ctx.Err()
	case <-wake:
	}
	return s.Question(conv.meta.ID, proposed.QuestionID)
}

func (s *Service) interruptQuestion(conv *conversation, run *activeTurn, questionID, reason string) {
	changed := func() bool {
		s.admissions.RLock()
		defer s.admissions.RUnlock()
		// Lifetime cancellation precedes Close's exclusive write barrier. Keep
		// this waiting record intact for restart; ordinary turn cancellation
		// still records its interruption while the service remains alive.
		if s.isClosed() || s.ctx.Err() != nil {
			return false
		}
		conv.writes.Lock()
		defer conv.writes.Unlock()
		conv.mu.Lock()
		if conv.active != run {
			conv.mu.Unlock()
			return false
		}
		turn := conv.turns[len(conv.turns)-1]
		turn.Questions = cloneQuestions(turn.Questions, 0)
		for i := range turn.Questions {
			question := &turn.Questions[i]
			if question.QuestionID != questionID || question.State != "waiting" {
				continue
			}
			question.State, question.Error = "interrupted", reason
			conv.revision++
			turn.Revision, question.Revision = conv.revision, conv.revision
			conv.turns[len(conv.turns)-1] = turn
			delete(run.questionWaiters, questionID)
			if !waitingQuestions(turn) {
				conv.live.Phase = ""
			}
			conv.mu.Unlock()
			_ = s.saveQuestionTurn(conv, run, turn)
			return true
		}
		conv.mu.Unlock()
		return false
	}()
	if changed {
		s.publishQueueChange(conv)
	}
}
