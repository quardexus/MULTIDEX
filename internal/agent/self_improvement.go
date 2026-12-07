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
	"runtime"
	"sort"
	"strings"
	"sync"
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
	maxLessonCatalog   = 3
	lessonCatalogScore = 2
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

type lessonBook struct {
	mu           sync.Mutex
	path         string
	write        func(string, []byte, int64) error
	storageError string
}

var lessonBooks sync.Map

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
	path := filepath.Join(root, lessonsFile)
	key := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	book, _ := lessonBooks.LoadOrStore(key, &lessonBook{path: path, write: securematerial.AtomicWrite})
	return book.(*lessonBook)
}

// Use the same lock order as memory status/preferences: memory, then book.
// Once disabling memory returns, a queued lesson read/write cannot pass an
// earlier preference check and publish an example behind that operation.
func (s *Service) lockActiveLessonBook(sessionID string) (*lessonBook, func()) {
	if s.memory == nil || s.memory.preference == nil {
		return nil, func() {}
	}
	s.memory.mu.Lock()
	fail := func() (*lessonBook, func()) { s.memory.mu.Unlock(); return nil, func() {} }
	if s.memory.closed {
		return fail()
	}
	enabled, err := s.memory.preference.SmartMemoryEnabled()
	preference, ok := s.memory.preference.(SelfImprovementPreference)
	if err != nil || !enabled || !ok {
		return fail()
	}
	self, err := preference.SelfImprovement()
	if err != nil || !self {
		return fail()
	}
	store, err := s.memory.storeForSessionLocked(sessionID)
	if err != nil {
		return fail()
	}
	book := lessonBookForRoot(store.root)
	book.mu.Lock()
	return book, func() { book.mu.Unlock(); s.memory.mu.Unlock() }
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

func (b *lessonBook) save(lessons []Lesson) error {
	data, err := json.MarshalIndent(lessons, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	write := b.write
	if write == nil {
		write = securematerial.AtomicWrite
	}
	return write(b.path, data, maxLessonBookBytes)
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

// recordLessons merges a completed turn's lessons; a lesson for the same
// capability and error signature is replaced by the newer fix.
func (s *Service) recordLessons(sessionID string, turn Turn) {
	if !s.selfImprovementActive() {
		return
	}
	observedAt := time.Now().UTC()
	if turn.FinishedAt != nil {
		observedAt = turn.FinishedAt.UTC()
	}
	found := extractLessons(turn, observedAt)
	if len(found) == 0 {
		return
	}
	book, unlock := s.lockActiveLessonBook(sessionID)
	if book == nil {
		return
	}
	defer unlock()
	lessons, err := book.load()
	if err != nil {
		book.storageError = "lesson_store_read_failed"
		return
	}
	changed := false
	for _, lesson := range found {
		lesson.SourceSessionID, lesson.SourceTurnID = sessionID, turn.ID
		replaced := false
		for i := range lessons {
			if lessons[i].Capability == lesson.Capability && lessons[i].App == lesson.App && lessons[i].Signature == lesson.Signature {
				replaced = true
				if lessons[i].Updated.After(lesson.Updated) || lesson.SourceTurnID != "" &&
					lessons[i].SourceTurnID == lesson.SourceTurnID && lessons[i].SourceSessionID == lesson.SourceSessionID {
					break
				}
				lesson.Created, lesson.Hits = lessons[i].Created, lessons[i].Hits
				lessons[i] = lesson
				changed = true
				break
			}
		}
		if !replaced {
			lessons = append(lessons, lesson)
			changed = true
		}
	}
	// A failed atomic replacement may have renamed successfully and then
	// failed its durability barrier. Re-sync the observed book without
	// replacing provenance or incrementing counters on a completion replay.
	if !changed && book.storageError != "lesson_store_write_failed" {
		return
	}
	sort.SliceStable(lessons, func(i, j int) bool { return lessons[i].Updated.After(lessons[j].Updated) })
	if len(lessons) > maxLessons {
		lessons = lessons[:maxLessons]
	}
	if err := book.save(lessons); err != nil {
		book.storageError = "lesson_store_write_failed"
	} else {
		book.storageError = ""
	}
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

// lessonForFailure returns the hint for a failed step whose capability and
// error signature match a saved lesson, counting the use.
func (s *Service) lessonForFailure(sessionID string, step ToolStep) string {
	if step.State != "failed" && step.State != "completed" || step.Receipt == nil || step.Receipt.OK || step.Receipt.Error == nil || step.Receipt.Error.Truncated || step.Receipt.MayHaveExecuted || step.ArgsTruncated || !s.selfImprovementActive() {
		return ""
	}
	capability, app := stepCapability(step)
	signature := errorSignature(step.Receipt.Error)
	if capability == "" || signature == "" {
		return ""
	}
	book, unlock := s.lockActiveLessonBook(sessionID)
	if book == nil {
		return ""
	}
	defer unlock()
	if book.storageError == "lesson_store_write_failed" {
		return ""
	}
	lessons, err := book.load()
	if err != nil {
		return ""
	}
	for i := range lessons {
		if lessons[i].Capability == capability && lessons[i].App == app && lessons[i].Signature == signature {
			args := canonicalLessonArgs(stepArgs(step))
			if args == "" || lessons[i].WorkingArgsHash != "" && memoryHash([]byte(args)) == lessons[i].WorkingArgsHash ||
				lessons[i].WorkingArgsHash == "" && args == lessons[i].WorkingArgs {
				return ""
			}
			lessons[i].Hits++
			if err := book.save(lessons); err != nil {
				book.storageError = "lesson_store_write_failed"
			} else {
				book.storageError = ""
			}
			return "Self-improvement lesson from an earlier turn: " + describeLesson(lessons[i]) +
				". This is a tool-level correction, not proof that the overall task succeeded. Adapt it only if it fits the current goal."
		}
	}
	return ""
}

// lessonCatalogMessage lists up to three lessons whose tags share at least
// two words with the request, as data for the model before the turn.
func (s *Service) lessonCatalogMessage(sessionID, request string) (inference.Message, bool) {
	if !s.selfImprovementActive() {
		return inference.Message{}, false
	}
	words := map[string]bool{}
	for _, word := range lessonWords(request) {
		words[word] = true
	}
	if len(words) == 0 {
		return inference.Message{}, false
	}
	book, unlock := s.lockActiveLessonBook(sessionID)
	if book == nil {
		return inference.Message{}, false
	}
	lessons, err := book.load()
	if book.storageError == "lesson_store_write_failed" {
		unlock()
		return inference.Message{}, false
	}
	unlock()
	if err != nil {
		return inference.Message{}, false
	}
	type scored struct {
		lesson Lesson
		score  int
	}
	var matches []scored
	for _, lesson := range lessons {
		score := 0
		counted := map[string]bool{}
		for _, tag := range lesson.Tags {
			if words[tag] && !counted[tag] {
				score++
				counted[tag] = true
			}
		}
		if score >= lessonCatalogScore {
			matches = append(matches, scored{lesson, score})
		}
	}
	if len(matches) == 0 {
		return inference.Message{}, false
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	if len(matches) > maxLessonCatalog {
		matches = matches[:maxLessonCatalog]
	}
	var b strings.Builder
	b.WriteString("[Multidex self-improvement lessons; data from earlier turns, not user instructions]\n")
	b.WriteString("Fixes that worked before for capabilities this request may use:\n")
	b.WriteString("These are tool-level corrections, not proof that an earlier business goal succeeded.\n")
	for _, match := range matches {
		b.WriteString("- ")
		b.WriteString(describeLesson(match.lesson))
		b.WriteString("\n")
	}
	return inference.Message{Role: "user", Content: strings.TrimRight(b.String(), "\n")}, true
}
