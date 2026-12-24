// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"log"
	"slices"
	"sort"
	"strings"

	dexussrv "github.com/quardexus/dexus/server"
)

// ── Shortcut CLI args → app aliases ──────────────────────────────────────────
// A Multidex shortcut can carry launch flags for the apps it hosts by
// prefixing each flag with the app alias:
//
//	multidex.exe --media-manager-db-type=sqlite --media-manager-db-dsn D:\media.db
//
// The prefix is stripped and the flag is handed to that app for this run only
// (--db-type=sqlite above); saved launch profiles stay untouched. Values with
// a leading dash must use the =value form, otherwise they are read as flags.

// parseModuleCLIArgs routes prefixed args to their aliases. Aliases are
// matched longest-first, so --media-manager-db-type resolves to alias
// media-manager even when a shorter alias media exists. A space-separated
// value (the following token, unless it starts with a dash) travels with its
// flag. Tokens that match no alias are returned in unmatched.
func parseModuleCLIArgs(args, aliases []string) (perModule map[string][]string, unmatched []string) {
	sorted := append([]string(nil), aliases...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })

	perModule = map[string][]string{}
	for i := 0; i < len(args); i++ {
		token := args[i]
		name := strings.TrimLeft(token, "-")
		if name == "" || len(name) == len(token) {
			unmatched = append(unmatched, token)
			continue
		}
		flagPart, inline, hasInline := strings.Cut(name, "=")
		alias := ""
		exactAlias := false
		for _, candidate := range sorted {
			if candidate == "" {
				continue
			}
			// A bare alias with no flag after it is a user error; report it
			// instead of letting a shorter alias claim the tail as a flag.
			if flagPart == candidate {
				exactAlias = true
				break
			}
			if strings.HasPrefix(flagPart, candidate+"-") {
				alias = candidate
				break
			}
		}
		if exactAlias {
			unmatched = append(unmatched, token)
			continue
		}
		remainder := strings.TrimPrefix(flagPart, alias+"-")
		if alias == "" || remainder == "" {
			unmatched = append(unmatched, token)
			continue
		}
		rest := "--" + remainder
		if hasInline {
			perModule[alias] = append(perModule[alias], rest+"="+inline)
			continue
		}
		perModule[alias] = append(perModule[alias], rest)
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			perModule[alias] = append(perModule[alias], args[i+1])
			i++
		}
	}
	return perModule, unmatched
}

// persistentModuleArgs copies the persisted profile returned by GetModuleConfig.
// Dexus merges session arguments only when launching a process. Removing a
// matching suffix here would discard a real saved argument when a shortcut
// happens to repeat it, including in settings round trips and rollback snapshots.
// Preserve an explicit empty slice: Dexus uses nil to mean "leave unchanged".
func (s *Server) persistentModuleArgs(_ string, args []string) []string {
	return slices.Clone(args)
}

// applySessionCLIArgs forwards prefixed shortcut args to their apps for this
// process lifetime. Args that name no configured app are logged and dropped.
func applySessionCLIArgs(dexus *dexussrv.Server, args []string) {
	modules := dexus.ListModules()
	aliases := make([]string, 0, len(modules))
	for _, module := range modules {
		aliases = append(aliases, module.Name)
	}
	perModule, unmatched := parseModuleCLIArgs(args, aliases)
	for name, moduleArgs := range perModule {
		if err := dexus.SetSessionArgs(name, moduleArgs); err != nil {
			log.Printf("CLI args for app %s rejected: %v", name, err)
			continue
		}
		log.Printf("CLI args for app %s (this run only): %s", name, flagNames(moduleArgs))
	}
	if len(unmatched) > 0 {
		log.Printf("Ignoring CLI args that match no app alias: %s", flagNames(unmatched))
	}
}

// flagNames leaves the values out of the log: a flag may carry a password.
func flagNames(args []string) string {
	var names []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "--") {
			name, _, _ := strings.Cut(arg, "=")
			names = append(names, name)
		}
	}
	return strings.Join(names, " ")
}
