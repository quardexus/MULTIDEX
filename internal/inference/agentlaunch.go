// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"os/exec"

	"github.com/quardexus/agentkit"
)

// Chat, version detection and model discovery share the same Windows launcher.
type agentLaunch = agentkit.CommandLaunch

func newAgentLaunch(ctx context.Context, cmd *exec.Cmd, kind string) agentLaunch {
	return agentkit.NewCommandLaunch(ctx, cmd, agentkit.Kind(kind))
}
