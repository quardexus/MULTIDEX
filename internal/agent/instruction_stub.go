// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// instructionStubPrefix marks the short note that stands for an instruction
// read after host compaction removed its body from the working context.
const instructionStubPrefix = "[Multidex context maintenance] "

// instructionReadStub is the note that replaces the observation of a
// successful tools/8 instructions.read once host compaction covers it,
// whatever the topic's size: a topic can always be read again, so its body
// is neither kept nor summarized. Such a step never counts as a copy held in
// context (historicalStepReplayed is false for it), so the next read of the
// topic returns the full body instead of an already_in_context receipt.
func instructionReadStub(turn Turn, step ToolStep) (string, bool) {
	topic, version, ok := stubbedInstructionRead(turn, step)
	if !ok {
		return "", false
	}
	return instructionStubPrefix + "Instruction topic " + describeInstructionRead(topic, version) + " was read at turn " + fmt.Sprint(turn.Number) +
		"; its body is no longer in this context. Read it again with instructions.read if you need it.", true
}

// stubbedInstructionRead names the topic and version of a successful
// instructions.read of a tools/8 turn; only such reads are replaced by stubs.
func stubbedInstructionRead(turn Turn, step ToolStep) (string, string, bool) {
	if !hasAutomaticMemory(turn.Mode) || step.HostOrigin {
		return "", "", false
	}
	topic := projectedInstructionTopic(step)
	if topic == "" {
		return "", "", false
	}
	var document struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(step.Receipt.Result, &document)
	version := document.Version
	if len(version) > 128 || strings.TrimSpace(version) != version {
		version = ""
	}
	return topic, version, true
}

func describeInstructionRead(topic, version string) string {
	raw, _ := json.Marshal(topic)
	if version == "" {
		return string(raw)
	}
	return string(raw) + " version " + version
}

// summarizedInstructionReads lists, for the maintenance note after a
// checkpoint, the instruction topics read in the turns the checkpoint
// summary represents: their bodies are gone with the turn. Each topic appears
// once, with the version and turn of its latest read.
func summarizedInstructionReads(turns []Turn, view ContextCheckpointView) string {
	type read struct {
		version string
		turn    uint64
	}
	latest := map[string]read{}
	for _, turn := range turns {
		if checkpointReplaysTurn(view, turn) {
			continue
		}
		for _, step := range turn.Steps {
			if topic, version, ok := stubbedInstructionRead(turn, step); ok {
				latest[topic] = read{version, turn.Number}
			}
		}
	}
	if len(latest) == 0 {
		return ""
	}
	topics := make([]string, 0, len(latest))
	for topic := range latest {
		topics = append(topics, topic)
	}
	sort.Strings(topics)
	entries := make([]string, 0, len(topics))
	for _, topic := range topics {
		entries = append(entries, describeInstructionRead(topic, latest[topic].version)+" at turn "+fmt.Sprint(latest[topic].turn))
	}
	return " Instruction topics read in the summarized turns, whose bodies are no longer in this context (read a topic again if you need it): " + strings.Join(entries, "; ") + "."
}
