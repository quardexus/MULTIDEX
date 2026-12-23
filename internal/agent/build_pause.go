// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// Asked when a model announces the next step of a build and sends no call; FINAL keeps its reply.
const buildPauseNotice = "[Multidex] Your last reply has no tool call, so this turn would end here with the work unfinished. To continue, send the next tool call now as one JSON object. If you must stop because you wait for the user, were told to stop or have already answered, reply with the single word FINAL and your last reply stays as the answer."

const (
	maxBuildPauses  = 3
	buildPauseRunes = 1000 // a longer text is a report
)

type buildPause struct {
	count     int
	afterStep int    // steps at the last question: without a new one it is not repeated
	asked     bool   // the reply to the question is awaited
	said      string // shown already, waits for its place: the next step or the answer
}

// due reports a short text right after a step that only a call can follow, never a reply to a new message.
func (p *buildPause) due(conv *conversation, run *activeTurn, mode, text string) bool {
	if !hasAutomaticMemory(mode) || p.count >= maxBuildPauses || strings.TrimSpace(text) == "" ||
		strings.ContainsAny(text, "?？؟") || utf8.RuneCountInString(text) > buildPauseRunes {
		return false
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || conv.live.Stopping || run.cause != "" || conv.storageError != "" || systemWorker(conv.meta) {
		return false
	}
	turn := conv.turns[len(conv.turns)-1]
	steps := len(turn.Steps)
	if steps == 0 || steps == p.afterStep || !ownAgentTurn(turn) {
		return false
	}
	for _, input := range turn.Steering {
		if input.AfterStep == steps {
			return false
		}
	}
	activity := turnActivity(turn)
	last := turn.Steps[steps-1]
	return callRefused(last) || activity != nil && activity.Mode == "build" && preparesNextStep(last)
}

// callRefused reports a reply that was meant as a call and had the wrong format.
func callRefused(step ToolStep) bool {
	return step.State == "rejected" && step.Request == nil && step.Receipt != nil && step.Receipt.Error != nil && step.Receipt.Error.Code == "invalid_tool_call"
}

// preparesNextStep reports a completed build step that leaves nothing to stop at.
func preparesNextStep(step ToolStep) bool {
	if step.Request == nil || step.State != "completed" || step.Receipt == nil || !step.Receipt.OK || step.Receipt.MayHaveExecuted {
		return false
	}
	var result struct {
		State string `json:"state"`
		Built bool   `json:"built"`
	}
	_ = json.Unmarshal(step.Receipt.Result, &result)
	switch step.Request.Name {
	case "activity.set", "instructions.read", "apps.stage":
		return true
	case "projects.plan", "projects.configure", "projects.status":
		return result.State == "ready"
	case "apps.build":
		return result.Built
	}
	return false
}

func (p *buildPause) ask(conv *conversation, run *activeTurn, messages []inference.Message, text string) []inference.Message {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	p.count, p.asked, p.said = p.count+1, true, text
	p.afterStep = len(conv.turns[len(conv.turns)-1].Steps)
	return append(messages, inference.Message{Role: "assistant", Content: text}, inference.Message{Role: "user", Content: buildPauseNotice})
}

// reply puts what the model has said before the question ahead of its next text.
func (p *buildPause) reply(text string) string {
	if p.asked {
		text = withoutFinalWord(text)
	}
	return joinReplies(p.said, text)
}

// draft is reply for a text that is still arriving.
func (p *buildPause) draft(text string) string {
	word := strings.Trim(text, finalWordMarks)
	if p.asked && (strings.HasPrefix("FINAL", strings.ToUpper(word)) || strings.HasPrefix(p.said, word)) {
		return p.said
	}
	return p.reply(text)
}

// settle forgets the text once it has its place.
func (p *buildPause) settle(conv *conversation) {
	conv.mu.Lock()
	p.asked, p.said = false, ""
	conv.mu.Unlock()
}

const finalWordMarks = " \t\r\n.!:*_`\"'"

func withoutFinalWord(text string) string {
	first, rest, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if strings.EqualFold(strings.Trim(first, finalWordMarks), "FINAL") {
		return strings.TrimSpace(rest)
	}
	return text
}

func joinReplies(said, text string) string {
	switch before, after := strings.TrimSpace(said), strings.TrimSpace(text); {
	case before == "" || strings.HasPrefix(after, before):
		return text
	case after == "" || before == after:
		return said
	default:
		return before + "\n\n" + after
	}
}
