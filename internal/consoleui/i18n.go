// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"fmt"
	"os"
	"strings"
)

// The terminal has its own language: the browser keeps its choice to itself,
// and Multidex stores none on the host. Texts are written in English where
// they are used; russian (i18n_ru.go) holds the translation of each.

func normalizeTerminalLanguage(language string) string {
	language = strings.TrimSpace(language)
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if language != "" {
			break
		}
		language = strings.TrimSpace(os.Getenv(key))
	}
	if language == "" {
		language = systemLanguage()
	}
	language = strings.ToLower(strings.ReplaceAll(language, "_", "-"))
	if language == "ru" || strings.HasPrefix(language, "ru-") || strings.HasPrefix(language, "russian") {
		return "ru"
	}
	return "en"
}

func terminalText(language, english string, args ...any) string {
	if language == "ru" {
		if translated := russian[english]; translated != "" {
			english = translated
		}
	}
	if len(args) == 0 || !strings.Contains(english, "%") {
		return english
	}
	return fmt.Sprintf(english, args...)
}

// t returns a text of the console in the language of this terminal.
func (state model) t(english string, args ...any) string {
	return terminalText(state.language, english, args...)
}

func (state model) onOff(enabled bool) string {
	if enabled {
		return state.t("on")
	}
	return state.t("off")
}

func (state model) yesNo(value bool) string {
	if value {
		return state.t("yes")
	}
	return state.t("no")
}

func (state model) tabLabel(tab int) string {
	labels := map[int]string{
		tabOverview: "Overview", tabActions: "Actions", tabLogs: "Logs", tabDetails: "Details",
		tabConfig: "Config", tabGroup: "Group", tabVersions: "Versions", tabPermissions: "API access",
	}
	return state.t(labels[tab])
}
