// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"fmt"
	"strings"
	"unicode"
)

// questionPlaceholders lists generic filler questions per language.
var questionPlaceholders = map[string][]string{
	"en": {"placeholder", "todo", "tbd", "your question here", "question text"},
	"ru": {"текст вопроса", "заглушка"},
}

func isQuestionPlaceholder(text string) bool {
	for _, phrases := range questionPlaceholders {
		for _, phrase := range phrases {
			if text == phrase {
				return true
			}
		}
	}
	return false
}

// ValidateQuestionContent is an admission check, not a history-format rule.
// Old question/answer records must remain readable even if a provider once
// asked a placeholder. Never infer an answer or turn a rejection into consent.
func ValidateQuestionContent(prompts []QuestionPrompt) error {
	for _, q := range prompts {
		text := strings.ToLower(strings.TrimSpace(q.Question))
		text = strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
		letter := strings.ContainsFunc(text, unicode.IsLetter)
		placeholder := !letter || isQuestionPlaceholder(text)
		// A filler form: x / Stop with a / b and descriptions that repeat the
		// labels. Do not reject real questions about a/b or 1/2.
		if text == "x" || text == "stop" {
			if strings.EqualFold(strings.TrimSpace(q.Header), "x") && len(q.Options) == 2 {
				a, b := q.Options[0], q.Options[1]
				labels := (a.Label == "a" && b.Label == "b") || (a.Label == "1" && b.Label == "2")
				placeholder = placeholder || labels && (a.Description == "" || a.Description == a.Label) && (b.Description == "" || b.Description == b.Label)
			}
		}
		if placeholder {
			return fmt.Errorf("question contains a placeholder instead of a concrete missing user decision; no question was shown and no answer was given. Ask a complete meaningful question only if a decision is required; otherwise continue the task. Do not use question forms for status, examples, tests or dummy options")
		}
	}
	return nil
}
