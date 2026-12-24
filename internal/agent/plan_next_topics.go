// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"strings"
)

// PlanNextStep is the host's instruction beside the topics a ready project
// plan names. It is the one order every app-authoring text repeats:
// activity.set, projects.plan, these topics, then stage, build and install.
const PlanNextStep = "Read next_topics in this order (a topic you still hold answers already_in_context), then apps.stage with this plan_ref and plan_revision, apps.build and apps.install. Backend apps sit behind /v1/<app-name>/ (prefix stripped): register /health and /api/... at server root and keep every frontend fetch/asset URL module-relative (never leading /)."

// PlanChoicesStep is the host's instruction beside a plan that still waits
// for choices (input_required). Its next_call is the exact projects.configure
// call that answers them, with the plan's plan_ref and revision in place: the
// order reads no topic before the plan is ready, and only environments carries
// the projects.configure contract, so without it a model guessed the shape
// (revision for expected_revision, arrays for multiple choices) and spent a
// rejected call on each guess (L3 instruction-tree, wave 2). It stays short:
// a stack card's receipt must keep its chat preview (PlanReceiptPreviewBytes).
const PlanChoicesStep = "Send next_call with each answer set to what the user chose or their request establishes: option ids of that choice, comma-separated where multiple is true, as one string; a suggestion alone is not a choice. environments documents projects.configure."

// PlanNoOptionStep replaces PlanChoicesStep when a choice has no option to
// answer with, as environment_id has until an environment for the selected
// stack is ready on this host. Such a plan has no next_call.
const PlanNoOptionStep = "A choice without options cannot be answered yet: for environment_id prepare or attach an environment with stacks.prepare or stacks.attach (environments documents them), then read projects.status."

// PlanReceiptPreviewBytes is the size up to which a plan receipt keeps its
// chat preview, and with it the stack card and the turn's pause on that card
// (shouldPauseForProjectPlan, projectToolStep). The host adds a waiting plan's
// guidance only where it keeps a receipt that fits within this size.
const PlanReceiptPreviewBytes = planReceiptBytes

// The placeholders of next_call's answers. The native action takes one string
// per choice; a multiple choice joins its option ids with commas. They avoid
// angle brackets and the ampersand, which Go's JSON encoder writes as Unicode
// escapes, so the model reads the call as written.
const (
	planAnswerPlaceholder  = "{option id}"
	planAnswersPlaceholder = "{option ids, comma-separated}"
)

// PlanChoice is a choice of a plan that waits for answers, as its receipt
// lists it: the choice id, whether it takes several options and how many
// options it offers.
type PlanChoice struct {
	ID       string
	Multiple bool
	Options  int
}

// PlanConfigureCall returns next_call: the projects.configure tool call that
// answers every listed choice of the plan planRef at revision, one placeholder
// answer per choice. It returns nil when there is no choice or a choice has
// no option to answer with.
func PlanConfigureCall(planRef string, revision uint64, choices []PlanChoice) json.RawMessage {
	if len(choices) == 0 {
		return nil
	}
	answers := make(map[string]string, len(choices))
	for _, choice := range choices {
		if choice.Options == 0 {
			return nil
		}
		answers[choice.ID] = planAnswerPlaceholder
		if choice.Multiple {
			answers[choice.ID] = planAnswersPlaceholder
		}
	}
	type configureArgs struct {
		PlanRef          string            `json:"plan_ref"`
		ExpectedRevision uint64            `json:"expected_revision"`
		Answers          map[string]string `json:"answers"`
	}
	raw, err := json.Marshal(struct {
		Type string        `json:"type"`
		Tool string        `json:"tool"`
		Args configureArgs `json:"args"`
	}{"tool_call", "projects.configure", configureArgs{planRef, revision, answers}})
	if err != nil {
		return nil
	}
	return raw
}

// PlanNextTopics names, in reading order, the instruction topics a ready
// project plan needs next: create for a new app or edit for a plan on an
// existing package (base_ref), the selected provider's stack leaf, the core
// build topic, build/server when the plan has a backend, build/console when the
// module gets a console client and app-api when the app declares a module API.
// A provider without a stack leaf of its own (a custom one) brings its
// instructions through stacks.resource instead.
func PlanNextTopics(baseRef, providerID string, backend, api, console bool) []string {
	topics := []string{"create"}
	if baseRef != "" {
		topics[0] = "edit"
	}
	if leaf := "stacks/" + strings.TrimPrefix(providerID, "multidex."); strings.HasPrefix(providerID, "multidex.") && isStackInstructionLeaf(leaf) {
		topics = append(topics, leaf)
	}
	topics = append(topics, "build")
	if backend {
		topics = append(topics, "build/server")
	}
	if console {
		topics = append(topics, "build/console")
	}
	if api {
		topics = append(topics, "app-api")
	}
	return topics
}
