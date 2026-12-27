// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import "strings"

// Only explicit leading envelopes are control syntax. Once the answer starts,
// tags in prose, JSON strings, examples and code fences remain literal text.
// Formats: Qwen/DeepSeek/Phi <think>, Gemma thought channel, Magistral [THINK].
// https://ai.google.dev/gemma/docs/core/prompt-formatting-gemma4
// https://github.com/QwenLM/Qwen3/blob/main/docs/source/getting_started/concepts.md
// https://huggingface.co/mistralai/Magistral-Small-2507
var reasoningEnvelopes = []struct{ open, close string }{
	{"<think>", "</think>"},
	{"<|channel>thought\n", "<channel|>"},
	{"<|channel>thought\r\n", "<channel|>"},
	{"[THINK]", "[/THINK]"},
}

type reasoningFilter struct {
	pending, close    string
	answer, marked    bool
	streamed          bool
	onText, onThought func(string)
}

func newReasoningFilter(text, thought func(string)) *reasoningFilter {
	return &reasoningFilter{onText: text, onThought: thought}
}

func (f *reasoningFilter) text(value string) {
	if f.onText != nil {
		f.onText(value)
	}
}
func (f *reasoningFilter) thought(value string) {
	if value != "" && f.onThought != nil {
		f.onThought(value)
	}
}

func (f *reasoningFilter) push(value string) {
	if value == "" {
		f.text("")
		return
	} // Native reasoning progress tick.
	f.streamed = true
	if f.answer {
		f.text(value)
		return
	}
	f.pending += value
	for f.pending != "" {
		if f.close != "" {
			if at := strings.Index(f.pending, f.close); at >= 0 {
				f.thought(f.pending[:at])
				f.pending = f.pending[at+len(f.close):]
				f.close = ""
				continue
			}
			// Hold only a possible split delimiter, never the full thought.
			keep := 0
			for n := 1; n < len(f.close) && n <= len(f.pending); n++ {
				if strings.HasSuffix(f.pending, f.close[:n]) {
					keep = n
				}
			}
			f.thought(f.pending[:len(f.pending)-keep])
			f.pending = f.pending[len(f.pending)-keep:]
			return
		}
		candidate := strings.TrimLeft(f.pending, " \t\r\n")
		// Bound initial whitespace buffering even on a pathological stream.
		if candidate == "" && len(f.pending) <= 256 {
			return
		}
		possible, matched := false, false
		for _, envelope := range reasoningEnvelopes {
			if strings.HasPrefix(candidate, envelope.open) {
				f.pending = candidate[len(envelope.open):]
				f.close, f.marked, matched = envelope.close, true, true
				break
			}
			if candidate != "" && strings.HasPrefix(envelope.open, candidate) {
				possible = true
			}
		}
		if matched {
			continue
		}
		if possible {
			return
		}
		f.answer = true
		f.text(f.pending)
		f.pending = ""
	}
}

// An unclosed, explicitly opened thought never becomes an executable answer.
// Preserve its text in reasoning and let the caller report incomplete output.
func (f *reasoningFilter) finish() bool {
	if f.close != "" {
		f.thought(f.pending)
	} else if f.pending != "" {
		f.text(f.pending)
	}
	f.pending = ""
	return f.close == ""
}

// Chat templates of some models open the thought themselves, so the reply only
// closes it. The tag must stand on its own line outside a code fence: an answer
// may speak about it.
func splitClosedThought(text string) (answer, thought string, found bool) {
	const tag = "</think>"
	before, after, found := strings.Cut(text, tag)
	if !found || strings.Contains(before, "<think>") || strings.Count(before, "```")%2 != 0 {
		return text, "", false
	}
	line, rest, _ := strings.Cut(after, "\n")
	if strings.TrimSpace(line) != "" || strings.TrimSpace(rest) == "" || strings.TrimSpace(before[strings.LastIndexByte(before, '\n')+1:]) != "" {
		return text, "", false
	}
	return strings.TrimLeft(rest, "\r\n"), before, true
}

func splitReasoningText(text string) (answer, thought string, marked, complete bool) {
	var visible, reasoning strings.Builder
	f := newReasoningFilter(func(s string) { visible.WriteString(s) }, func(s string) { reasoning.WriteString(s) })
	f.push(text)
	complete = f.finish()
	return visible.String(), reasoning.String(), f.marked, complete
}
