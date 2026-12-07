// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type QuestionPrompt struct {
	ID         string           `json:"id"`
	Header     string           `json:"header"`
	Question   string           `json:"question"`
	Options    []QuestionOption `json:"options,omitempty"`
	Multiple   bool             `json:"multiple,omitempty"`
	AllowOther bool             `json:"allow_other"`
	Secret     bool             `json:"secret,omitempty"`
}

// NativeQuestionRequest is a clarification from one exact active native turn,
// never a request to authorize a command, file mutation, or other tool action.
type NativeQuestionRequest struct {
	ThreadID  string           `json:"thread_id"`
	TurnID    string           `json:"turn_id"`
	ItemID    string           `json:"item_id"`
	Questions []QuestionPrompt `json:"questions"`
	Blocking  bool             `json:"blocking"`
}

type QuestionAnswer struct {
	Answers []string `json:"answers"`
}

type NativeQuestionResponse struct {
	Answers map[string]QuestionAnswer `json:"answers"`
}
