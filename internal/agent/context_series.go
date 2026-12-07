// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import "github.com/quardexus/multidex/internal/inference"

// Each maintenance job still uses the existing bounded, durable optimizer.
// Several packets may be needed for one pending model response. A series can
// continue only after real reduction and is capped independently of history
// length. Capacity expiry and the final reserve check are never bypassed.
const automaticContextSeriesLimit = 8

func automaticContextSeriesLength(steps []ToolStep) int {
	count := 0
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if !step.HostOrigin || step.Request == nil || step.Request.Name != "context.optimize" {
			break
		}
		count++
	}
	return count
}

func automaticContextSeriesContinues(conv *conversation, run *activeTurn, before *ContextAssembly, messages []inference.Message, after WorkingContext) bool {
	checkpoint := after.Assembly.Checkpoint
	if checkpoint == nil || !checkpoint.Durable || checkpoint.ID == "" || contextCheckpointID(before) == checkpoint.ID ||
		nativeTranscriptBytes("", after.Messages) >= nativeTranscriptBytes("", messages) {
		return false
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || run.cause != "" || conv.live.Stopping || conv.storageError != "" || len(conv.turns) == 0 {
		return false
	}
	current := conv.turns[len(conv.turns)-1]
	if current.ID != run.id || current.Revision > conv.durable || checkpoint.ParentTurnID != run.id {
		return false
	}
	count := automaticContextSeriesLength(current.Steps)
	if count == 0 || count >= automaticContextSeriesLimit {
		return false
	}
	last := current.Steps[len(current.Steps)-1]
	return last.State == "completed" && last.Receipt != nil && last.Receipt.OK && last.Receipt.Error == nil &&
		last.Intent != nil && last.Intent.App == "" && last.Intent.Capability == "context.optimize" &&
		last.Intent.CallID == "local:"+current.ID+":"+last.ID && last.Receipt.CallID == last.Intent.CallID
}
