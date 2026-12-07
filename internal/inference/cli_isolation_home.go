// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxCodexAuthFileBytes int64 = 4 << 20

// prepareCodexIsolationHome creates the whole per-call Codex state boundary.
// Only the current short-lived access token and its account binding cross into the child process;
// config, refresh credentials, global instructions, plugins, skills, history,
// and sessions must not enter an isolated worker.
func prepareCodexIsolationHome(removeArtifact func(string) error) (_ string, cleanup func() error, err error) {
	home, err := os.MkdirTemp("", "multidex-codex-home-*")
	if err != nil {
		return "", nil, fmt.Errorf("create isolated Codex home: %w", err)
	}
	removeHome := func() error { return removeArtifact(home) }
	cleanup = removeHome
	defer func() {
		if err != nil {
			if cleanupErr := removeHome(); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup incomplete isolated Codex home: %w", cleanupErr))
			}
		}
	}()
	if err = protectCLIIsolationPath(home, true); err != nil {
		return "", nil, fmt.Errorf("protect isolated Codex home: %w", err)
	}

	sourceHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if sourceHome == "" {
		userHome, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", nil, fmt.Errorf("locate Codex auth home: %w", homeErr)
		}
		sourceHome = filepath.Join(userHome, ".codex")
	}
	if sourceHome, err = filepath.Abs(sourceHome); err != nil {
		return "", nil, fmt.Errorf("resolve Codex auth home: %w", err)
	}
	auth, err := readCodexExternalAuth(filepath.Join(sourceHome, "auth.json"))
	if err != nil {
		return "", nil, err
	}
	// Codex's CODEX_ACCESS_TOKEN environment variable is for programmatic
	// identity/PAT auth, not ChatGPT OAuth. The supported external-token mode
	// carries no refresh credential and does not refresh the source login.
	content, err := json.Marshal(auth)
	if err != nil {
		return "", nil, fmt.Errorf("encode isolated Codex auth")
	}
	defer clear(content)
	authPath := filepath.Join(home, "auth.json")
	file, err := os.OpenFile(authPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("create isolated Codex auth: %w", err)
	}
	if err = protectCLIIsolationPath(authPath, false); err == nil {
		_, err = file.Write(content)
	}
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return "", nil, fmt.Errorf("write protected isolated Codex auth: %w", err)
	}
	return home, cleanup, nil
}

func removeCLIIsolationArtifact(path string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = os.RemoveAll(path); err == nil {
			return nil
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
		}
	}
	return err
}

type codexExternalAuth struct {
	Mode         string              `json:"auth_mode"`
	OpenAIAPIKey *string             `json:"OPENAI_API_KEY"`
	Tokens       codexExternalTokens `json:"tokens"`
	LastRefresh  time.Time           `json:"last_refresh"`
}

type codexExternalTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

func readCodexExternalAuth(sourcePath string) (codexExternalAuth, error) {
	var empty codexExternalAuth
	before, err := os.Lstat(sourcePath)
	if err != nil {
		return empty, fmt.Errorf("isolated Codex requires file-backed ChatGPT auth.json: %w", err)
	}
	if !before.Mode().IsRegular() || before.Mode()&fs.ModeSymlink != 0 || before.Size() <= 0 || before.Size() > maxCodexAuthFileBytes {
		return empty, fmt.Errorf("isolated Codex requires a bounded regular file-backed ChatGPT auth.json")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return empty, fmt.Errorf("open Codex auth.json: %w", err)
	}
	defer source.Close()
	opened, err := source.Stat()
	if err != nil || !os.SameFile(before, opened) || !opened.Mode().IsRegular() || opened.Size() != before.Size() {
		return empty, fmt.Errorf("Codex auth.json changed or resolved indirectly while opening")
	}
	content, err := io.ReadAll(io.LimitReader(source, maxCodexAuthFileBytes+1))
	if err != nil {
		return empty, fmt.Errorf("read Codex auth.json: %w", err)
	}
	defer clear(content)
	if int64(len(content)) != before.Size() || int64(len(content)) > maxCodexAuthFileBytes {
		return empty, fmt.Errorf("Codex auth.json changed size while reading")
	}
	var auth struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if !json.Valid(content) || json.Unmarshal(content, &auth) != nil {
		return empty, fmt.Errorf("isolated Codex auth.json is not valid JSON")
	}
	if auth.Mode != "chatgpt" || strings.TrimSpace(auth.Tokens.AccessToken) == "" ||
		strings.TrimSpace(auth.Tokens.AccountID) == "" || strings.TrimSpace(auth.Tokens.AccountID) != auth.Tokens.AccountID {
		return empty, fmt.Errorf("isolated Codex requires file-backed ChatGPT access-token auth with an account binding")
	}
	accessToken := strings.TrimSpace(auth.Tokens.AccessToken)
	return codexExternalAuth{
		Mode: "chatgptAuthTokens", LastRefresh: time.Now().UTC(),
		Tokens: codexExternalTokens{IDToken: accessToken, AccessToken: accessToken, AccountID: auth.Tokens.AccountID},
	}, nil
}

// isolatedCodexEnvironment preserves ordinary process discovery and transport
// settings while sourcing credentials only from the protected temporary home.
func isolatedCodexEnvironment(home string, base []string) []string {
	blocked := map[string]bool{
		"CODEX_HOME":         true,
		"CODEX_API_KEY":      true,
		"CODEX_ACCESS_TOKEN": true,
		"OPENAI_API_KEY":     true,
	}
	if base == nil {
		base = os.Environ()
	}
	environment := make([]string, 0, len(base)+1)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if !blocked[strings.ToUpper(name)] {
			environment = append(environment, entry)
		}
	}
	return append(environment, "CODEX_HOME="+home)
}
