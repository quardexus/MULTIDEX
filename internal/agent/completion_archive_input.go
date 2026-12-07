// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"

	"github.com/quardexus/multidex/internal/inference"
)

type archiveLogicalMessages struct {
	Count     int    `json:"count"`
	UTF8Bytes int64  `json:"utf8_bytes"`
	SHA256    string `json:"sha256"`
}

type archiveBootstrapSummary struct {
	Schema             string `json:"schema"`
	Use                string `json:"use"`
	OriginalCharacters int    `json:"original_characters"`
	Characters         int    `json:"characters"`
	Limit              int    `json:"limit"`
	ReplacementCount   int    `json:"replacement_count"`
	ReplacementsSHA256 string `json:"replacements_sha256"`
}

type completionArchiveInput struct {
	SessionID        string                       `json:"session_id"`
	TurnID           string                       `json:"turn_id"`
	TurnNumber       uint64                       `json:"turn_number"`
	RequestID        string                       `json:"request_id"`
	Provider         string                       `json:"provider"`
	Model            string                       `json:"model"`
	Effort           string                       `json:"effort,omitempty"`
	Profile          inference.GenerationProfile  `json:"profile"`
	ManagedTools     bool                         `json:"managed_tools"`
	CLIIsolation     inference.CLIIsolationPolicy `json:"cli_isolation,omitempty"`
	StructuredOutput *inference.StructuredOutput  `json:"structured_output,omitempty"`
	PrefixCache      *inference.PrefixCache       `json:"prefix_cache,omitempty"`
	System           string                       `json:"system"`
	Messages         []inference.Message          `json:"messages"`
	Context          *ContextAssembly             `json:"context,omitempty"`
	Flow             *FlowPin                     `json:"flow,omitempty"`
	MessagesCapture  string                       `json:"messages_capture,omitempty"`
	ContextCapture   string                       `json:"context_capture,omitempty"`
	LogicalMessages  *archiveLogicalMessages      `json:"logical_messages,omitempty"`
	BootstrapSummary *archiveBootstrapSummary     `json:"bootstrap_projection_summary,omitempty"`
}

// Record a healthy native continuation once, as the new messages prepared for
// the existing session. The adapter's dispatch records remain authoritative
// about what was attempted (including a possible create/reseed fallback).
// The complete logical history stays in the conversation store and in the
// inference request. Changing diagnostics must never change provider input.
func makeCompletionArchiveInput(sessionID string, turn Turn, request inference.Request) (completionArchiveInput, error) {
	input := completionArchiveInput{SessionID: sessionID, TurnID: turn.ID, TurnNumber: turn.Number, RequestID: turn.RequestID,
		Provider: request.Provider, Model: request.Model, Effort: request.Effort, Profile: request.Profile,
		ManagedTools: request.ManagedTools, CLIIsolation: request.CLIIsolation, StructuredOutput: request.StructuredOutput,
		PrefixCache: request.PrefixCache, System: request.System, Messages: request.Messages, Context: turn.Context, Flow: cloneFlowPin(turn.Flow)}
	if request.Native == nil || request.Native.Action != inference.NativeActionResume || request.Native.RetryBootstrap {
		return input, nil
	}
	summary, err := summarizeArchiveMessages(request.Messages)
	if err != nil {
		return completionArchiveInput{}, err
	}
	input.MessagesCapture, input.LogicalMessages = "native_delta", &summary
	input.Messages = append([]inference.Message{}, request.Native.Delta...)
	// Preserve the exact root, flow and fingerprint basis used by legacy native
	// recovery. A prepared fallback's replacement bodies are redundant with the
	// durable history and must not grow every normal resume archive.
	if turn.Context != nil {
		assembly := *turn.Context
		input.Context = &assembly
		if assembly.Native != nil {
			native := *assembly.Native
			assembly.Native = &native
			if projection := native.BootstrapProjection; projection != nil {
				raw, err := json.Marshal(projection.Replacements)
				if err != nil {
					return completionArchiveInput{}, err
				}
				input.BootstrapSummary = &archiveBootstrapSummary{Schema: projection.Schema, Use: projection.Use,
					OriginalCharacters: projection.OriginalCharacters, Characters: projection.Characters, Limit: projection.Limit,
					ReplacementCount: len(projection.Replacements), ReplacementsSHA256: sha256Hex(raw)}
				native.BootstrapProjection = nil
				input.ContextCapture = "metadata"
			}
		}
	}
	return input, nil
}

// Hash the standard JSON array without allocating another full-history JSON
// buffer. UTF8Bytes counts message content bytes, not tokens or wire bytes.
func summarizeArchiveMessages(messages []inference.Message) (archiveLogicalMessages, error) {
	summary := archiveLogicalMessages{Count: len(messages)}
	hash := sha256.New()
	if messages == nil {
		_, _ = io.WriteString(hash, "null")
	} else {
		_, _ = io.WriteString(hash, "[")
		for index, message := range messages {
			if index != 0 {
				_, _ = io.WriteString(hash, ",")
			}
			raw, err := json.Marshal(message)
			if err != nil {
				return archiveLogicalMessages{}, err
			}
			_, _ = hash.Write(raw)
			summary.UTF8Bytes += int64(len(message.Content))
		}
		_, _ = io.WriteString(hash, "]")
	}
	summary.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return summary, nil
}
