// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	contextSummaryBudgetReserve = 256
	contextSummaryBudgetTarget  = 8 << 10
	contextSummaryBudgetMin     = 512
	// Existing schema: 16/32/16/16 assertions, at most eight refs each. The
	// host-derived top-level index adds one occurrence per cited source.
	contextSummaryAssertionRefOccurrences = (16 + 32 + 16 + 16) * 8
)

type contextSummaryBudget struct {
	JSONBytes      int
	RefOccurrences int
	RefExpansion   int
	RefCosts       string
}

// The model emits short handles, but the retained summary contains their full
// canonical refs. Budget their JSON-encoded expansion before worker admission.
// This is planning guidance only: the unchanged canonical summary validator is
// authoritative, including for old checkpoints restored after a restart.
func summaryBudgetForAliases(aliases []contextRefAlias) (contextSummaryBudget, error) {
	maxOccurrences := contextSummaryAssertionRefOccurrences + len(aliases)
	budget := contextSummaryBudget{
		JSONBytes:      maxContextSummaryBytes - contextSummaryBudgetReserve,
		RefOccurrences: maxOccurrences,
	}
	var costs strings.Builder
	completeCosts := true
	for _, alias := range aliases {
		ref, _ := json.Marshal(alias.Ref)
		handle, _ := json.Marshal(alias.Handle)
		expansion := max(0, len(ref)-len(handle))
		budget.RefExpansion = max(budget.RefExpansion, expansion)
		entry := fmt.Sprintf("%s=%d;", alias.Handle, expansion)
		if completeCosts && costs.Len()+len(entry) <= 400 {
			costs.WriteString(entry)
		} else {
			completeCosts = false
		}
	}
	if completeCosts {
		budget.RefCosts = costs.String()
	}
	if budget.RefExpansion == 0 {
		return budget, nil
	}
	// Leave room to cite every supplied source once in an assertion and once in
	// the host-derived index. The host never removes required citations or
	// source facts to meet a budget.
	minimumOccurrences := 2 * max(len(aliases), 1)
	available := maxContextSummaryBytes - contextSummaryBudgetReserve
	budget.JSONBytes = min(contextSummaryBudgetTarget, available-minimumOccurrences*budget.RefExpansion)
	if budget.JSONBytes < contextSummaryBudgetMin {
		// Maximum cost times occurrence count is a sufficient shortcut, not a
		// lower bound. Mixed long/short refs may still fit the weighted budget.
		// Never reject preparation or drop citations because this shortcut fails.
		budget.JSONBytes, budget.RefOccurrences = 0, 0
		return budget, nil
	}
	budget.RefOccurrences = min(maxOccurrences, (available-budget.JSONBytes)/budget.RefExpansion)
	return budget, nil
}

func (budget contextSummaryBudget) instruction() string {
	text := fmt.Sprintf("Packet output budget: B+sum(n_h*d_h)<=%d bytes. B is UTF-8 bytes of the compact short-handle JSON, with <, >, &, U+2028/U+2029 JSON-escaped. n_h counts EVERY occurrence of handle h in ALL assertion refs PLUS the top-level union. d_h=max(0,JSON-string bytes of its canonical ref minus JSON-string bytes of h); use the supplied source_ref/source_aliases for exact bindings. This reserves %d bytes below the unchanged %d-byte final limit. Condense related source-backed assertions while preserving identities, constraints, decisions, unfinished work, required citations and the sorted ref union. Never truncate JSON or invent facts.", maxContextSummaryBytes-contextSummaryBudgetReserve, contextSummaryBudgetReserve, maxContextSummaryBytes)
	if budget.JSONBytes > 0 {
		text += fmt.Sprintf(" Sufficient shortcut only: B<=%d and total refs occurrences<=%d; otherwise use the weighted budget.", budget.JSONBytes, budget.RefOccurrences)
	}
	if budget.RefCosts != "" {
		withCosts := text + " d_h bytes: " + budget.RefCosts
		if len(withCosts) <= 1024 {
			return withCosts
		}
	}
	// A large alias catalogue must not create an oversized policy or a new
	// admission failure. Exact mappings are already present in bounded material.
	return text
}
