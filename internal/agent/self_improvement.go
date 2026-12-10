// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

// Self-improvement: lessons from hard-won turns. A completed turn in which a
// capability failed and later succeeded with different arguments yields a
// lesson (capability, error signature, failing and working arguments, tags).
// While Smart Memory and self-improvement are on, the lesson is offered
// without any model call: in the tool observation when the same capability
// fails with the same error signature, and as a short list before a turn
// whose request shares tags with it. Switching either setting off suspends
// both; saved lessons are kept.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	lessonsFile        = "lessons.json"
	maxLessons         = 200
	maxLessonArgsBytes = 600
	maxLessonSignature = 160
	maxLessonGoalRunes = 200
	maxLessonTags      = 16
	maxLessonBookBytes = 4 << 20
)

// Lesson is one capability fix learned in a completed turn.
type Lesson struct {
	ID          string `json:"id"`
	Capability  string `json:"capability"`
	App         string `json:"app,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	Signature   string `json:"signature"`
	Error       string `json:"error"`
	FailedArgs  string `json:"failed_args,omitempty"`
	WorkingArgs string `json:"working_args"`
	// Previews are bounded, but identity/comparison uses the complete JSON.
	WorkingArgsHash      string    `json:"working_args_hash,omitempty"`
	FailedArgsTruncated  bool      `json:"failed_args_truncated,omitempty"`
	WorkingArgsTruncated bool      `json:"working_args_truncated,omitempty"`
	Goal                 string    `json:"goal,omitempty"`
	Tags                 []string  `json:"tags"`
	Hits                 int       `json:"hits,omitempty"`
	Created              time.Time `json:"created"`
	Updated              time.Time `json:"updated"`
	SourceSessionID      string    `json:"source_session_id,omitempty"`
	SourceTurnID         string    `json:"source_turn_id,omitempty"`
}

// lessonBook reads lessons saved by earlier versions; nothing writes it.
type lessonBook struct {
	path string
}

func (s *Service) lessons(sessionID string) *lessonBook {
	if s.memory == nil || s.memory.directory == "" {
		return nil
	}
	// Resolve the same immutable host-owned scope as normal Smart Memory.
	// Never infer an owner from model arguments or read the old unscoped book:
	// its provenance cannot prove which owner supplied each saved example.
	s.memory.mu.Lock()
	if s.memory.closed {
		s.memory.mu.Unlock()
		return nil
	}
	ownerStore, err := s.memory.storeForSessionLocked(sessionID)
	s.memory.mu.Unlock()
	if err != nil {
		return nil
	}
	return lessonBookForRoot(ownerStore.root)
}

func lessonBookForRoot(root string) *lessonBook {
	return &lessonBook{path: filepath.Join(root, lessonsFile)}
}

func (b *lessonBook) load() ([]Lesson, error) {
	data, err := securematerial.ReadBounded(b.path, maxLessonBookBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lessons []Lesson
	if err := json.Unmarshal(data, &lessons); err != nil {
		return nil, err
	}
	if len(lessons) > maxLessons {
		return nil, errors.New("lesson store exceeds entry limit")
	}
	shareable := lessons[:0]
	for _, lesson := range lessons {
		if lesson.Capability == "" || lesson.Signature == "" || len(lesson.ID) > 256 || len(lesson.ErrorCode) > 256 || len(lesson.SourceSessionID) > 256 || len(lesson.SourceTurnID) > 256 || len(lesson.WorkingArgsHash) > 64 || len(lesson.Capability) > 256 || len(lesson.App) > 256 ||
			utf8.RuneCountInString(lesson.Signature) > maxLessonSignature || utf8.RuneCountInString(lesson.Error) > maxLessonSignature+1 ||
			len(lesson.FailedArgs) > maxLessonArgsBytes+3 || len(lesson.WorkingArgs) > maxLessonArgsBytes+3 ||
			utf8.RuneCountInString(lesson.Goal) > maxLessonGoalRunes+1 || len(lesson.Tags) > maxLessonTags || lesson.Hits < 0 {
			return nil, errors.New("lesson store contains invalid bounded evidence")
		}
		for _, tag := range lesson.Tags {
			if utf8.RuneCountInString(tag) > 256 {
				return nil, errors.New("lesson tag exceeds limit")
			}
		}
		if !lessonMayBeShared(lesson) {
			continue
		}
		// Older books stored clipped JSON without identifying it as a preview.
		if strings.HasSuffix(lesson.FailedArgs, "…") && !json.Valid([]byte(lesson.FailedArgs)) {
			lesson.FailedArgsTruncated = true
		}
		if strings.HasSuffix(lesson.WorkingArgs, "…") && !json.Valid([]byte(lesson.WorkingArgs)) {
			lesson.WorkingArgsTruncated = true
		}
		shareable = append(shareable, lesson)
	}
	return shareable, nil
}

// selfImprovementActive is true only while Smart Memory and self-improvement
// are both on. A preference read failure counts as off.
func (s *Service) selfImprovementActive() bool {
	if !s.memoryEnabledWithoutInitialization() {
		return false
	}
	preference, ok := s.memory.preference.(SelfImprovementPreference)
	if !ok {
		return false
	}
	enabled, err := preference.SelfImprovement()
	return err == nil && enabled
}

// SetMemorySelfImprovement saves the self-improvement choice. It is refused
// while Smart Memory is off, when the control is inactive.
func (s *Service) SetMemorySelfImprovement(ctx context.Context, sessionID string, enabled bool) (MemoryStatus, error) {
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	if err := s.validateMemoryOwner(sessionID, true); err != nil {
		return MemoryStatus{}, err
	}
	if s.memory == nil || s.memory.preference == nil {
		return MemoryStatus{}, &Error{Code: "unavailable", Detail: "memory preference authority is unavailable"}
	}
	preference, ok := s.memory.preference.(SelfImprovementPreference)
	if !ok {
		return MemoryStatus{}, &Error{Code: "unavailable", Detail: "self-improvement is unavailable"}
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return MemoryStatus{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	if err := preference.SetSelfImprovement(enabled); err != nil {
		if errors.Is(err, inference.ErrSelfImprovementNeedsMemory) {
			return MemoryStatus{}, &Error{Code: "invalid", Detail: "turn on Smart Memory to change self-improvement"}
		}
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return s.memoryStatusLocked(ctx, sessionID)
}

// stepCapability names the capability a step called and its app, if any.
func stepCapability(step ToolStep) (string, string) {
	if step.Request != nil {
		if step.Request.Name == "apps.call" {
			var target struct {
				App  string `json:"app"`
				Tool string `json:"tool"`
			}
			if json.Unmarshal(step.Request.Args, &target) != nil || target.App == "" || target.Tool == "" {
				return "", ""
			}
			if step.Intent != nil && (step.Intent.App != target.App || step.Intent.Capability != target.Tool) {
				return "", ""
			}
			return target.Tool, target.App
		}
		// Prepared intents may contain generated refs rather than the model's
		// callable arguments. Keep built-in requests stable across admission.
		return step.Request.Name, ""
	}
	if step.Intent != nil && step.Intent.Capability != "" {
		return step.Intent.Capability, step.Intent.App
	}
	return "", ""
}

func stepArgs(step ToolStep) json.RawMessage {
	if step.Request != nil {
		return step.Request.Args
	}
	if step.Intent != nil && len(step.Intent.Args) > 0 {
		return step.Intent.Args
	}
	return nil
}

var (
	signatureQuoted = regexp.MustCompile(`"[^"]*"|'[^']*'|` + "`[^`]*`")
	signaturePath   = regexp.MustCompile(`([A-Za-z]:)?[\\/][^\s,;:)]+`)
	signatureHex    = regexp.MustCompile(`\b[0-9a-f]{8,}\b`)
	signatureNumber = regexp.MustCompile(`\d+`)
	signatureSpace  = regexp.MustCompile(`\s+`)
)

// errorSignature keeps the stable part of an error: quoted values, paths,
// hashes and numbers vary between attempts and are replaced by placeholders.
func errorSignature(err *ToolError) string {
	if err == nil {
		return ""
	}
	identity := err.Code
	if err.SchemaPath != "" {
		identity += " @ " + err.SchemaPath
	}
	text := strings.ToLower(err.Message)
	text = signatureQuoted.ReplaceAllString(text, "<v>")
	text = signaturePath.ReplaceAllString(text, "<path>")
	text = signatureHex.ReplaceAllString(text, "<hex>")
	text = signatureNumber.ReplaceAllString(text, "<n>")
	text = strings.ToLower(identity) + ": " + strings.TrimSpace(signatureSpace.ReplaceAllString(text, " "))
	if utf8.RuneCountInString(text) > maxLessonSignature {
		return clipRunes(text, maxLessonSignature-19) + " #" + memoryHash([]byte(text))[:16]
	}
	return text
}

func clipRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + "…"
}

func canonicalLessonArgs(raw json.RawMessage) string {
	if !json.Valid(raw) {
		return ""
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return ""
	}
	out, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(out)
}

func lessonArgsPreview(text string) string {
	if len(text) > maxLessonArgsBytes {
		cut := maxLessonArgsBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

// lessonWords splits text into lowercase tag words of at least three letters
// or digits in any script.
func lessonWords(text string) []string {
	var words []string
	for _, field := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(field) >= 3 {
			words = append(words, field)
		}
	}
	return words
}

func lessonTags(capability, app, code, goal string) []string {
	seen := map[string]bool{}
	var tags []string
	add := func(words []string) {
		for _, word := range words {
			if len(tags) < maxLessonTags && !seen[word] {
				seen[word] = true
				tags = append(tags, word)
			}
		}
	}
	add(lessonWords(capability))
	add(lessonWords(app))
	add(lessonWords(code))
	add(lessonWords(goal))
	return tags
}

// extractLessons finds, in a completed turn, each capability that failed
// with an error and later succeeded with different arguments.
func extractLessons(turn Turn, now time.Time) []Lesson {
	if turn.State != "completed" || lessonSensitiveText(turn.Text) {
		return nil
	}
	type failure struct {
		step ToolStep
		args string
	}
	failed := map[string]failure{}
	var lessons []Lesson
	seen := map[string]int{}
	for _, step := range turn.Steps {
		capability, app := stepCapability(step)
		if capability == "" {
			continue
		}
		target := app + "\x00" + capability
		args := canonicalLessonArgs(stepArgs(step))
		if step.Receipt == nil || step.State != "completed" && !(step.State == "failed" && !step.Receipt.OK) || step.ArgsTruncated || args == "" || lessonSensitiveText(args) {
			delete(failed, target)
			continue
		}
		if !step.Receipt.OK {
			// An uncertain failure may have executed; it teaches nothing.
			delete(failed, target)
			if step.Receipt.Error != nil && !step.Receipt.Error.Truncated && !step.Receipt.MayHaveExecuted && !lessonSensitiveText(step.Receipt.Error.Message) {
				failed[target] = failure{step: step, args: args}
			}
			continue
		}
		prior, ok := failed[target]
		delete(failed, target)
		if !ok || prior.args == args || !lessonSuccessfulReceipt(step) {
			continue
		}
		signature := errorSignature(prior.step.Receipt.Error)
		key := target + "\x00" + signature
		if signature == "" {
			continue
		}
		goal := clipRunes(strings.TrimSpace(turn.Text), maxLessonGoalRunes)
		lesson := Lesson{
			ID: automaticMemoryID("lesson", app, capability, signature), Capability: capability, App: app,
			ErrorCode: prior.step.Receipt.Error.Code, Signature: signature,
			Error:      clipRunes(prior.step.Receipt.Error.Message, maxLessonSignature),
			FailedArgs: lessonArgsPreview(prior.args), WorkingArgs: lessonArgsPreview(args), Goal: goal,
			WorkingArgsHash:     memoryHash([]byte(args)),
			FailedArgsTruncated: len(prior.args) > maxLessonArgsBytes, WorkingArgsTruncated: len(args) > maxLessonArgsBytes,
			Tags: lessonTags(capability, app, prior.step.Receipt.Error.Code, goal), Created: now, Updated: now,
		}
		if index, exists := seen[key]; exists {
			lessons[index] = lesson
		} else {
			seen[key] = len(lessons)
			lessons = append(lessons, lesson)
		}
	}
	return lessons
}

func describeLesson(lesson Lesson) string {
	var b strings.Builder
	b.WriteString(lesson.Capability)
	if lesson.App != "" {
		b.WriteString(" (app " + lesson.App + ")")
	}
	b.WriteString(" failed with \"")
	b.WriteString(lesson.Error)
	b.WriteString("\"")
	if lesson.FailedArgs != "" {
		b.WriteString(" for arguments ")
		if lesson.FailedArgsTruncated {
			b.WriteString("[truncated preview, not a complete call] ")
		}
		b.WriteString(lesson.FailedArgs)
	}
	b.WriteString(" and then succeeded with arguments ")
	if lesson.WorkingArgsTruncated {
		b.WriteString("[truncated preview, not a complete call] ")
	}
	b.WriteString(lesson.WorkingArgs)
	if lesson.Goal != "" {
		b.WriteString(" (goal: ")
		b.WriteString(lesson.Goal)
		b.WriteString(")")
	}
	return b.String()
}

// lessonCandidateNotice marks a successful call that fixed an earlier failure
// of the same capability in this turn. Keeping it is the agent's decision.
func (s *Service) lessonCandidateNotice(conv *conversation, step ToolStep) string {
	if step.Receipt == nil || !step.Receipt.OK || !s.selfImprovementActive() {
		return ""
	}
	conv.mu.Lock()
	if len(conv.turns) == 0 {
		conv.mu.Unlock()
		return ""
	}
	turn := conv.turns[len(conv.turns)-1]
	// The notice names memory.record; a mode without memory tools gets none.
	if !hasMemoryTools(turn.Mode) {
		conv.mu.Unlock()
		return ""
	}
	var steps []ToolStep
	for _, earlier := range turn.Steps {
		if earlier.ID == step.ID {
			break
		}
		steps = append(steps, earlier)
	}
	conv.mu.Unlock()
	turn.Steps, turn.State = append(steps, step), "completed"
	capability, app := stepCapability(step)
	hash := memoryHash([]byte(canonicalLessonArgs(stepArgs(step))))
	for _, lesson := range extractLessons(turn, time.Now().UTC()) {
		if lesson.Capability == capability && lesson.App == app && lesson.WorkingArgsHash == hash {
			return "Self-improvement: this call fixed the earlier " + capability + " error of this turn. To keep the fix for later turns, save it with memory.record."
		}
	}
	return ""
}

// callLessonsTool reads the lesson book of this conversation's owner.
func (s *Service) callLessonsTool(scope CallScope, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.Limit <= 0 || args.Limit > 20 {
		args.Limit = 10
	}
	if !s.selfImprovementActive() {
		return nil, &Error{Code: "disabled", Detail: "self-improvement is off in the user's settings"}
	}
	book := s.lessons(scope.SessionID)
	if book == nil {
		return nil, &Error{Code: "unavailable", Detail: "the lesson book is unavailable"}
	}
	lessons, err := book.load()
	if err != nil {
		return nil, &Error{Code: "storage", Detail: err.Error()}
	}
	query := strings.ToLower(strings.TrimSpace(args.Query))
	var matched []Lesson
	for _, lesson := range lessons {
		// An older book may hold credential examples; they never reach the model.
		if !lessonMayBeShared(lesson) {
			continue
		}
		text := strings.ToLower(strings.Join(append([]string{lesson.Capability, lesson.App, lesson.ErrorCode, lesson.Error, lesson.Goal}, lesson.Tags...), " "))
		if query == "" || strings.Contains(text, query) {
			matched = append(matched, lesson)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Updated.After(matched[j].Updated) })
	type entry struct {
		ID         string    `json:"id"`
		Capability string    `json:"capability"`
		App        string    `json:"app,omitempty"`
		Summary    string    `json:"summary"`
		Updated    time.Time `json:"updated"`
		Hits       int       `json:"hits,omitempty"`
		Session    string    `json:"source_session_id,omitempty"`
		Turn       string    `json:"source_turn_id,omitempty"`
	}
	out := struct {
		Lessons []entry `json:"lessons"`
		Total   int     `json:"total"`
	}{Lessons: []entry{}, Total: len(matched)}
	for _, lesson := range matched {
		if len(out.Lessons) == args.Limit {
			break
		}
		out.Lessons = append(out.Lessons, entry{ID: lesson.ID, Capability: lesson.Capability, App: lesson.App, Summary: describeLesson(lesson),
			Updated: lesson.Updated, Hits: lesson.Hits, Session: lesson.SourceSessionID, Turn: lesson.SourceTurnID})
	}
	return json.Marshal(out)
}
