// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import "strings"

// InstructionLink describes a conditional navigation edge, not a dependency
// to load eagerly. Shared leaves have exactly one body regardless of the root
// (create/edit/control) from which the model reaches them.
type InstructionLink struct {
	Topic string `json:"topic"`
	When  string `json:"when"`
}

var appInstructionLeaves = []struct{ ID, When string }{
	{"app-api", "API topics for new or edited features."},
	{"app-tools", "Tools, frame/native handlers and data batches."},
	{"app-integration", "Cross-app calls, dependencies and host HTTP/SDK routes."},
	{"app-popups", "Theme and language bootstrap, shell-style dialogs, palettes, focus and dismissal."},
	{"app-events", "Event publish/subscribe and reconnect reconciliation."},
	{"app-drag-drop", "User-directed drag/drop between module views."},
	{"app-skills", "Sequential composition of verified tools."},
	{"app-agents", "Create/restore/use app-owned persistent agents."},
}

// Build's nested topics: the HTTP server contract that only apps with a
// server need, and the QBOX 1 recipes that only an edit of a legacy package
// needs. Like stacks/*, they are enumerated without a root line of their own.
var buildInstructionLeaves = []struct{ ID, When string }{
	{"build/server", "HTTP server contract: assigned PORT, /health, module-relative URLs, /_dexus/init, data and tokens."},
	{"build/console", "The module's own terminal interface (plan interfaces include cli): client start, screen, keys and the /_dexus/console probe."},
	{"build/legacy", "QBOX 1 packages without a project plan: Go/Node launch recipes and older build syntax."},
}

// The Multidex feature guide answers questions about the product itself. Its
// entry is the only root table-of-contents line it adds: a map whose links
// lead to one short nested topic per area, readable and enumerated like every
// topic.
var featureInstructionTopics = []struct{ ID, When string }{
	{"features", "Read to answer what Multidex can do, where a feature is and how to use it."},
	{"features/shell", "Sidebar, Dashboard, app tabs and split panes, settings, tray and the phone layout."},
	{"features/profile", "The optional Quardexus account: sign in, create an account, email, password and sessions."},
	{"features/apps", "Installing, configuring, starting, stopping, versions and removing apps."},
	{"features/store", "Remote Store catalogues, installs, app updates and Add OS support."},
	{"features/sharing", "Sharing installed apps with other Multidex instances."},
	{"features/permissions", "App-to-app API policy, permission requests and one-time action approvals."},
	{"features/security", "Where secrets are kept, What to restore, secret transfer files and the publisher identity."},
	{"features/building", "Creating and editing apps with the agent, the stack choice card and Development environments."},
	{"features/agent", "The AI panel: chats, history, composer, queue, questions and the agent's tools."},
	{"features/models", "AI providers and models, the built-in model and CLI agents."},
	{"features/automation", "Schedules, subtasks, Smart Memory and context optimization."},
	{"features/mcp", "The MCP server for external agents: port, permissions, tools, resources and prompts."},
	{"features/updates", "How Multidex updates itself."},
	{"features/remote", "Local-network access and the admin token, launch options and diagnostics."},
}

// unlistedInstructionTopics can be read, but no list, map or link names them:
// the host does, where they apply. Plexus is known only to the accounts that
// try it out.
var unlistedInstructionTopics = []struct{ ID, When string }{
	{"features/devices", "Plexus: one agent on all devices of the owner: contours, orders, tasks, moving apps and shared models."},
}

// UnlistedInstructionTopic reports a topic that is read only by its exact name.
func UnlistedInstructionTopic(topic string) bool {
	for _, entry := range unlistedInstructionTopics {
		if topic == entry.ID {
			return true
		}
	}
	return false
}

var stackInstructionLeaves = []struct{ ID, When string }{
	{"stacks/web", "Static Web profile, browser-ready assets and optional declared frame APIs."},
	{"stacks/node", "Node JavaScript/TypeScript HTTP profile, locked npm dependencies and bundling limits."},
	{"stacks/go", "Go HTTP profile, module locks, exact targets and native outputs."},
	{"stacks/python", "Python HTTP profile, hashed wheel dependencies and isolated runtime assets."},
	{"stacks/php", "PHP router and locked Composer profiles, managed listener and runtime requirements."},
	{"stacks/dotnet", ".NET self-contained/framework-dependent profiles, locked restore and actual runtime requirements."},
	{"stacks/jvm", "Plain Java, Maven and Gradle/Kotlin profiles, complete pinned tooling and dependency locks."},
	{"stacks/rust", "Rust Cargo HTTP profile, lockfile, binary selection and platform linker."},
	{"stacks/cpp", "C/C++ CMake HTTP profile, complete SDK, installed executable and runtime assets."},
}

var instructionGraph = map[string][]InstructionLink{
	"create":          {{"build", "Package and install the implemented app."}, {"build/server", "The plan has a backend: HTTP server contract."}, {"app-integration", "Prefer the Multidex main-menu API for the app's main navigation."}, {"app-api", "Add callable capabilities, integrations or an app-owned agent."}, {"ui", "When current host Results review policy or an explicit user request calls for runtime verification."}},
	"edit":            {{"sources", "Capture and inspect the existing app and exact version."}, {"build", "Build/install changes with source hashes."}, {"build/server", "The app has or gains a backend: HTTP server contract."}, {"build/legacy", "A QBOX 1 package without a project plan (manifest format_version 1.0)."}, {"app-integration", "Prefer the Multidex main-menu API when adding or changing main navigation."}, {"app-api", "Change capabilities, integrations or an app-owned agent."}, {"ui", "When current host Results review policy or an explicit user request calls for runtime verification."}},
	"control":         {{"tools", "Discover and call existing capabilities."}, {"ui", "Observe or operate a live window."}, {"schedules", "Manage requested future or recurring work."}},
	"build":           {{"build/server", "The app has a backend or another server."}, {"build/console", "The plan's interfaces include cli."}, {"app-integration", "Prefer the Multidex main-menu API for the app's sections."}, {"app-api", "Author or change an API or integration."}, {"sources", "Read or edit existing source."}, {"ui", "When current host Results review policy or an explicit user request calls for runtime verification."}},
	"build/server":    {{"build", "Stage, build and install the package."}, {"app-tools", "Declare HTTP tool handlers."}, {"app-integration", "Call host APIs and other apps."}, {"app-popups", "Theme and language bootstrap of the served interface."}, {"build/console", "The app also gets a terminal interface."}},
	"build/console":   {{"build", "Stage, build and install the package."}, {"build/server", "The running server the console client talks to."}, {"app-tools", "Tools give the module generic screens in the Multidex console."}},
	"build/legacy":    {{"build", "Shared stage, build and install contract."}, {"build/server", "HTTP server contract of a Go or Node backend."}, {"edit", "The edit workflow."}},
	"ecosystem":       {{"app-api", "Implement cooperation between apps."}, {"workers", "Delegate an independent part of the current agent task."}},
	"app-api":         {{"app-tools", "Declare tools, implement handlers or accept data batches."}, {"app-integration", "Call other apps or host services."}, {"app-events", "Publish or subscribe to state changes."}, {"app-drag-drop", "Transfer selected data between visible module views by a user drag gesture."}, {"app-skills", "Declare sequential composition of tools."}, {"app-agents", "Give the app its own persistent agent."}},
	"app-integration": {{"app-drag-drop", "Add draggable data or drop targets to the module interface."}, {"app-popups", "Theme and language bootstrap of the module interface."}},
	"app-drag-drop":   {{"app-tools", "A dropped reference requires an explicit capability call to resolve or import it."}, {"app-integration", "Declare permissions for any subsequent cross-app calls."}},
	"app-tools":       {{"app-integration", "The handler calls another application's capability."}, {"build", "Package the complete declaration and handlers."}, {"build/server", "HTTP handlers on the assigned PORT."}},
	"app-events":      {{"app-integration", "Declare the producer/consumer dependency and use the shared SDK."}},
	"app-skills":      {{"app-integration", "Declare exact cross-app dependencies."}, {"app-tools", "Check component schemas and effects."}},
	"app-agents":      {{"workers", "Understand task delegation by the created LLM agent."}, {"app-integration", "Use the scoped host SDK and API routes."}, {"memory", "Submit explicit memory data and verify durable results when memory is enabled."}},
}

func instructionLinks(topic, mode string) []InstructionLink {
	if !hasAutomaticMemory(mode) {
		return nil
	}
	links := append([]InstructionLink(nil), instructionGraph[topic]...)
	if topic == "create" || topic == "edit" || topic == "build" {
		links = append(links, InstructionLink{"environments", "Prepare or attach an environment, or change targets or the source policy."})
		links = append(links, InstructionLink{"app-popups", "Theme and language bootstrap, dialogs and popups in the shell style."})
	}
	if topic == "app-popups" {
		links = append(links, InstructionLink{"build", "Stage, build and install the module."}, InstructionLink{"app-integration", "Discover the host language catalogue through the supported SDK."})
	}
	if topic == "environments" {
		links = append(links, InstructionLink{"build", "Stage and build using the ready plan reference and revision."}, InstructionLink{"build/server", "HTTP server contract of every backend profile."}, InstructionLink{"app-api", "Declare useful module capabilities for other apps and agents."})
		for _, leaf := range stackInstructionLeaves {
			links = append(links, InstructionLink{leaf.ID, leaf.When})
		}
	}
	if isStackInstructionLeaf(topic) {
		links = append(links, InstructionLink{"environments", "Prepare or attach a missing environment, or change exact targets or source choices."}, InstructionLink{"build", "Stage, build and install with the ready plan."})
		if topic != "stacks/web" {
			links = append(links, InstructionLink{"build/server", "Shared HTTP server contract: PORT, /health, URLs, init and data."})
		}
		links = append(links, InstructionLink{"app-api", "Declare useful callable capabilities using module API 1.0 or 1.1."})
	}
	if topic == "features" {
		for _, area := range featureInstructionTopics[1:] {
			links = append(links, InstructionLink{area.ID, area.When})
		}
		links = append(links, InstructionLink{"control", "Do it for the user through an installed app's capabilities or interface."}, InstructionLink{"create", "Build a missing feature as a new module."})
	}
	if isFeatureAreaTopic(topic) {
		links = append(links, InstructionLink{"features", "The map of all areas and the answering rules."})
		switch topic {
		case "features/building":
			links = append(links, InstructionLink{"create", "The agent's workflow for a new app."}, InstructionLink{"edit", "The agent's workflow for an existing app."}, InstructionLink{"environments", "Development stacks, SDKs and targets in depth."})
		case "features/agent", "features/apps", "features/devices":
			links = append(links, InstructionLink{"tools", "Exact contracts of installed app capabilities."})
		}
	}
	return links
}

func isStackInstructionLeaf(topic string) bool {
	for _, leaf := range stackInstructionLeaves {
		if topic == leaf.ID {
			return true
		}
	}
	return false
}

func isBuildInstructionLeaf(topic string) bool {
	for _, leaf := range buildInstructionLeaves {
		if topic == leaf.ID {
			return true
		}
	}
	return false
}

func isFeatureInstructionTopic(topic string) bool {
	for _, entry := range featureInstructionTopics {
		if topic == entry.ID {
			return true
		}
	}
	return UnlistedInstructionTopic(topic)
}

// isFeatureAreaTopic reports one of the nested areas of the feature guide.
func isFeatureAreaTopic(topic string) bool {
	return strings.HasPrefix(topic, "features/") && isFeatureInstructionTopic(topic)
}

// nestedInstructionTopic is readable and listed in the exact topic enum, but
// has no line of its own in the root table of contents: the features/* areas
// are reached from features, build/server and build/legacy from build, create
// and edit, and every stacks/* leaf from environments and the plan receipt.
func nestedInstructionTopic(topic string) bool {
	return isFeatureAreaTopic(topic) || isBuildInstructionLeaf(topic) || isStackInstructionLeaf(topic)
}

func isAppInstructionLeaf(topic string) bool {
	for _, leaf := range appInstructionLeaves {
		if topic == leaf.ID {
			return true
		}
	}
	return false
}
