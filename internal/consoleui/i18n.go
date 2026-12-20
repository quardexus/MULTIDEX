// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"os"
	"strings"
)

// The terminal catalog is intentionally independent from the browser's
// localStorage-backed language. Multidex has no backend locale contract, so a
// console may switch language for its own lifetime without claiming that the
// graphical UI changed too.
var terminalCatalog = map[string]map[string]string{
	"en": {
		"nav.library": "Library", "nav.agent": "Agent", "nav.providers": "Providers", "nav.sharing": "Sharing", "nav.settings": "Settings",
		"tab.overview": "Overview", "tab.logs": "Logs", "tab.details": "Details", "tab.config": "Config",
		"tab.group": "Group", "tab.versions": "Versions", "tab.permissions": "API access",
		"settings.title": "PLATFORM CONTROL", "settings.language": "Terminal language",
		"settings.language.detail": "Changes this terminal only; browser language remains browser-owned",
		"settings.autostart":       "Autostart Library", "settings.localhost": "Only localhost",
		"settings.policy": "App API policy", "settings.browser": "Open browser",
		"footer.quit": "q quit", "language.en": "English", "language.ru": "Russian",
	},
	"ru": {
		"nav.library": "Библиотека", "nav.agent": "Агент", "nav.providers": "Провайдеры", "nav.sharing": "Общий доступ", "nav.settings": "Настройки",
		"tab.overview": "Обзор", "tab.logs": "Логи", "tab.details": "Сведения", "tab.config": "Конфигурация",
		"tab.group": "Группа", "tab.versions": "Версии", "tab.permissions": "Доступ API",
		"settings.title": "УПРАВЛЕНИЕ ПЛАТФОРМОЙ", "settings.language": "Язык терминала",
		"settings.language.detail": "Меняет только этот терминал; язык браузера хранится отдельно в браузере",
		"settings.autostart":       "Автозапуск библиотеки", "settings.localhost": "Только localhost",
		"settings.policy": "Политика API приложений", "settings.browser": "Открывать браузер",
		"footer.quit": "q выход", "language.en": "Английский", "language.ru": "Русский",
	},
}

func normalizeTerminalLanguage(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
			if language = strings.TrimSpace(os.Getenv(key)); language != "" {
				break
			}
		}
	}
	language = strings.ToLower(strings.ReplaceAll(language, "_", "-"))
	if language == "ru" || strings.HasPrefix(language, "ru-") || strings.HasPrefix(language, "russian") {
		return "ru"
	}
	return "en"
}

func terminalText(language, key, fallback string) string {
	language = normalizeTerminalLanguage(language)
	if text := terminalCatalog[language][key]; text != "" {
		return text
	}
	if text := terminalCatalog["en"][key]; text != "" {
		return text
	}
	return fallback
}

func (state model) tr(key, fallback string) string {
	return terminalText(state.language, key, fallback)
}

func (state model) tabLabel(index int, fallback string) string {
	keys := []string{"tab.overview", "tab.logs", "tab.details", "tab.config", "tab.group", "tab.versions", "tab.permissions"}
	if index < 0 || index >= len(keys) {
		return fallback
	}
	return state.tr(keys[index], fallback)
}
