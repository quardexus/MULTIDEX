// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// ollama_envelope.go constrains the local Ollama replies that the agent's tool
// protocol parses to one JSON object: a tool call or an answer. The protocol (tools/8) accepts
// a reply that is exactly one tool_call object, or ordinary text. Small local
// models, such as quantized local 27B models, can otherwise mix the two
// (a call followed by the answer, or a call inside prose), and the
// host correctly refuses to execute embedded calls. Ollama decodes against a
// JSON schema (format), so the reply cannot leave the envelope. The adapter
// unwraps an answer into its plain text and gives a tool call to the
// unchanged protocol parser in canonical form; nothing else in the agent loop
// changes.
//
// The envelope's keys are chosen for Ollama's grammar, which orders object
// properties by name: the first key ("answer" or "call") decides the reply,
// and a call names its tool ("name") before its arguments ("params"). With
// type/tool/args a tool call had to begin with its arguments, causing smaller
// models to announce work instead of invoking the tool. The model's earlier replies in the request are
// shown in the same envelope. Only calls the agent makes with its tool workflow (Request.
// ManagedTools) use it: a module's providers.agent call, a structured memory
// call and every other plain completion stay exactly as they were, and Ollama
// Cloud, which has no structured output, keeps plain replies.
package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ollamaReplyEnvelopeSchema allows exactly one tool call or one answer.
const ollamaReplyEnvelopeSchema = `{"anyOf":[` +
	`{"type":"object","properties":{"call":{"type":"object","properties":{"name":{"type":"string","minLength":1},"params":{"type":"object"}},"required":["name","params"],"additionalProperties":false}},"required":["call"],"additionalProperties":false},` +
	`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}` +
	`]}`

// ollamaReplyEnvelopeSchemaFor restricts a call's name to the caller's tools,
// so a small model cannot invent an unknown tool name. Without names it is
// ollamaReplyEnvelopeSchema.
func ollamaReplyEnvelopeSchemaFor(names []string) json.RawMessage {
	if len(names) == 0 {
		return json.RawMessage(ollamaReplyEnvelopeSchema)
	}
	enum, err := json.Marshal(names)
	if err != nil {
		return json.RawMessage(ollamaReplyEnvelopeSchema)
	}
	return json.RawMessage(strings.Replace(ollamaReplyEnvelopeSchema, `"name":{"type":"string","minLength":1}`, `"name":{"type":"string","enum":`+string(enum)+`}`, 1))
}

// ollamaReplyEnvelopeRules tells the model the enforced reply shape. It ends
// the system text, so it stays a constant suffix of the cached prefix.
const ollamaReplyEnvelopeRules = `

Reply format (enforced for this model): every reply is exactly one JSON object.
- To call a tool: {"call":{"name":"<tool name>","params":{...}}}. The params are the tool's args from the tool rules above; a call written there as {"type":"tool_call","tool":"T","args":A} is {"call":{"name":"T","params":A}} here.
- To give the user your reply: {"answer":"<the complete reply>"}; it may use Markdown. An answer ends your turn.
While the task still needs a tool, reply with that tool's call, never with an announcement of what you are about to do. After each tool result, decide again: the next call, or the answer.`

type toolProtocolRepliesKey struct{}

type toolProtocolCall struct{ names []string }

// withToolProtocolReplies marks a call whose reply the agent's tool protocol
// parses (Request.ManagedTools on a non-CLI provider), with the tool names a
// call may use.
func withToolProtocolReplies(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, toolProtocolRepliesKey{}, toolProtocolCall{names: append([]string(nil), names...)})
}

func toolProtocolReplies(ctx context.Context) (bool, []string) {
	call, marked := ctx.Value(toolProtocolRepliesKey{}).(toolProtocolCall)
	return marked, call.names
}

// ollamaReplyEnvelope reports whether this call uses the envelope (a local
// tool-protocol call without a structured contract of its own) and its schema.
func (p *ollamaProvider) ollamaReplyEnvelope(ctx context.Context, structured *StructuredOutput) (bool, json.RawMessage) {
	marked, names := toolProtocolReplies(ctx)
	if structured != nil || !marked || isOllamaCloudBaseURL(p.cfg.BaseURL) || isOllamaCloudModel(p.cfg.Model) {
		return false, nil
	}
	return true, ollamaReplyEnvelopeSchemaFor(names)
}

// unwrapOllamaReplyEnvelope turns one complete envelope into the text the
// agent expects: an answer's text, or a canonical tool_call object. Anything
// else (a reply cut short by the token limit, for one) is returned unchanged
// for the agent's ordinary format recovery.
func unwrapOllamaReplyEnvelope(raw string) (string, bool) {
	fields, ok := singleJSONObject(raw)
	if !ok || len(fields) != 1 {
		return raw, false
	}
	if answer, ok := fields["answer"]; ok {
		var text string
		if json.Unmarshal(answer, &text) != nil {
			return raw, false
		}
		return text, true
	}
	call, ok := singleJSONObject(string(fields["call"]))
	if !ok || len(call) != 2 {
		return raw, false
	}
	var tool string
	params := bytes.TrimSpace(call["params"])
	if json.Unmarshal(call["name"], &tool) != nil || tool == "" || len(params) == 0 || params[0] != '{' {
		return raw, false
	}
	canonical, ok := canonicalToolCall(tool, params)
	if !ok {
		return raw, false
	}
	return canonical, true
}

// EnvelopeToolCall converts one complete envelope call into the protocol's tool_call text.
func EnvelopeToolCall(raw string) (string, bool) {
	if fields, ok := singleJSONObject(raw); !ok || len(fields) != 1 || fields["call"] == nil {
		return "", false
	}
	return unwrapOllamaReplyEnvelope(raw)
}

// singleJSONObject decodes text that is exactly one JSON object.
func singleJSONObject(text string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var fields map[string]json.RawMessage
	if dec.Decode(&fields) != nil || fields == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

// canonicalToolCall is the agent protocol's own form of one tool call.
func canonicalToolCall(tool string, args []byte) (string, bool) {
	var compact bytes.Buffer
	if json.Compact(&compact, args) != nil {
		return "", false
	}
	canonical, err := json.Marshal(struct {
		Type string          `json:"type"`
		Tool string          `json:"tool"`
		Args json.RawMessage `json:"args"`
	}{"tool_call", tool, json.RawMessage(compact.Bytes())})
	if err != nil {
		return "", false
	}
	return string(canonical), true
}

// envelopeHistory shows the model's earlier replies in the request in the
// envelope it must use now: a canonical tool call becomes a call, any other
// reply an answer. It is deterministic, so the cached prefix stays stable.
func envelopeHistory(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i, msg := range out {
		if !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			continue
		}
		var wrapped []byte
		if fields, ok := singleJSONObject(strings.TrimSpace(msg.Content)); ok && len(fields) == 3 && string(fields["type"]) == `"tool_call"` {
			var tool string
			params := bytes.TrimSpace(fields["args"])
			if json.Unmarshal(fields["tool"], &tool) == nil && tool != "" && len(params) > 0 && params[0] == '{' {
				wrapped, _ = json.Marshal(map[string]any{"call": map[string]any{"name": tool, "params": json.RawMessage(params)}})
			}
		}
		if wrapped == nil {
			wrapped, _ = json.Marshal(map[string]string{"answer": msg.Content})
		}
		out[i].Content = string(wrapped)
	}
	return out
}

// ollamaEnvelopeTextStream follows the streamed envelope and yields the
// decoded characters of the top-level "answer" value as they arrive, so an
// answer still streams. Tool calls and the JSON structure are never shown.
type ollamaEnvelopeTextStream struct {
	depth      int
	inString   bool
	isKey      bool
	streaming  bool
	escape     bool
	unicode    []byte
	highHalf   rune
	key        strings.Builder
	lastKey    string
	expectsKey bool
	pending    []byte
}

// Feed consumes one streamed chunk and returns the newly decoded answer text.
func (s *ollamaEnvelopeTextStream) Feed(chunk string) string {
	var out strings.Builder
	data := append(s.pending, chunk...)
	s.pending = nil
	for i := 0; i < len(data); i++ {
		c := data[i]
		if !s.inString {
			switch c {
			case '{', '[':
				s.depth++
				s.expectsKey = c == '{' && s.depth == 1
			case '}', ']':
				s.depth--
			case ',':
				s.expectsKey = s.depth == 1
			case ':':
				s.expectsKey = false
			case '"':
				s.inString = true
				s.isKey = s.depth == 1 && s.expectsKey
				s.streaming = s.depth == 1 && !s.isKey && s.lastKey == "answer"
				s.key.Reset()
			}
			continue
		}
		if s.escape {
			s.escape = false
			if c == 'u' {
				s.unicode = make([]byte, 0, 4)
				continue
			}
			s.emit(&out, escapedRune(c))
			continue
		}
		if s.unicode != nil {
			s.unicode = append(s.unicode, c)
			if len(s.unicode) == 4 {
				s.emitUnicode(&out)
			}
			continue
		}
		switch c {
		case '\\':
			s.escape = true
		case '"':
			if s.streaming && s.highHalf != 0 {
				out.WriteRune(utf8.RuneError)
				s.highHalf = 0
			}
			s.inString = false
			if s.isKey {
				s.lastKey = s.key.String()
			}
			s.streaming = false
		default:
			if s.streaming {
				// Keep a split multibyte character for the next chunk.
				if !utf8.FullRune(data[i:]) {
					s.pending = append(s.pending, data[i:]...)
					return out.String()
				}
				r, size := utf8.DecodeRune(data[i:])
				s.emit(&out, r)
				i += size - 1
			} else if s.isKey {
				s.key.WriteByte(c)
			}
		}
	}
	return out.String()
}

func (s *ollamaEnvelopeTextStream) emit(out *strings.Builder, r rune) {
	if s.highHalf != 0 {
		out.WriteRune(utf8.RuneError)
		s.highHalf = 0
	}
	if s.streaming {
		out.WriteRune(r)
	} else if s.isKey {
		s.key.WriteRune(r)
	}
}

func (s *ollamaEnvelopeTextStream) emitUnicode(out *strings.Builder) {
	code, ok := hexRune(s.unicode)
	s.unicode = nil
	if !ok {
		s.emit(out, utf8.RuneError)
		return
	}
	switch {
	case utf16.IsSurrogate(code) && code < 0xdc00:
		if s.highHalf != 0 {
			s.emit(out, utf8.RuneError)
		}
		s.highHalf = code
		return
	case utf16.IsSurrogate(code):
		high := s.highHalf
		s.highHalf = 0
		if high == 0 {
			s.emit(out, utf8.RuneError)
			return
		}
		s.emit(out, utf16.DecodeRune(high, code))
		return
	}
	s.emit(out, code)
}

func escapedRune(c byte) rune {
	switch c {
	case 'b':
		return '\b'
	case 'f':
		return '\f'
	case 'n':
		return '\n'
	case 'r':
		return '\r'
	case 't':
		return '\t'
	}
	return rune(c)
}

func hexRune(digits []byte) (rune, bool) {
	var code rune
	for _, d := range digits {
		code <<= 4
		switch {
		case d >= '0' && d <= '9':
			code |= rune(d - '0')
		case d >= 'a' && d <= 'f':
			code |= rune(d-'a') + 10
		case d >= 'A' && d <= 'F':
			code |= rune(d-'A') + 10
		default:
			return 0, false
		}
	}
	return code, true
}
