// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"strings"

	"github.com/quardexus/multidex/internal/consoletext"
)

// keyHint is one key of the current screen; the short ones also stand in the
// footer, the most useful first.
type keyHint struct {
	key, text string
	short     bool
}

func (state model) keyList() []keyHint { //nolint:gocyclo
	hints := []keyHint{}
	add := func(short bool, key, text string) {
		hints = append(hints, keyHint{key: key, text: state.t(text), short: short})
	}
	switch state.screen {
	case screenModules:
		current, chosen := state.current()
		if chosen && state.tab < tabConfig && state.tab != tabActions {
			if moduleInteractive(current) {
				add(true, "Enter", "open its terminal interface")
			} else if _, ok := state.actionsWorkspace(); ok {
				add(true, "Enter", "functions")
			}
		}
		add(true, "↑↓", "select")
		add(true, "←→", "tab")
		add(true, "S", "start or stop")
		add(true, "/", "search")
		add(true, "A", "autostart")
		add(false, "C", "open the module's own terminal interface")
		if _, ok := state.managementWorkspace(); ok {
			add(false, "O", "configuration")
			add(false, "G", "group")
			add(false, "V", "versions")
			add(false, "P", "access to the API")
		}
		if state.options.Workspace != nil {
			add(false, "I", "install a .qbox file")
			add(false, "X", "uninstall")
		}
		add(false, "F, PgUp, PgDn", "follow or scroll the log")
	case screenAgent:
		add(true, "Enter", "send")
		add(true, "Ctrl+J", "new line")
		add(true, "Ctrl+L", "conversations")
		add(true, "Ctrl+N", "new conversation")
		add(true, "Ctrl+P/O", "provider and model")
		add(true, "Ctrl+X", "stop the turn")
		add(false, "Ctrl+E", "effort")
		add(false, "Ctrl+G", "mode: agent, plan or chat")
		add(false, "Ctrl+T", "show or hide the reasoning")
		add(false, "Ctrl+Y", "Smart Memory on or off")
		add(false, "Ctrl+A", "the waiting question or permission")
		add(false, "Ctrl+R", "reload")
		add(false, "↑↓, PgUp, PgDn", "scroll the conversation")
		add(false, "Ctrl+U", "clear the message")
	case screenProviders:
		add(true, "Tab", "providers or publisher")
		if state.providerPane == providerList {
			add(true, "↑↓", "select")
			add(true, "Enter", "edit, load or unload")
			add(true, "N", "add")
			add(true, "X", "remove")
			add(true, "V", "show everything it looks for")
		} else {
			add(true, "Enter", "change the name")
		}
		add(true, "R", "reload")
	case screenSharing:
		add(true, "Tab", "my modules or the store")
		add(true, "↑↓", "select")
		if state.sharingPane == 0 {
			add(true, "Enter", "change")
			add(true, "R", "reload")
		} else {
			add(true, "L", "load the catalog")
			add(true, "Enter", "install")
			add(true, "U", "store address")
		}
	case screenSettings:
		add(true, "↑↓", "select")
		add(true, "Enter", "change")
		add(true, "R", "reload")
	}
	return hints
}

func (state model) helpView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	hints := state.keyList()
	hints = append(hints, keyHint{key: "1…" + string(rune('0'+len(state.screens()))), text: state.t("screens at the top of the window")})
	if state.screen == screenAgent {
		hints = append(hints, keyHint{key: "Ctrl+C", text: state.t("quit")})
	} else {
		hints = append(hints, keyHint{key: "Q, Ctrl+C", text: state.t("quit")})
	}
	keyWidth := 0
	for _, hint := range hints {
		keyWidth = max(keyWidth, cellWidth(hint.key))
	}
	lines := []string{cyan.Render(consoletext.Line(state.t("Keys of this screen"), innerWidth)), ""}
	for _, hint := range hints {
		lines = append(lines, value.Render(padCells(hint.key, keyWidth))+"  "+dim.Render(consoletext.Line(hint.text, max(1, innerWidth-keyWidth-2))))
	}
	if len(lines) > innerHeight {
		lines = append(lines[:max(0, innerHeight-1)], dim.Render("…"))
	}
	return box(strings.Join(lines, "\n"), width, height)
}
