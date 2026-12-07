// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"strings"

	"github.com/quardexus/multidex/internal/appcontract"
)

// Local module capability access is decided by ordinary grants/consents.
// Instance ownership and access remain the target module's responsibility.
// Remote exports retain their independent restriction on destructive calls.
func destructivePolicyBlocked(principal string, tool appcontract.Tool) bool {
	return tool.SideEffects == "destructive" && strings.HasPrefix(principal, "peer:")
}

// DestructivePolicyBlocked reports only the unconditional host policy. False
// does not grant a capability: ordinary authorization and target ACLs still
// apply. Permission views use the same decision as runtime admission.
func (b *Bus) DestructivePolicyBlocked(principal string, tool appcontract.Tool) bool {
	return destructivePolicyBlocked(principal, tool)
}
