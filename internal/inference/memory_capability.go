// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"fmt"
	"strings"
)

// ValidateMemoryProvider checks the actual resolved adapter without sending
// memory data or starting a completion. A route prefix alone does not prove
// support for isolated, strictly structured memory work.
func (r *Registry) ValidateMemoryProvider(ctx context.Context, providerID, model string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	provider, err := r.Resolve(ctx, providerID, model)
	if err != nil {
		return err
	}
	if strings.HasPrefix(providerID, "cli:") {
		cli, ok := provider.(*cliProvider)
		if !ok || providerID != "cli:"+cli.kind || (cli.kind != "claude" && cli.kind != "codex" && cli.kind != "agy") {
			return fmt.Errorf("Smart Memory requires an isolated structured CLI adapter for %q", providerID)
		}
		return nil
	}
	if strings.HasPrefix(providerID, "builtin:") {
		if _, ok := provider.(*hostedChatProvider); !ok {
			return fmt.Errorf("Smart Memory requires the running hosted engine for %q", providerID)
		}
	}
	structured, ok := provider.(structuredCompletionChatProvider)
	if !ok {
		return fmt.Errorf("Smart Memory provider %q does not support structured output", providerID)
	}
	output, err := StructuredOutputForContract(StructuredOutputMemorySelection)
	if err != nil {
		return err
	}
	if err := structured.ValidateStructuredOutput(ctx, *output); err != nil {
		return fmt.Errorf("Smart Memory provider %q: %w", providerID, err)
	}
	return nil
}
