// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/appcontract"
)

// Some models name the tool in a message header that never reaches the text:
// the reply ends with bare arguments that touch the prose. Arguments that only
// one tool accepts name it as surely as the word would. Among several the
// reasoning decides; without it the model is asked. A call that changes more
// than a draft waits until the model, asked for the name, sends the same
// arguments again: the prose may have been about not doing it.

// namelessTools may run without their name: they look, or work on a draft of
// this conversation and what comes of it.
var namelessTools = []string{"activity.set", "apps.build", "apps.build_status", "apps.dependencies", "apps.describe", "apps.install", "apps.list", "apps.stage",
	"history.read", "history.search", "instructions.read", "plan.update", "projects.configure", "projects.plan", "projects.status", "results.read",
	"schedules.list", "sources.list", "sources.open", "sources.read", "sources.search", "sources.versions", "stacks.list", "stacks.status", "ui.windows"}

// namelessCall is the error for arguments that several tools accept, or none exactly.
type namelessCall struct {
	args   json.RawMessage
	fits   []string // tools these arguments could be for
	strict bool     // they satisfy the whole contract of each
}

func (c *namelessCall) Error() string {
	fits := c.fits
	if len(fits) > 4 {
		fits = append(slices.Clone(fits[:4]), "...")
	}
	return fmt.Sprintf("the reply ended with arguments but named no tool; nothing was executed. They fit: %s. Return the complete call as the entire reply: {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}}. If this is data for the user, put it in a code fence", strings.Join(fits, ", "))
}

// request returns the call when it is clear which tool was meant. thoughts is
// what the model wrote before it: the tool named last is the one it was about
// to call. confirmed means that it was asked and sent the same again. A model
// that cannot write the name gets the first tool that only looks: its result
// says which one ran.
func (c *namelessCall) request(thoughts string, confirmed bool) *ToolRequest {
	name, at := "", -1
	switch {
	case !c.strict:
		return nil
	case len(c.fits) == 1:
		name = c.fits[0]
	default:
		for _, fit := range c.fits {
			if found := strings.LastIndex(thoughts, fit); found > at {
				name, at = fit, found
			}
		}
		// Staging and building take the same arguments; staging only stores them.
		if name == "" && slices.Equal(c.fits, []string{"apps.build", "apps.stage"}) {
			name = "apps.stage"
		}
	}
	safe := slices.Contains(namelessTools, name) || confirmed && len(c.fits) == 1 && !destroys(name)
	if at := slices.IndexFunc(c.fits, looks); !safe && confirmed && at >= 0 {
		name, safe = c.fits[at], true
	}
	if !safe || len(c.args) > 256<<10 {
		return nil
	}
	return &ToolRequest{Name: name, Args: c.args}
}

func looks(name string) bool {
	_, action, _ := strings.Cut(name, ".")
	return slices.Contains([]string{"describe", "list", "open", "read", "search", "status", "versions", "windows"}, action) && slices.Contains(namelessTools, name)
}

// destroys names the tools that always need their own word.
func destroys(name string) bool {
	_, action, _ := strings.Cut(name, ".")
	return slices.ContainsFunc([]string{"remove", "cancel", "delete", "forget"}, func(word string) bool { return strings.Contains(action, word) })
}

// repeats reports whether the last step of the turn asked for the name of this very call.
func (c *namelessCall) repeats(last *ToolStep, mode string) bool {
	if last == nil || last.Request != nil || last.Receipt == nil || last.Receipt.Error == nil || last.Receipt.Error.Code != "invalid_tool_call" {
		return false
	}
	var before *namelessCall
	_, err := parseToolReplyForMode(last.Reply, mode)
	return errors.As(err, &before) && string(before.args) == string(c.args) && slices.Equal(before.fits, c.fits)
}

func namelessActivity(object map[string]interface{}) bool {
	mode, ok := object["mode"].(string)
	if !ok || len(object) != 1 {
		return false
	}
	_, err := activityFromMode(mode)
	return err == nil
}

// findNamelessCall looks at a container that ends the reply. Away from the
// prose only an activity is recognised: other data may be meant for the user.
func findNamelessCall(before, body string) *namelessCall {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	value, err := uniqueValue(dec, 0)
	object, ok := value.(map[string]interface{})
	if err != nil || !ok || len(object) == 0 && !endsProse(before) {
		return nil
	}
	args, err := json.Marshal(object)
	if err != nil {
		return nil
	}
	if namelessActivity(object) {
		return &namelessCall{args: args, fits: []string{"activity.set"}, strict: true}
	}
	if !touchesProse(before) {
		return nil
	}
	var exact, near []string
	for _, name := range toolNamesForMode(memoryAutoToolsMode) {
		var tool struct {
			Input map[string]interface{} `json:"input"`
		}
		raw, _ := ToolContractForMode(name, memoryAutoToolsMode)
		if json.Unmarshal(raw, &tool) != nil || !namesFit(object, tool.Input) {
			continue
		}
		near = append(near, name)
		if _, err := appcontract.ApplyDefaultsAndValidate(tool.Input, object); err == nil {
			exact = append(exact, name)
		}
	}
	switch {
	case len(exact) > 0:
		return &namelessCall{args: args, fits: exact, strict: true}
	case len(near) > 0:
		return &namelessCall{args: args, fits: near}
	}
	return nil
}

func namesFit(object, input map[string]interface{}) bool {
	properties, _ := input["properties"].(map[string]interface{})
	for key := range object {
		if _, known := properties[key]; !known {
			return false
		}
	}
	required, _ := input["required"].([]interface{})
	for _, key := range required {
		name, _ := key.(string)
		if _, given := object[name]; !given {
			return false
		}
	}
	return true
}

// Code such as f(x,{...}) or a={...} is not prose with a lost call behind it.
func touchesProse(before string) bool {
	last, size := utf8.DecodeLastRuneInString(before)
	return size > 0 && !unicode.IsSpace(last) && !strings.ContainsRune("=([{,\"'`", last)
}

// endsProse tells a call without arguments from code that ends in {}, as
// interface{}, key:{} and "key":{} do.
func endsProse(before string) bool {
	last, _ := utf8.DecodeLastRuneInString(strings.TrimSuffix(before, ":"))
	return last >= utf8.RuneSelf && !unicode.IsSpace(last) || strings.HasSuffix(before, string(last)) && strings.ContainsRune(".!?", last)
}

// opensArguments reports whether a brace in a growing reply may begin a call
// without a name.
func opensArguments(before, rest string) bool {
	rest = strings.TrimSpace(rest[1:])
	return touchesProse(before) && (rest == "" || strings.HasPrefix(rest, `"`) || rest == "}" && endsProse(before))
}

// trailingNamelessCall is the only control in the reply, without a name.
func trailingNamelessCall(text string) (commentary string, call *namelessCall) {
	spans := 0
	scanMixedToolControl(text, func(start, end int) {
		spans++
		commentary, call = strings.TrimSpace(text[:start]), findNamelessCall(text[:start], text[start:end])
	})
	if spans != 1 || call == nil || isExampleLeadIn(commentary) {
		return "", nil
	}
	return commentary, call
}

// settleNamelessCall lets the turn name the tool: its reasoning, or the same
// call once more after the question.
func settleNamelessCall(err error, thoughts string, last *ToolStep, mode string) *ToolRequest {
	var call *namelessCall
	if !errors.As(err, &call) {
		return nil
	}
	return call.request(thoughts, call.repeats(last, mode))
}

func lastStep(conv *conversation, run *activeTurn) *ToolStep {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || len(conv.turns) == 0 || conv.turns[len(conv.turns)-1].ID != run.id {
		return nil
	}
	steps := conv.turns[len(conv.turns)-1].Steps
	if len(steps) == 0 {
		return nil
	}
	last := steps[len(steps)-1]
	return &last
}

// trailingCallCommentary is the prose before a call that ran.
func trailingCallCommentary(text, mode string) string {
	if commentary, _, ok := extractTrailingToolControl(text, mode); ok {
		return commentary
	}
	commentary, _ := trailingNamelessCall(text)
	return commentary
}
