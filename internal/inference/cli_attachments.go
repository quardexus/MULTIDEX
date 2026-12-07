// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// Claude's ordinary provider role has no native tools. An attached file enables
// only Read and exact grants for the verified private input copies. dontAsk and
// existing administrator rules remain in force; this does not enable a shell,
// edits, native delegation or blanket filesystem approval.
func claudeAttachmentReadArgs(args []string, messages []Message, removeArtifact func(string) error, questions ...bool) ([]string, func() error, error) {
	cleanup := func() error { return nil }
	ask := len(questions) == 1 && questions[0]
	var rules []string
	seen := map[string]Attachment{}
	for _, attachment := range messageAttachments(messages) {
		if err := validateCLIAttachment(attachment); err != nil {
			return nil, nil, err
		}
		path := filepath.Clean(attachment.Path)
		if previous, ok := seen[path]; ok {
			if previous.Bytes != attachment.Bytes || previous.SHA256 != attachment.SHA256 {
				return nil, nil, fmt.Errorf("conflicting CLI file input manifests")
			}
			continue
		}
		seen[path] = attachment
		rules = append(rules, claudeAttachmentReadRule(path))
	}
	if len(rules) == 0 && !ask {
		return args, cleanup, nil
	}
	// A settings file avoids both Windows argv limits and the CLI's whitespace
	// splitting of --allowedTools. Each path remains one literal permission rule.
	permissions := map[string]any{}
	if len(rules) != 0 {
		permissions["allow"] = rules
	}
	if ask {
		permissions["ask"] = []string{"AskUserQuestion"}
	}
	policy, _ := json.Marshal(map[string]any{"permissions": permissions})
	path, cleanup, err := cliInstructionFile("claude-attachment-policy", string(policy), removeArtifact)
	if err != nil {
		return nil, nil, err
	}
	result := append([]string(nil), args...)
	for index := 0; index+1 < len(result); index++ {
		if result[index] == "--tools" {
			var tools []string
			if len(rules) != 0 {
				tools = append(tools, "Read")
			}
			if ask {
				tools = append(tools, "AskUserQuestion")
			}
			result[index+1] = strings.Join(tools, ",")
			return append(result, "--settings", path), cleanup, nil
		}
	}
	return nil, nil, errors.Join(fmt.Errorf("Claude file inputs require an explicit native tool policy"), cleanup())
}

func validateCLIAttachment(attachment Attachment) error {
	if err := validateAttachmentManifest(attachment); err != nil {
		return err
	}
	if !filepath.IsAbs(attachment.Path) || strings.IndexFunc(attachment.Path, unicode.IsControl) >= 0 {
		return fmt.Errorf("CLI file input requires an absolute private copy path")
	}
	info, err := os.Lstat(attachment.Path)
	if err != nil {
		return fmt.Errorf("CLI file input is unavailable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != attachment.Bytes {
		return fmt.Errorf("CLI file input must be a bounded regular file matching its manifest")
	}
	file, err := os.Open(attachment.Path)
	if err != nil {
		return fmt.Errorf("CLI file input: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, maxInferenceAttachmentBytes+1))
	if err != nil || size != attachment.Bytes || hex.EncodeToString(hash.Sum(nil)) != attachment.SHA256 {
		return fmt.Errorf("CLI file input bytes do not match their manifest")
	}
	return nil
}

// Claude matches Read paths using gitignore rules. An extra leading slash
// denotes the filesystem root; Windows drive paths use /c/... POSIX form.
// https://code.claude.com/docs/en/permissions#read-and-edit
func claudeAttachmentReadRule(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	if len(path) >= 3 && path[1] == ':' && path[2] == '/' {
		path = "/" + strings.ToLower(path[:1]) + path[2:]
	}
	path = strings.NewReplacer("*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]").Replace(path)
	return "Read(/" + path + ")"
}
