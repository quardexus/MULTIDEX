// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import "strings"

// The ways a person uses a module: its page in Multidex and its own console client.
const (
	InterfaceGUI = "gui"
	InterfaceCLI = "cli"
)

// HasInterface reports whether the plan gives the module this interface.
func (spec BuildSpec) HasInterface(name string) bool {
	for _, chosen := range spec.Interfaces {
		if chosen == name {
			return true
		}
	}
	return false
}

// PHP runs behind its own built-in server, which takes no console argument.
func consoleProfile(id string) bool { return !strings.HasPrefix(id, "multidex.php/") }

func noConsole(profile Profile) *bool {
	if !profile.Backend || consoleProfile(profile.ID) {
		return nil
	}
	return new(bool)
}

// A plan saved before this choice existed has none and keeps what its package has.
func normalizeInterfaces(spec *BuildSpec) error {
	if spec.Interfaces == nil {
		return nil
	}
	gui, cli := false, false
	for _, name := range spec.Interfaces {
		switch {
		case name == InterfaceGUI && !gui:
			gui = true
		case name == InterfaceCLI && !cli:
			cli = true
		default:
			return &Failure{Code: "invalid_interface", Message: "Interfaces are gui, cli or both, each once."}
		}
	}
	switch {
	case !gui && !cli:
		return &Failure{Code: "invalid_interface", Message: "Choose at least one interface: gui, cli or both."}
	case cli && !spec.Backend:
		return &Failure{Code: "interface_unavailable", Message: "A console interface needs a backend stack: a static page has no program to run in a terminal."}
	case cli && !consoleProfile(spec.ProfileID):
		return &Failure{Code: "interface_unavailable", Message: "This stack cannot start a console client. Choose another backend stack or leave cli out."}
	case cli && len(spec.Targets) > 0 && !HasNativeTargets(spec.Targets):
		return &Failure{Code: "interface_unavailable", Message: "A console interface needs a desktop target: a container cannot open a terminal."}
	}
	spec.Interfaces = spec.Interfaces[:0:0]
	if gui {
		spec.Interfaces = append(spec.Interfaces, InterfaceGUI)
	}
	if cli {
		spec.Interfaces = append(spec.Interfaces, InterfaceCLI)
	}
	return nil
}
