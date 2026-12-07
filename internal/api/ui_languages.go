// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strings"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
)

const uiLanguagesPath = "/api/v1/ui/languages"

// UI context v1 transmits only two-letter lowercase language codes.
var uiLocaleCode = regexp.MustCompile(`^[a-z]{2}$`)

type uiLanguage struct {
	Code       string `json:"code"`
	NativeName string `json:"native_name"`
}

type uiLanguagesResult struct {
	Version        string       `json:"version"`
	DefaultLocale  string       `json:"default_locale"`
	SelectionScope string       `json:"selection_scope"`
	CurrentLocale  *string      `json:"current_locale"`
	Languages      []uiLanguage `json:"languages"`
	Count          int          `json:"count"`
}

// The shell and this API read one catalog from the current build's web assets.
// Current language is deliberately absent from server state: it belongs to a
// browser's localStorage and may differ between clients of this same server.
func readUILanguages(webFS fs.FS) (uiLanguagesResult, error) {
	var result uiLanguagesResult
	if webFS == nil {
		return result, fmt.Errorf("UI language catalog is unavailable")
	}
	raw, err := fs.ReadFile(webFS, "languages.json")
	if err != nil {
		return result, fmt.Errorf("read UI language catalog: %w", err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, fmt.Errorf("decode UI language catalog: %w", err)
	}
	if result.Version != "1.0" || len(result.Languages) == 0 {
		return result, fmt.Errorf("invalid UI language catalog version or empty languages")
	}
	listed := make(map[string]bool, len(result.Languages))
	for _, language := range result.Languages {
		if !uiLocaleCode.MatchString(language.Code) || strings.TrimSpace(language.NativeName) == "" || listed[language.Code] {
			return result, fmt.Errorf("invalid or duplicate UI language %q", language.Code)
		}
		listed[language.Code] = true
	}
	if !listed[result.DefaultLocale] {
		return result, fmt.Errorf("default UI language is absent from the catalog")
	}
	files, err := fs.ReadDir(webFS, "i18n")
	if err != nil {
		return result, fmt.Errorf("read bundled UI languages: %w", err)
	}
	found := 0
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		code := strings.TrimSuffix(file.Name(), ".json")
		if !listed[code] {
			return result, fmt.Errorf("bundled UI language %q is absent from the catalog", code)
		}
		found++
	}
	if found != len(listed) {
		return result, fmt.Errorf("UI language catalog references a missing bundled translation")
	}
	result.SelectionScope = "client"
	result.CurrentLocale = nil
	result.Count = len(result.Languages)
	return result, nil
}

func isUILanguagesRoute(method, path string) bool {
	return method == http.MethodGet && path == uiLanguagesPath
}

func (s *Server) handleUILanguages(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	result, err := readUILanguages(s.uiLanguagesFS)
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	if err != nil {
		jsonErr(w, "UI language catalog is unavailable in this build", http.StatusServiceUnavailable)
		return
	}
	jsonOK(w, result)
}

func uiLanguagesDeclaration() *appcontract.Declaration {
	return &appcontract.Declaration{
		Version: "1.0", Transport: "http", HTTPBase: "platform/mdx",
		Tools: []appcontract.Tool{{
			Name: "languages", Title: "List supported UI languages",
			Description: "Returns the supported UI languages and native names from this Multidex build, its default locale, and count. Language selection is per client; current_locale is null because the server cannot know a browser's current language. Modules use mdx.languages() to include their current mdx.context.lang.",
			Input:       map[string]interface{}{"type": "object", "additionalProperties": false},
			Output: map[string]interface{}{
				"type": "object", "additionalProperties": false,
				"properties": map[string]interface{}{
					"version":         map[string]interface{}{"type": "string", "enum": []interface{}{"1.0"}},
					"default_locale":  map[string]interface{}{"type": "string"},
					"selection_scope": map[string]interface{}{"type": "string", "enum": []interface{}{"client"}},
					"current_locale":  map[string]interface{}{"type": "null"},
					"count":           map[string]interface{}{"type": "integer", "minimum": 1},
					"languages": map[string]interface{}{
						"type": "array", "items": map[string]interface{}{
							"type": "object", "additionalProperties": false,
							"properties": map[string]interface{}{
								"code":        map[string]interface{}{"type": "string"},
								"native_name": map[string]interface{}{"type": "string"},
							},
							"required": []interface{}{"code", "native_name"},
						},
					},
				},
				"required": []interface{}{"version", "default_locale", "selection_scope", "current_locale", "languages", "count"},
			},
			SideEffects: "read", TimeoutMS: 10000, Transport: "http",
		}},
	}
}

func (s *Server) callMDXTool(tool string) appbus.CallResponse {
	if tool != "languages" {
		return appbus.CallResponse{Error: &appbus.CallError{Code: "unknown_tool", Message: "unknown Multidex platform capability"}}
	}
	result, err := readUILanguages(s.uiLanguagesFS)
	if err != nil {
		return appbus.CallResponse{Error: &appbus.CallError{Code: "unavailable", Message: "UI language catalog is unavailable in this build"}}
	}
	return appbus.CallResponse{OK: true, Result: result}
}
