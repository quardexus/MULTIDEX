// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/quardexus/multidex/internal/consoletext"
)

// The Actions tab lets a module without a terminal interface of its own be
// used from here: every function of its API becomes a form with an answer.

type actionsState struct {
	module  string // whose functions are listed
	list    []ModuleAction
	loading bool
	failure string
	cursor  int
	form    *actionForm
}

type actionForm struct {
	module string
	action ModuleAction
	fields []actionField
	cursor int // len(fields) is the Run line
	run    *actionRun
	answer *actionAnswer
	raw    bool // the answer as JSON
	scroll int
}

// actionRun is a call on its way. A repeated or cancelled one leaves another
// sequence behind, so a late answer is not shown for it.
type actionRun struct {
	args   map[string]any
	cancel context.CancelFunc
}

type actionAnswer struct {
	value   any
	failure string
	elapsed string
}

type fieldKind int

const (
	fieldText fieldKind = iota
	fieldInteger
	fieldNumber
	fieldSwitch
	fieldChoice
	fieldJSON
)

type actionField struct {
	name     string
	label    string
	note     string
	kind     fieldKind
	choices  []any
	fallback any // the default of the contract
	required bool
	long     bool // a text people write in several lines
	set      bool
	value    any
}

type actionsMsg struct {
	module string
	items  []ModuleAction
	err    error
}

type actionResultMsg struct {
	run    *actionRun
	result ModuleActionResult
	err    error
}

func (state *model) loadActions(module string) tea.Cmd {
	workspace, ok := state.actionsWorkspace()
	if !ok || module == "" {
		return nil
	}
	state.actions = actionsState{module: module, loading: true}
	return state.command(func(ctx context.Context) tea.Msg {
		items, err := workspace.ModuleActions(ctx, module)
		return actionsMsg{module: module, items: items, err: err}
	})
}

func (state *model) receiveActions(message actionsMsg) {
	if message.module != state.actions.module {
		return
	}
	state.actions.loading = false
	if message.err != nil {
		state.actions.failure = message.err.Error()
		return
	}
	state.actions.list = message.items
	state.actions.cursor = clamp(state.actions.cursor, 0, max(0, len(message.items)-1))
}

func newActionForm(module string, action ModuleAction) *actionForm {
	return &actionForm{module: module, action: action, fields: actionFields(action.Input)}
}

// actionFields turns the input schema into form lines: the required ones in
// the order the author gave, then the others by name.
func actionFields(schema map[string]any) []actionField {
	properties, _ := schema["properties"].(map[string]any)
	names := []string{}
	required := map[string]bool{}
	for _, item := range listOf(schema["required"]) {
		if name, ok := item.(string); ok && properties[name] != nil && !required[name] {
			names, required[name] = append(names, name), true
		}
	}
	optional := []string{}
	for name := range properties {
		if !required[name] {
			optional = append(optional, name)
		}
	}
	slices.Sort(optional)
	fields := make([]actionField, 0, len(properties))
	for _, name := range append(names, optional...) {
		property, _ := properties[name].(map[string]any)
		fields = append(fields, newActionField(name, property, required[name]))
	}
	return fields
}

func newActionField(name string, property map[string]any, required bool) actionField {
	field := actionField{name: name, label: readableKey(name), required: required, kind: fieldJSON, fallback: property["default"]}
	if title, _ := property["title"].(string); strings.TrimSpace(title) != "" {
		field.label = title
	}
	field.note, _ = property["description"].(string)
	switch schemaType(property["type"]) {
	case "string":
		field.kind, field.long = fieldText, longText(name, property)
	case "integer":
		field.kind = fieldInteger
	case "number":
		field.kind = fieldNumber
	case "boolean":
		field.kind = fieldSwitch
	}
	if choices := listOf(property["enum"]); len(choices) > 0 {
		field.kind, field.choices = fieldChoice, choices
	}
	if required && field.fallback == nil {
		switch field.kind {
		case fieldChoice:
			field.set, field.value = true, field.choices[0]
		case fieldSwitch:
			field.set, field.value = true, false
		}
	}
	return field
}

// schemaType reads "type", also in the form ["string", "null"].
func schemaType(declared any) string {
	if name, ok := declared.(string); ok {
		return name
	}
	for _, item := range listOf(declared) {
		if name, ok := item.(string); ok && name != "null" {
			return name
		}
	}
	return ""
}

func longText(name string, property map[string]any) bool {
	if limit, ok := numberOf(property["maxLength"]); ok {
		return limit > 300
	}
	switch name {
	case "text", "content", "message", "body", "prompt", "markdown", "note", "comment", "script", "code":
		return true
	}
	return false
}

func listOf(value any) []any {
	switch value := value.(type) {
	case []any:
		return value
	case []string:
		items := make([]any, len(value))
		for index, item := range value {
			items[index] = item
		}
		return items
	}
	return nil
}

func numberOf(value any) (float64, bool) {
	switch value := value.(type) {
	case float64:
		return value, true
	case int:
		return float64(value), true
	case json.Number:
		number, err := value.Float64()
		return number, err == nil
	}
	return 0, false
}

func readableKey(key string) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(key, "_", " "), "-", " "))
}

// parse accepts what the operator typed, or says what is wrong with it. An
// empty line leaves the field out.
func (field *actionField) parse(text string) (problem string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		field.set, field.value = false, nil
		return ""
	}
	switch field.kind {
	case fieldText:
		field.value = text
		if !field.long {
			field.value = trimmed
		}
	case fieldInteger, fieldNumber:
		number := json.Number(trimmed)
		_, err := number.Float64()
		if field.kind == fieldInteger {
			_, err = number.Int64()
		}
		if err != nil {
			return "Enter a number"
		}
		field.value = number
	default:
		decoder := json.NewDecoder(strings.NewReader(trimmed))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return "This is not valid JSON"
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return "Enter one JSON value"
		}
		field.value = value
	}
	field.set = true
	return ""
}

func (field actionField) editable() string {
	if !field.set {
		return ""
	}
	if text, ok := field.value.(string); ok && field.kind == fieldText {
		return text
	}
	raw, _ := json.MarshalIndent(field.value, "", "  ")
	return string(raw)
}

// turn walks the values of a switch or a choice; an optional one also has the
// state "not set".
func (field *actionField) turn(step int) {
	values := field.choices
	if field.kind == fieldSwitch {
		values = []any{true, false}
	}
	position := -1
	if field.set {
		position = slices.IndexFunc(values, func(value any) bool { return fmt.Sprint(value) == fmt.Sprint(field.value) })
	}
	position += step
	switch {
	case position >= 0 && position < len(values):
		field.set, field.value = true, values[position]
	case field.required && position < 0:
		field.set, field.value = true, values[len(values)-1]
	case field.required:
		field.set, field.value = true, values[0]
	case position < -1:
		field.set, field.value = true, values[len(values)-1]
	default:
		field.set, field.value = false, nil
	}
}

func (form *actionForm) arguments() (map[string]any, *actionField) {
	args := map[string]any{}
	for index := range form.fields {
		field := &form.fields[index]
		if field.set {
			args[field.name] = field.value
		} else if field.required && field.fallback == nil {
			return nil, field
		}
	}
	return args, nil
}

func (state model) handleActionsKey(key tea.KeyMsg) (tea.Model, tea.Cmd, bool) {
	current, ok := state.current()
	if !ok {
		return state, nil, false
	}
	pressed := key.String()
	if state.actions.form != nil {
		return state.handleActionFormKey(pressed)
	}
	switch pressed {
	case "up", "k":
		state.actions.cursor = max(0, state.actions.cursor-1)
	case "down", "j":
		state.actions.cursor = min(max(0, len(state.actions.list)-1), state.actions.cursor+1)
	case "r":
		return state, state.loadActions(current.Name), true
	case "enter":
		if state.actions.loading || state.actions.cursor >= len(state.actions.list) {
			return state, nil, true
		}
		action := state.actions.list[state.actions.cursor]
		if action.NeedsWindow {
			state.notice = state.t("This function works only while the module is open in a window")
			return state, nil, true
		}
		state.actions.form = newActionForm(current.Name, action)
	default:
		return state, nil, false
	}
	return state, nil, true
}

func (state model) handleActionFormKey(pressed string) (tea.Model, tea.Cmd, bool) {
	form := *state.actions.form // the program keeps earlier models
	state.actions.form = &form
	form.fields = slices.Clone(form.fields)
	if form.run != nil {
		if pressed == "esc" {
			form.run.cancel()
			form.run = nil
			state.notice = state.t("Stopped waiting. The module may still finish what it began.")
		}
		return state, nil, true
	}
	if form.answer != nil {
		switch pressed {
		case "esc", "enter":
			form.answer, form.scroll = nil, 0
		case "up", "k":
			form.scroll = max(0, form.scroll-1)
		case "down", "j":
			form.scroll++
		case "pgup":
			form.scroll = max(0, form.scroll-10)
		case "pgdown", " ":
			form.scroll += 10
		case "home":
			form.scroll = 0
		case "v":
			form.raw, form.scroll = !form.raw, 0
		case "r":
			return state.runAction("")
		}
		return state, nil, true
	}
	field := (*actionField)(nil)
	if form.cursor < len(form.fields) {
		field = &form.fields[form.cursor]
	}
	turning := field != nil && (field.kind == fieldSwitch || field.kind == fieldChoice)
	switch pressed {
	case "esc":
		state.actions.form = nil
	case "up", "k", "shift+tab":
		form.cursor = max(0, form.cursor-1)
	case "down", "j", "tab":
		form.cursor = min(len(form.fields), form.cursor+1)
	case "ctrl+s":
		return state.runAction("")
	case "right", " ":
		if turning {
			field.turn(1)
		}
	case "left":
		if turning {
			field.turn(-1)
		}
	case "delete", "backspace":
		if field != nil && !(field.required && turning) {
			field.set, field.value = false, nil
		}
	case "enter":
		if field == nil {
			return state.runAction("")
		}
		if turning {
			field.turn(1)
			break
		}
		text := []rune(field.editable())
		state.input = &inputState{
			kind: inputActionField, title: field.label, value: text, cursor: len(text), cursorReady: true,
			multiline: field.long || field.kind == fieldJSON, name: field.name,
		}
	}
	return state, nil, true
}

// submitActionField writes the edited line back into the open form.
func (state model) submitActionField(input *inputState) (tea.Model, tea.Cmd) {
	form := *state.actions.form
	form.fields = slices.Clone(form.fields)
	for index := range form.fields {
		if form.fields[index].name != input.name {
			continue
		}
		if problem := form.fields[index].parse(string(input.value)); problem != "" {
			input.errorText = state.t(problem)
			return state, nil
		}
		form.cursor = min(len(form.fields), index+1)
	}
	state.actions.form, state.input = &form, nil
	return state, nil
}

func (state model) runAction(planID string) (tea.Model, tea.Cmd, bool) {
	workspace, ok := state.actionsWorkspace()
	form := state.actions.form
	if !ok || form == nil || form.run != nil {
		return state, nil, true
	}
	args, missing := form.arguments()
	if missing != nil {
		form.answer = nil
		form.cursor = slices.IndexFunc(form.fields, func(field actionField) bool { return field.name == missing.name })
		state.lastError = state.t("Fill in: %s", missing.label)
		return state, nil, true
	}
	state.lastError, state.notice = "", ""
	run := &actionRun{args: args}
	base := context.Background()
	if state.async != nil {
		base = state.async.ctx
	}
	var ctx context.Context
	ctx, run.cancel = context.WithCancel(base)
	form.run, form.answer, form.scroll = run, nil, 0
	call := ModuleActionCall{Module: form.module, Action: form.action.Name, Args: args, PlanID: planID}
	return state, state.command(func(context.Context) tea.Msg {
		defer run.cancel()
		if planID != "" {
			if err := workspace.DecideModuleAction(ctx, planID, true); err != nil {
				return actionResultMsg{run: run, err: err}
			}
		}
		result, err := workspace.RunModuleAction(ctx, call)
		return actionResultMsg{run: run, result: result, err: err}
	}), true
}

func (state *model) receiveActionResult(message actionResultMsg) {
	form := state.actions.form
	if form == nil || form.run == nil || form.run != message.run {
		return
	}
	settled := *form
	settled.run = nil
	state.actions.form = &settled
	switch {
	case message.err != nil:
		settled.answer = &actionAnswer{failure: message.err.Error()}
	case message.result.PlanID != "":
		question := &confirmState{
			title:  state.t("Run “%s” in %s?", short(settled.action.Title), short(state.title(settled.module))),
			action: "module-action", name: settled.module, value: message.result.PlanID, letter: true,
		}
		if consequence := strings.TrimSpace(message.result.Consequence); consequence != "" {
			question.detail = []string{consequence}
		}
		state.confirm = question
	default:
		settled.answer = &actionAnswer{value: message.result.Value, elapsed: formatElapsed(message.result.Elapsed)}
	}
}

func (state model) declineAction(planID string) tea.Cmd {
	workspace, ok := state.actionsWorkspace()
	if !ok {
		return nil
	}
	return state.command(func(ctx context.Context) tea.Msg {
		_ = workspace.DecideModuleAction(ctx, planID, false)
		return nil
	})
}

func (state model) actionsView(module string, width, height int) string {
	if state.actions.form != nil {
		return state.actionFormView(width, height)
	}
	if state.actions.loading || state.actions.module != module {
		return fill([]string{warning.Render(state.spin() + " " + state.t("Loading the functions of the module"))}, height)
	}
	if state.actions.failure != "" {
		return fill(append(styledLines(failed, firstLines(state.actions.failure, width, 4)), "", dim.Render(state.t("R — try again"))), height)
	}
	if len(state.actions.list) == 0 {
		return fill([]string{dim.Render(consoletext.Line(state.t("This module declares no functions."), width))}, height)
	}
	chosen := state.actions.list[clamp(state.actions.cursor, 0, len(state.actions.list)-1)]
	about := firstLines(chosen.Description, width, 3)
	if chosen.NeedsWindow {
		about = append(about, state.t("Works only while the module is open in a window."))
	}
	room := max(1, height-len(about)-3)
	start := 0
	if len(state.actions.list) > room {
		start = clamp(state.actions.cursor-room/2, 0, len(state.actions.list)-room)
	}
	lines := []string{}
	for index := start; index < min(len(state.actions.list), start+room); index++ {
		action := state.actions.list[index]
		effect := state.t(effectLabel(action.Effects))
		titleWidth := max(1, width-2-cellWidth(effect)-1)
		marker, style := "  ", value
		if index == state.actions.cursor {
			marker, style = "> ", selected
		} else if action.NeedsWindow {
			style = dim
		}
		lines = append(lines, style.Render(marker+padCells(consoletext.Line(action.Title, titleWidth), titleWidth))+" "+effectStyle(action.Effects).Render(effect))
	}
	for len(lines) < room {
		lines = append(lines, "")
	}
	lines = append(lines, dim.Render(strings.Repeat("─", width)))
	lines = append(lines, styledLines(dim, about)...)
	lines = append(lines, "", help.Render(consoletext.Line(state.t("Enter open · R reload"), width)))
	return fill(lines, height)
}

func (state model) actionFormView(width, height int) string {
	form := state.actions.form
	head := []string{selected.Render(consoletext.Line(form.action.Title, width))}
	if form.run != nil {
		head = append(head, "", warning.Render(consoletext.Line(state.spin()+" "+state.t("Running. Esc stops waiting."), width)))
		return fill(head, height)
	}
	if form.answer != nil {
		return state.actionAnswerView(head, width, height)
	}
	if height > 14 {
		head = append(head, styledLines(dim, firstLines(form.action.Description, width, 2))...)
	}
	head = append(head, "")
	foot := []string{}
	if form.cursor < len(form.fields) {
		foot = append(foot, styledLines(dim, firstLines(state.fieldNote(form.fields[form.cursor]), width, 2))...)
	}
	foot = append(foot, help.Render(consoletext.Line(state.t("↑↓ line · Enter change · Ctrl+S run · Esc back"), width)))
	room := max(1, height-len(head)-len(foot)-1)
	rows := make([]string, 0, len(form.fields)+1)
	labelWidth := 8
	for _, field := range form.fields {
		labelWidth = max(labelWidth, cellWidth(field.label)+2)
	}
	labelWidth = min(labelWidth, max(8, width*2/5))
	for index, field := range form.fields {
		marker, style := "  ", dim
		if index == form.cursor {
			marker, style = "> ", selected
		}
		label := field.label
		if field.required {
			label += " *"
		}
		shown, valueStyle := state.fieldValue(field), value
		if !field.set {
			valueStyle = dim
		}
		rows = append(rows, style.Render(marker+padCells(consoletext.Line(label, labelWidth), labelWidth))+" "+
			valueStyle.Render(consoletext.Line(shown, max(1, width-labelWidth-3))))
	}
	button := "  [ " + state.t("Run") + " ]"
	if form.cursor == len(form.fields) {
		button = selected.Render("> [ " + state.t("Run") + " ]")
	}
	rows = append(rows, button)
	start := 0
	if len(rows) > room {
		start = clamp(form.cursor-room/2, 0, len(rows)-room)
	}
	body := rows[start:min(len(rows), start+room)]
	return fill(append(append(append(head, body...), ""), foot...), height)
}

func (state model) fieldNote(field actionField) string {
	parts := []string{}
	if note := strings.TrimSpace(field.note); note != "" {
		parts = append(parts, note)
	}
	if field.fallback != nil {
		parts = append(parts, state.t("Default: %s", plainValue(field.fallback)))
	}
	if field.required {
		parts = append(parts, state.t("Required."))
	}
	if field.kind == fieldJSON {
		parts = append(parts, state.t("Written as JSON."))
	}
	return strings.Join(parts, " ")
}

func (state model) fieldValue(field actionField) string {
	switch {
	case !field.set && field.fallback != nil:
		return plainValue(field.fallback)
	case !field.set:
		return state.t("not set")
	case field.kind == fieldSwitch:
		return state.yesNo(field.value == true)
	}
	return plainValue(field.value)
}

func (state model) actionAnswerView(head []string, width, height int) string {
	form := state.actions.form
	body := []string{}
	if form.answer.failure != "" {
		head = append(head, failed.Render(state.t("The module answered with an error")), "")
		body = styledLines(value, consoletext.Words(form.answer.failure, width))
	} else {
		head = append(head, running.Render(consoletext.Line(state.t("Done in %s", form.answer.elapsed), width)), "")
		if form.raw {
			raw, _ := json.MarshalIndent(form.answer.value, "", "  ")
			body = consoletext.Wrap(string(raw), width)
		} else {
			body = state.answerLines(form.answer.value, width)
		}
	}
	room := max(1, height-len(head)-2)
	scroll := clamp(form.scroll, 0, max(0, len(body)-room))
	form.scroll = scroll // only here is the length of the answer known
	position := ""
	if len(body) > room {
		position = fmt.Sprintf(" · %d–%d / %d", scroll+1, min(len(body), scroll+room), len(body))
	}
	view := state.t("V as JSON")
	if form.raw {
		view = state.t("V as text")
	}
	lines := append(head, body[scroll:min(len(body), scroll+room)]...)
	for len(lines) < height-1 {
		lines = append(lines, "")
	}
	return fill(append(lines, help.Render(consoletext.Line(state.t("↑↓ scroll · R run again · Esc back")+" · "+view+position, width))), height)
}

// answerLines shows a decoded JSON value the way a person reads it: fields by
// name, lists of records as a table.
func (state model) answerLines(answer any, width int) []string {
	switch answer := answer.(type) {
	case nil:
		return []string{dim.Render(state.t("The module returned nothing."))}
	case map[string]any:
		return state.recordLines(answer, width, 0)
	case []any:
		return state.listLines(answer, width, 0)
	}
	return consoletext.Words(plainValue(answer), width)
}

func (state model) recordLines(record map[string]any, width, depth int) []string {
	if len(record) == 0 {
		return []string{dim.Render(state.t("empty"))}
	}
	keys := orderedKeys(record)
	labelWidth := 4
	for _, key := range keys {
		if !nested(record[key]) {
			labelWidth = max(labelWidth, cellWidth(readableKey(key))+1)
		}
	}
	labelWidth = min(labelWidth, max(6, width*2/5))
	lines := []string{}
	for _, key := range keys {
		label := consoletext.Line(readableKey(key), labelWidth)
		if !nested(record[key]) {
			text := consoletext.Words(state.shownValue(record[key]), max(1, width-labelWidth-1))
			for index, line := range text {
				if index > 0 {
					label = ""
				}
				lines = append(lines, dim.Render(padCells(label, labelWidth))+" "+value.Render(line))
			}
			continue
		}
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, cyan.Render(consoletext.Line(readableKey(key), width)))
		lines = append(lines, indented(state.nestedLines(record[key], max(1, width-2), depth+1))...)
	}
	return lines
}

func (state model) nestedLines(answer any, width, depth int) []string {
	if depth > 6 { // deeper data is still whole in the JSON view
		return consoletext.Wrap(plainValue(answer), width)
	}
	if record, ok := answer.(map[string]any); ok {
		return state.recordLines(record, width, depth)
	}
	return state.listLines(answer.([]any), width, depth)
}

func (state model) listLines(list []any, width, depth int) []string {
	if len(list) == 0 {
		return []string{dim.Render(state.t("empty"))}
	}
	records := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if record, ok := item.(map[string]any); ok {
			records = append(records, record)
		}
	}
	lines := []string{}
	if len(records) == len(list) {
		if table := state.tableLines(records, width); table != nil {
			return table
		}
		for index, record := range records {
			lines = append(lines, cyan.Render(fmt.Sprintf("%d.", index+1)))
			lines = append(lines, indented(state.recordLines(record, max(1, width-2), depth+1))...)
		}
		return lines
	}
	for _, item := range list {
		if nested(item) {
			lines = append(lines, dim.Render("•"))
			lines = append(lines, indented(state.nestedLines(item, max(1, width-2), depth+1))...)
			continue
		}
		for index, line := range consoletext.Words(state.shownValue(item), max(1, width-2)) {
			bullet := "  "
			if index == 0 {
				bullet = dim.Render("• ")
			}
			lines = append(lines, bullet+value.Render(line))
		}
	}
	return lines
}

// tableLines lays flat records out in columns; nil when they do not fit.
func (state model) tableLines(records []map[string]any, width int) []string {
	const gap, narrowest = 2, 6
	columns := map[string]int{}
	for _, record := range records {
		for key, item := range record {
			if nested(item) {
				return nil
			}
			columns[key] = max(columns[key], cellWidth(readableKey(key)), cellWidth(consoletext.Line(state.shownValue(item), 48)))
		}
	}
	keys := make(map[string]any, len(columns))
	for key := range columns {
		keys[key] = nil
	}
	order, used := orderedKeys(keys), 0
	for _, key := range order {
		used += columns[key] + gap
	}
	for used-gap > width { // take the room from the widest column first
		widest := slices.MaxFunc(order, func(a, b string) int { return cmp.Compare(columns[a], columns[b]) })
		if columns[widest] <= narrowest {
			return nil
		}
		columns[widest]--
		used--
	}
	cells := func(text func(key string) string) string {
		parts := make([]string, len(order))
		for index, key := range order {
			parts[index] = padCells(consoletext.Line(text(key), columns[key]), columns[key])
		}
		return strings.TrimRight(strings.Join(parts, strings.Repeat(" ", gap)), " ")
	}
	lines := []string{dim.Render(cells(readableKey))}
	for _, record := range records {
		lines = append(lines, value.Render(cells(func(key string) string {
			if item, present := record[key]; present {
				return state.shownValue(item)
			}
			return ""
		})))
	}
	return lines
}

func nested(item any) bool {
	switch item := item.(type) {
	case map[string]any:
		return true
	case []any:
		return slices.ContainsFunc(item, nested) || len(item) > 8
	}
	return false
}

func (state model) shownValue(item any) string {
	switch item {
	case nil:
		return "—"
	case true, false:
		return state.yesNo(item == true)
	case "":
		return "—"
	}
	if list, ok := item.([]any); ok && len(list) == 0 {
		return state.t("empty")
	}
	return plainValue(item)
}

func plainValue(item any) string {
	switch item := item.(type) {
	case string:
		return item
	case nil:
		return ""
	case []any:
		if !slices.ContainsFunc(item, nested) {
			parts := make([]string, len(item))
			for index, part := range item {
				parts[index] = plainValue(part)
			}
			return strings.Join(parts, ", ")
		}
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return fmt.Sprint(item)
	}
	return string(raw)
}

// orderedKeys puts what names a record first; the rest is alphabetical.
func orderedKeys(record map[string]any) []string {
	leading := []string{"id", "name", "title", "status", "state", "ok"}
	return slices.SortedFunc(maps.Keys(record), func(a, b string) int {
		x, y := slices.Index(leading, a), slices.Index(leading, b)
		if x < 0 {
			x = len(leading)
		}
		if y < 0 {
			y = len(leading)
		}
		return cmp.Or(cmp.Compare(x, y), cmp.Compare(a, b))
	})
}

func effectStyle(effects string) lipgloss.Style {
	switch effects {
	case "read":
		return dim
	case "destructive":
		return failed
	}
	return warning
}

func effectLabel(effects string) string {
	switch effects {
	case "read":
		return "reads"
	case "destructive":
		return "deletes"
	}
	return "changes"
}
