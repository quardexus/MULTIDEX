// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
)

// ModuleDevelopmentInstructionTopic is an on-demand authoring topic. The
// descriptions and documents come from the same live catalogue as the native
// tools/8 agent; an integration must not maintain a second copy of that policy.
type ModuleDevelopmentInstructionTopic struct {
	Topic string `json:"topic"`
	When  string `json:"when"`
}

func moduleDevelopmentTopic(topic string) bool {
	switch topic {
	case "create", "edit", "tools", "sources", "build", "ui", "ecosystem", "environments",
		"app-api", "app-tools", "app-integration", "app-popups", "app-events", "app-drag-drop", "app-skills", "app-agents":
		return true
	}
	// Build's nested server and QBOX 1 topics, the stack leaves and the
	// read-only Multidex feature guide with its areas answer external agents
	// with the same bytes as the native catalogue.
	return isBuildInstructionLeaf(topic) || isStackInstructionLeaf(topic) || isFeatureInstructionTopic(topic)
}

// ModuleDevelopmentInstructionIndex lists the package-authoring topics and the
// read-only Multidex feature guide. It does not grant access to native
// conversation, provider or host controls.
func ModuleDevelopmentInstructionIndex() []ModuleDevelopmentInstructionTopic {
	var topics []ModuleDevelopmentInstructionTopic
	for _, entry := range instructionTopics(memoryAutoToolsMode) {
		if moduleDevelopmentTopic(entry.ID) && !UnlistedInstructionTopic(entry.ID) {
			topics = append(topics, ModuleDevelopmentInstructionTopic{Topic: entry.ID, When: entry.When})
		}
	}
	return topics
}

// ReadModuleDevelopmentInstruction returns the byte-identical envelope used
// by native instructions.read, including generated tool contracts and the
// body's version/hash. Consumers adapt the transport, never the document.
func ReadModuleDevelopmentInstruction(topic string) (json.RawMessage, error) {
	if !moduleDevelopmentTopic(topic) {
		return nil, fmt.Errorf("unknown module-development instruction topic %q", topic)
	}
	return readInstruction(topic, memoryAutoToolsMode)
}
