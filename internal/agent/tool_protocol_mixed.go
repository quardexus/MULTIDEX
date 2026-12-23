// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"regexp"
	"strings"
)

// hasMixedToolControl recognises a misplaced, unquoted control block only for
// format recovery. It never extracts an executable request. A bare example is
// ambiguous too: the correction asks the model to fence it or send a real call.
// Run this once on the final reply, not on each growing streaming delta.
func hasMixedToolControl(text string) bool {
	return scanMixedToolControl(text, nil)
}

// visit receives non-quoted control spans for display only. A nil visitor
// preserves the parser's fast first-match check. Neither path accepts a call.
func scanMixedToolControl(text string, visit func(start, end int)) bool {
	var fence byte
	found := false
	fenceLength, inlineLength := 0, 0
	inBlockquote := false
	// Brackets of prose, as in [0, 1), may pair up lines later. Nothing between
	// them is a call, but quotes and fences there still count.
	proseEnd := 0
	for rest := text; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		body := strings.TrimLeft(line, " ")
		indent := len(line) - len(body)
		if fenceLength == 0 && inlineLength == 0 {
			if strings.TrimSpace(line) == "" {
				inBlockquote = false
			} else if indent <= 3 && strings.HasPrefix(body, ">") {
				inBlockquote = true
			}
		}
		if inlineLength == 0 && indent <= 3 && len(body) > 0 && (body[0] == '`' || body[0] == '~') {
			run := repeatedToolDelimiter(body)
			if fenceLength == 0 && run >= 3 {
				fence, fenceLength = body[0], run
				inBlockquote = false
			} else if body[0] == fence && run >= fenceLength && strings.TrimSpace(body[run:]) == "" {
				fence, fenceLength = 0, 0
			}
			if run >= 3 {
				rest = next
				continue
			}
		}
		if fenceLength != 0 {
			rest = next
			continue
		}
		i := 0
		quotedLine := inBlockquote || indent > 3 || strings.HasPrefix(line, "\t")
		for i < len(line) {
			if line[i] == '`' {
				run := repeatedToolDelimiter(line[i:])
				if inlineLength == 0 {
					inlineLength = run
				} else if inlineLength == run {
					inlineLength = 0
				}
				i += run
				continue
			}
			if quotedLine || len(text)-len(rest)+i < proseEnd {
				i++
				continue
			}
			if inlineLength != 0 {
				i++
				continue
			}
			end, control := mixedCallEnd(rest, i)
			if !control {
				if line[i] != '{' && line[i] != '[' {
					i++
					continue
				}
				end = i + mixedJSONSpan(rest[i:])
				control = line[i] == '{' && (mixedToolMarker(rest[i:end]) ||
					strings.TrimSpace(rest[end:]) == "" && findNamelessCall(text[:len(text)-len(rest)+i], rest[i:end]) != nil)
				if !control && !json.Valid([]byte(rest[i:end])) {
					proseEnd = len(text) - len(rest) + end
					i++
					continue
				}
			}
			if control {
				found = true
				if visit == nil {
					return true
				}
				offset := len(text) - len(rest)
				visit(offset+i, offset+end)
			}
			// Consume whole containers, even with duplicate keys, so their
			// nested values never become independent control candidates.
			rest = rest[end:]
			if end <= len(line) {
				line = line[end:]
			} else {
				line, next, _ = strings.Cut(rest, "\n")
			}
			i = 0 // stay on the same non-quoted line outside the consumed container
		}
		rest = next
	}
	return found
}

// mixedCallEnd returns the end of a call at i that names itself: a tool_call
// prefix or an XML marker.
func mixedCallEnd(rest string, i int) (int, bool) {
	if i == 0 || !isASCIIWordByte(rest[i-1]) {
		if brace, ok := prefixedToolJSONBraceOffset(rest[i:]); ok {
			return i + brace + mixedJSONSpan(rest[i+brace:]), true
		}
	}
	if (rest[i] == '<' || rest[i] == '[') && hasXMLToolMarker(rest[i:]) {
		return i + mixedXMLSpan(rest[i:]), true
	}
	return 0, false
}

func isASCIIWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

const xmlToolClosers = `(?:</(?:[A-Za-z][\w.-]*:)?(?:tool_calls?|function_calls|invoke|function)>|<\|tool_call_end\|>|<tool_call\|>)`

var (
	xmlTagName        = regexp.MustCompile(`^<([A-Za-z][\w.:-]*)`)
	firstXMLCloser    = regexp.MustCompile(xmlToolClosers)
	leadingXMLClosers = regexp.MustCompile(`^(?:\s*` + xmlToolClosers + `)+`)
)

// mixedXMLSpan ends at the closing tag of the opening one, else after the first closing tags or with the text.
func mixedXMLSpan(text string) int {
	if name := xmlTagName.FindStringSubmatch(text); name != nil {
		closer := "</" + name[1] + ">"
		if at := strings.Index(text, closer); at >= 0 {
			end := at + len(closer)
			return end + len(leadingXMLClosers.FindString(text[end:]))
		}
	}
	if at := firstXMLCloser.FindStringIndex(text); at != nil {
		return at[0] + len(leadingXMLClosers.FindString(text[at[0]:]))
	}
	return len(text)
}

// Keep the model's ordinary prose around misplaced control blocks. The full
// reply still drives recovery/context and remains in the immutable archive.
// This projection must never be fed back as a tool decision.
func mixedToolCommentary(text string) string {
	commentary, _ := projectMixedToolCommentary(text)
	return commentary
}

// extractTrailingToolControl allows ordinary prose immediately BEFORE one
// unambiguous, unquoted, complete tool call at the very end of the reply.
// Example lead-ins (e.g. "Example:") and any trailing text stay rejected.
func extractTrailingToolControl(text, mode string) (string, *ToolRequest, bool) {
	if !hasAutomaticMemory(mode) {
		return "", nil, false
	}
	type span struct{ start, end int }
	var spans []span
	scanMixedToolControl(text, func(start, end int) {
		spans = append(spans, span{start, end})
	})
	if len(spans) != 1 {
		return "", nil, false
	}
	s := spans[0]
	if strings.TrimSpace(text[s.end:]) != "" {
		return "", nil, false
	}
	commentary := strings.TrimSpace(text[:s.start])
	if commentary == "" || isExampleLeadIn(commentary) {
		return "", nil, false
	}
	req, err := parseToolReplyForMode(text[s.start:s.end], mode)
	if err == nil && req == nil {
		if call := findNamelessCall(text[:s.start], text[s.start:s.end]); call != nil {
			req = call.request("", false)
		}
	}
	if err != nil || req == nil {
		return "", nil, false
	}
	return commentary, req, true
}

func isExampleLeadIn(commentary string) bool {
	lines := strings.Split(commentary, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if !strings.HasSuffix(line, ":") {
			return false
		}
		lower := strings.ToLower(line)
		for _, word := range []string{"example", "пример", "format", "формат", "syntax", "синтаксис"} {
			if strings.Contains(lower, word) {
				return true
			}
		}
		return false
	}
	return false
}

func projectMixedToolCommentary(text string) (string, bool) {
	// A rejected XML envelope is opaque diagnostic data. A nested JSON object
	// must not make its surrounding XML look like ordinary model commentary.
	if hasXMLToolMarker(strings.TrimSpace(text)) {
		return "", true
	}
	var out strings.Builder
	cursor := 0
	if !scanMixedToolControl(text, func(start, end int) {
		out.WriteString(text[cursor:start])
		cursor = mixedToolCommentaryEnd(text, end)
	}) {
		return "", false
	}
	out.WriteString(text[cursor:])
	commentary := strings.TrimSpace(out.String())
	if onlyCodeFences(commentary) {
		commentary = ""
	}
	return commentary, true
}

// Fence lines left alone once the control object is removed would render as
// an empty code block.
func onlyCodeFences(text string) bool {
	if text == "" {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		info := strings.TrimLeft(line, "`")
		if info == line {
			info = strings.TrimLeft(line, "~")
		}
		if len(line)-len(info) < 3 || strings.ContainsAny(info, " \t`~") {
			return false
		}
	}
	return true
}

// A malformed control object may have extra closing braces or a code fence
// attached to its end. Hide that syntax residue only when it finishes the same
// physical line. Separated braces, prose and quoted/code examples retain their
// own meaning. This is display-only: the scanner and strict executable parser
// are unchanged.
func mixedToolCommentaryEnd(text string, end int) int {
	closing := end
	for closing < len(text) && text[closing] == '}' {
		closing++
	}
	if closing < len(text) && (text[closing] == '`' || text[closing] == '~') {
		closing += repeatedToolDelimiter(text[closing:])
	}
	if closing == end {
		return end
	}
	for i := closing; i < len(text) && text[i] != '\n'; i++ {
		if text[i] != ' ' && text[i] != '\t' && text[i] != '\r' {
			return end
		}
	}
	return closing
}

func rejectedToolCommentary(step ToolStep) (string, bool) {
	// A truncated preview cannot prove where the actual control ends. Only a
	// complete recognized source reply can replace an old saved commentary.
	if step.State != "rejected" || step.Request != nil || step.Intent != nil || step.Reply == "" || step.ReplyTruncated {
		return "", false
	}
	return projectMixedToolCommentary(step.Reply)
}

func toolStepCommentary(step ToolStep) string {
	// Read old saved rejections without rewriting their source records, even
	// when they already contain a commentary generated by an older projection.
	if commentary, found := rejectedToolCommentary(step); found {
		return commentary
	}
	if step.CommentaryTruncated && step.Reply != "" && !step.ReplyTruncated {
		if commentary := trailingCallCommentary(step.Reply, memoryAutoToolsMode); commentary != "" {
			return commentary
		}
	}
	if step.Commentary != "" && !step.CommentaryTruncated {
		return step.Commentary
	}
	return ""
}

func repeatedToolDelimiter(text string) int {
	n := 1
	for n < len(text) && text[n] == text[0] {
		n++
	}
	return n
}

// Structural boundaries only, not validation. Unclosed data consumes the rest
// conservatively. The scan advances once over each byte and never recurses.
func mixedJSONSpan(text string) int {
	depth, quoted, escaped := 0, false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(text)
}

func prefixedToolJSONBraceOffset(s string) (int, bool) {
	if !strings.HasPrefix(s, "tool_call") {
		return 0, false
	}
	i := len("tool_call")
	if i < len(s) && s[i] == ':' {
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	if i < len(s) && s[i] == '\n' {
		i++
		spaces := 0
		for i < len(s) && s[i] == ' ' && spaces < 3 {
			i++
			spaces++
		}
	}
	if i < len(s) && s[i] == '{' {
		return i, true
	}
	return 0, false
}

// Look only at top-level fields. Stop at the reserved marker, so an unfinished
// args object can still be rejected. Duplicate keys are tolerated for detection;
// the next standalone reply must pass the ordinary strict parser to execute.
func mixedToolMarker(text string) bool {
	// Alias envelopes mixed with prose are never executable. Recognise them
	// for recovery and commentary projection just like an explicit tool_call.
	// This scanner is used by the automatic-memory protocol (tools/8).
	implicitMarker := func() bool {
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		value, err := uniqueValue(dec, 0)
		object, _ := value.(map[string]interface{})
		return implicitToolReplyMarker(text, object, err, memoryAutoToolsMode)
	}
	dec := json.NewDecoder(strings.NewReader(text))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return implicitMarker()
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return implicitMarker()
		}
		var kind string
		if key == "type" && json.Unmarshal(value, &kind) == nil && kind == "tool_call" {
			return true
		}
	}
	return implicitMarker()
}
