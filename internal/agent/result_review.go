// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

// The setting belongs to the host, never to a pinned flow or provider route.
// It is reread at each dispatch so API agents and native CLI continuations see
// the same policy. Native delivery uses the existing mutable host suffix.
type ResultReviewPreference interface{ ResultReviewEnabled() (bool, error) }

const currentResultReviewRules = `
Current result-review policy supersedes all earlier automatic verification instructions, including rules requiring verification after targeted edits or forbidding it after creation. It applies equally to new modules, copies/forks and edits to existing modules. Always finish the requested implementation, required compilation, package validation, required tests and installation; inspect build/install receipts and resolve errors or uncertain outcomes. Honor an explicit user request to verify regardless of this setting. Distinguish built, installed and runtime-verified results; never claim checks you did not perform.
`
const resultReviewDisabledRules = `
Automatic result review is OFF. After successful creation or editing and the required build/install receipts, report the result. Do not independently open or launch the app, inspect UI/debug state, take snapshots, exercise capabilities or start extra result-checking iterations just to review the finished work. Perform such review only when the user explicitly requests it. This setting does not prevent required implementation steps, mandatory tests or correcting reported errors.
`
const resultReviewEnabledRules = `
Automatic result review is ON. After creation or editing, compare the installed result with the user's requested requirements and acceptance criteria. Verify the requested behavior and directly affected existing behavior through suitable UI or declared capabilities. If evidence reveals an unmet requirement or regression, make the necessary scoped correction, rebuild/install as needed and check the affected result again. Continue only while needed to satisfy the request; stop when the criteria are met or a concrete blocker requires the user's input. Do not invent extra features or repeat checks for their own sake. Respect explicit user constraints and report any unavailable verification honestly.
`

func resultReviewSystemRules(enabled bool) string {
	if enabled {
		return currentResultReviewRules + resultReviewEnabledRules
	}
	return currentResultReviewRules + resultReviewDisabledRules
}
func (s *Service) resultReviewPolicy() (string, error) {
	enabled := false
	if s.deps.ResultReviewPreference != nil {
		var err error
		enabled, err = s.deps.ResultReviewPreference.ResultReviewEnabled()
		if err != nil {
			return "", &Error{Code: "storage", Detail: "read result-review preference: " + err.Error()}
		}
	}
	return resultReviewSystemRules(enabled), nil
}
