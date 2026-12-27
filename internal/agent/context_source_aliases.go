// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"sort"
)

// Aliases belong to one immutable worker packet. Canonical refs stay in the
// archived packet and checkpoint; models only need to copy the short handles.
type contextRefAlias struct {
	Handle string `json:"handle"`
	Ref    string `json:"ref"`
}

type contextBaseEnvelope struct {
	Schema  string            `json:"schema"`
	Summary string            `json:"summary"`
	Refs    []string          `json:"refs"`
	Aliases []contextRefAlias `json:"source_aliases,omitempty"`
}

func mapContextSummaryRefs(raw string, mapping map[string]string) (string, error) {
	var summary contextSummary
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return "", err
	}
	replace := func(refs []string) error {
		for index, ref := range refs {
			replacement, ok := mapping[ref]
			if !ok {
				return &Error{Code: "invalid_summary", Detail: "context source handle has no exact binding"}
			}
			refs[index] = replacement
		}
		return nil
	}
	for _, list := range [][]contextSummaryAssertion{summary.Constraints, summary.Facts, summary.Decisions, summary.Unfinished} {
		for index := range list {
			if err := replace(list[index].Refs); err != nil {
				return "", err
			}
		}
	}
	if err := replace(summary.Refs); err != nil {
		return "", err
	}
	sort.Strings(summary.Refs)
	rawSummary, err := json.Marshal(summary)
	if err == nil && len(rawSummary) > maxContextSummaryBytes {
		cited := map[string]bool{}
		for _, list := range [][]contextSummaryAssertion{summary.Constraints, summary.Facts, summary.Decisions, summary.Unfinished} {
			for index := range list {
				if len(list[index].Refs) == 1 {
					cited[list[index].Refs[0]] = true
				}
			}
		}
		for _, list := range [][]contextSummaryAssertion{summary.Constraints, summary.Facts, summary.Decisions, summary.Unfinished} {
			for index := range list {
				refs := list[index].Refs
				if len(refs) <= 1 {
					continue
				}
				kept := make([]string, 0, len(refs))
				for _, ref := range refs {
					if !cited[ref] {
						kept = append(kept, ref)
						cited[ref] = true
					}
				}
				if len(kept) == 0 {
					kept = refs[:1]
					cited[kept[0]] = true
				}
				list[index].Refs = kept
			}
		}
		rawSummary, err = json.Marshal(summary)
	}
	return string(rawSummary), err
}

func aliasContextWorker(worker WorkerRequest, allowed []string) (WorkerRequest, []contextRefAlias, error) {
	aliases := []contextRefAlias{}
	byRef := map[string]string{}
	for _, ref := range allowed {
		if _, exists := byRef[ref]; exists {
			continue
		}
		handle := fmt.Sprintf("s%03d", len(aliases)+1)
		byRef[ref] = handle
		aliases = append(aliases, contextRefAlias{Handle: handle, Ref: ref})
	}
	budget, err := summaryBudgetForAliases(aliases)
	if err != nil {
		return WorkerRequest{}, nil, err
	}
	materials := worker.Material
	worker.Material = make([]WorkerMaterial, 0, len(materials))
	worker.Constraints = append(append([]string(nil), worker.Constraints...),
		"In every output refs array copy only the exact short ref handles (s001, s002, ...). source_ref and source_aliases preserve host provenance; never copy their long canonical refs into the output. Handles apply only to this packet.", budget.instruction())
	for index := 0; index < len(materials); index++ {
		material := materials[index]
		var header struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal([]byte(material.Text), &header); err != nil {
			return WorkerRequest{}, nil, err
		}
		if header.Schema == "mdx-context-base-part/1" {
			base, consumed, err := contextBaseFromParts(materials[index:])
			if err != nil {
				return WorkerRequest{}, nil, err
			}
			raw, _ := json.Marshal(base)
			material.Text, header.Schema = string(raw), base.Schema
			index += consumed - 1
		}
		switch header.Schema {
		case "mdx-context-source/1":
			var source contextMaterialEnvelope
			if err := json.Unmarshal([]byte(material.Text), &source); err != nil {
				return WorkerRequest{}, nil, err
			}
			for index := range source.Items {
				item := &source.Items[index]
				handle, ok := byRef[item.Ref]
				if !ok {
					return WorkerRequest{}, nil, &Error{Code: "invalid", Detail: "context packet has an unbound source"}
				}
				item.CanonicalRef, item.Ref = item.Ref, handle
			}
			raw, _ := json.Marshal(source)
			material.Text = string(raw)
		case "mdx-context-base/1":
			var base contextBaseEnvelope
			if err := json.Unmarshal([]byte(material.Text), &base); err != nil {
				return WorkerRequest{}, nil, err
			}
			canonical, err := validateContextSummary(base.Summary, base.Refs)
			if err != nil {
				return WorkerRequest{}, nil, err
			}
			base.Summary, err = mapContextSummaryRefs(canonical, byRef)
			if err != nil {
				return WorkerRequest{}, nil, err
			}
			for index, ref := range base.Refs {
				handle, ok := byRef[ref]
				if !ok {
					return WorkerRequest{}, nil, &Error{Code: "invalid", Detail: "context base has an unbound source"}
				}
				base.Aliases = append(base.Aliases, contextRefAlias{Handle: handle, Ref: ref})
				base.Refs[index] = handle
			}
			sort.Strings(base.Refs)
			parts, err := contextBaseMaterials(base)
			if err != nil {
				return WorkerRequest{}, nil, err
			}
			worker.Material = append(worker.Material, parts...)
			if len(parts) > 1 {
				hasRule := false
				for _, rule := range worker.Constraints {
					if rule == contextBasePartsRule {
						hasRule = true
						break
					}
				}
				if !hasRule {
					worker.Constraints = append(worker.Constraints, contextBasePartsRule)
				}
			}
			continue
		}
		worker.Material = append(worker.Material, material)
	}
	validated, err := validateWorkerRequest(worker)
	return validated, aliases, err
}

func validateAliasedContextSummary(raw string, allowed []string, aliases []contextRefAlias) (string, error) {
	if len(aliases) == 0 {
		return validateContextSummary(raw, allowed)
	}
	owned := map[string]bool{}
	for _, ref := range allowed {
		owned[ref] = true
	}
	handles := make([]string, 0, len(aliases))
	byHandle, seenRefs := map[string]string{}, map[string]bool{}
	for index, alias := range aliases {
		if alias.Handle != fmt.Sprintf("s%03d", index+1) || !owned[alias.Ref] || seenRefs[alias.Ref] {
			return "", &Error{Code: "invalid_summary", Detail: "context source alias binding differs"}
		}
		byHandle[alias.Handle], seenRefs[alias.Ref] = alias.Ref, true
		handles = append(handles, alias.Handle)
	}
	canonical, err := validateContextSummary(raw, handles)
	if err != nil {
		return "", err
	}
	expanded, err := mapContextSummaryRefs(canonical, byHandle)
	if err != nil {
		return "", err
	}
	return validateContextSummary(expanded, allowed)
}

// withAddedCitations repeats what versions up to 0.8.14 did with a summary that
// left out an input, so that their saved checkpoints still prove themselves.
func withAddedCitations(raw string, required []string, allowed []string) string {
	if len(required) == 0 || inputSummaryCites(raw, required) {
		return raw
	}
	var summary contextSummary
	if json.Unmarshal([]byte(raw), &summary) != nil {
		return raw
	}
	cited := map[string]bool{}
	for _, ref := range summary.Refs {
		cited[ref] = true
	}
	lists := []*[]contextSummaryAssertion{&summary.Constraints, &summary.Facts, &summary.Decisions, &summary.Unfinished}
	for _, req := range required {
		if cited[req] {
			continue
		}
		attached := false
		for _, list := range lists {
			for i := range *list {
				if len((*list)[i].Refs) < 8 {
					(*list)[i].Refs = append((*list)[i].Refs, req)
					cited[req] = true
					attached = true
					break
				}
			}
			if attached {
				break
			}
		}
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return raw
	}
	validated, err := validateContextSummary(string(encoded), allowed)
	if err != nil {
		return raw
	}
	return validated
}
