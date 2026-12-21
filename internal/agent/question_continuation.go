// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"fmt"
	"reflect"
)

func cloneQuestionReply(reply *QuestionRecord) *QuestionRecord {
	if reply == nil {
		return nil
	}
	copy := cloneQuestions([]QuestionRecord{*reply}, 0)[0]
	return &copy
}

func equalQuestionReply(a, b *QuestionRecord) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.QuestionID == b.QuestionID && a.SessionID == b.SessionID && a.TurnID == b.TurnID &&
		a.RequestID == b.RequestID && reflect.DeepEqual(a.Answers, b.Answers)
}

func resumableQuestion(turn Turn, question QuestionRecord) bool {
	return question.State == "interrupted" && (turn.State == "interrupted" || turn.State == "running") &&
		(turn.Cause == "user_stop" || turn.Cause == "process_restart")
}

func questionTurnIsLatest(conv *conversation, turn Turn) bool {
	return len(conv.turns) > 0 && conv.turns[len(conv.turns)-1].ID == turn.ID
}

// A late answer lives in its continuation, not in the old turn. Native session
// cursors and context checkpoints hash those old records; rewriting one would
// invalidate already delivered history and force a full context bootstrap.
// Callers hold conv.mu. These projections never mutate the journal.
func projectQuestion(conv *conversation, turn Turn, question QuestionRecord) QuestionRecord {
	for _, later := range conv.turns {
		if reply := later.QuestionReply; reply != nil && reply.TurnID == turn.ID && reply.QuestionID == question.QuestionID {
			return cloneQuestions([]QuestionRecord{*reply}, conv.durable)[0]
		}
	}
	question = cloneQuestions([]QuestionRecord{question}, conv.durable)[0]
	question.Answerable = question.State == "waiting" ||
		(conv.meta.Internal == nil && questionTurnIsLatest(conv, turn) && resumableQuestion(turn, question))
	return question
}

func projectTurnQuestions(conv *conversation, turn Turn) []QuestionRecord {
	questions := make([]QuestionRecord, 0, len(turn.Questions))
	for _, question := range turn.Questions {
		questions = append(questions, projectQuestion(conv, turn, question))
	}
	return questions
}

func projectQuestionView(conv *conversation, turn *Turn) {
	turn.Questions = projectTurnQuestions(conv, *turn)
	for _, question := range turn.Questions {
		// The view has changed even though its original journal entry is intact.
		turn.Revision = max(turn.Revision, question.Revision)
	}
}

// Called under the conversation's durable-write gate, before idempotent turn
// admission. In particular, two different answers cannot both pass this check.
func validateQuestionReplyAdmission(conv *conversation, request SendRequest) error {
	reply := request.questionReply
	if reply == nil {
		return nil
	}
	if conv.meta.Internal != nil || reply.SessionID != conv.meta.ID || reply.RequestID != request.RequestID ||
		reply.State != "answered" || request.Text != questionContextMessage(*reply).Content {
		return &Error{Code: "invalid", Detail: "invalid question continuation"}
	}
	for _, turn := range conv.turns {
		for _, original := range turn.Questions {
			if original.RequestID == request.RequestID && original.QuestionID != reply.QuestionID {
				return &Error{Code: "conflict", Detail: "answer request_id already belongs to another question"}
			}
		}
	}
	for _, turn := range conv.turns {
		if turn.ID != reply.TurnID {
			continue
		}
		for _, original := range turn.Questions {
			if original.QuestionID != reply.QuestionID {
				continue
			}
			if err := validateQuestionAnswers(original.Questions, QuestionResponse{reply.RequestID, reply.Answers}); err != nil {
				return &Error{Code: "invalid", Detail: err.Error()}
			}
			current := projectQuestion(conv, turn, original)
			if current.State == "answered" {
				if equalQuestionReply(&current, reply) {
					return nil
				}
				return &Error{Code: "conflict", Detail: "this question already has a different answer receipt"}
			}
			if !current.Answerable || !resumableQuestion(turn, original) {
				return &Error{Code: "conflict", Detail: "this question cannot be continued"}
			}
			return nil
		}
	}
	return &Error{Code: "not_found", Detail: "question not found"}
}

func validateQuestionReplies(id string, turns []Turn) error {
	questions := map[string]QuestionRecord{}
	owners := map[string]Turn{}
	answered, requests := map[string]bool{}, map[string]bool{}
	for _, turn := range turns {
		if reply := turn.QuestionReply; reply != nil {
			original, exists := questions[reply.QuestionID]
			owner := owners[reply.QuestionID]
			if !exists || answered[reply.QuestionID] || requests[reply.RequestID] || !resumableQuestion(owner, original) ||
				reply.State != "answered" || reply.SessionID != id || reply.TurnID != owner.ID || reply.RequestID != turn.RequestID ||
				reply.AnsweredAt == nil || !reply.AnsweredAt.Equal(turn.AcceptedAt) || reply.Revision <= owner.Revision || reply.Revision > turn.Revision ||
				reply.Answerable || reply.Durable || turn.Text != questionContextMessage(*reply).Content ||
				validateQuestionAnswers(original.Questions, QuestionResponse{reply.RequestID, reply.Answers}) != nil {
				return fmt.Errorf("invalid saved question continuation")
			}
			want := original
			want.State, want.Error, want.RequestID, want.Answers = "answered", "", reply.RequestID, reply.Answers
			want.AnsweredAt, want.Revision, want.Answerable, want.Durable = reply.AnsweredAt, reply.Revision, false, false
			if !reflect.DeepEqual(want, *reply) {
				return fmt.Errorf("question continuation does not match its original prompt")
			}
			answered[reply.QuestionID], requests[reply.RequestID] = true, true
		}
		for _, question := range turn.Questions {
			if question.RequestID != "" && requests[question.RequestID] {
				return fmt.Errorf("duplicate question answer receipt")
			}
			questions[question.QuestionID], owners[question.QuestionID] = question, turn
			if question.State == "answered" {
				answered[question.QuestionID], requests[question.RequestID] = true, true
			}
		}
	}
	return nil
}
