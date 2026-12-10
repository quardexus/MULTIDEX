// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

// Native sessions keep a fixed root: the Smart Memory announcement arrives as
// host facts (memoryCapabilityText), and this notice withdraws it.
const nativeMemoryDisabledFacts = "\n- Smart Memory is now disabled in the user's settings. The memory topic and memory tools announced earlier no longer apply: every memory call returns disabled."

// Only these exact pre-0.7.61 memory inserts may be removed from a saved root
// fingerprint. Matching arbitrary prefixes, suffixes or similar instructions
// would incorrectly permit a genuine root, model, policy or basis change.
const nativeLegacyMemoryRules = ordinaryMemorySystem + "\nHost Smart Memory state for this turn:\n- Smart Memory is enabled."
const nativeLegacyMemoryAutosearchOff = "\n- Automatic saved-memory lookup (autosearch) is disabled. Do not look up memory on your own; use recall tools only when the user explicitly requests a memory lookup. Background recording remains enabled."

func nativeMemoryLegacyRoot(stable string, memoryOffset int, have, want nativeFingerprint) (string, bool) {
	if memoryOffset < 0 || memoryOffset > len(stable) || have.SystemSHA256 == want.SystemSHA256 {
		return "", false
	}
	other := have
	other.SystemSHA256 = want.SystemSHA256
	if other != want {
		return "", false
	}
	for _, rules := range []string{nativeLegacyMemoryRules, nativeLegacyMemoryRules + nativeLegacyMemoryAutosearchOff} {
		candidate := stable[:memoryOffset] + rules + stable[memoryOffset:]
		if sha256Hex([]byte(candidate)) == have.SystemSHA256 {
			return candidate, true
		}
	}
	return "", false
}
