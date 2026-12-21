// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"errors"

	"github.com/quardexus/multidex/internal/inference"
)

// A quota retry is bound to the immutable logical call and the exact pending
// native session. It is not the ordinary fallback/reseed policy.
type quotaNativeRetry struct {
	ID          string            `json:"id"`
	Generation  uint64            `json:"generation"`
	Fingerprint nativeFingerprint `json:"fingerprint"`
	CWD         string            `json:"cwd"`
	InputSHA256 string            `json:"input_sha256"`
	Mode        string            `json:"mode"`
	Bootstrap   bool              `json:"bootstrap"`
	// BootstrapPacket distinguishes exact submitted messages from older
	// checkpoints whose Delta contained only the logical history.
	BootstrapPacket bool                `json:"bootstrap_packet,omitempty"`
	Delta           []inference.Message `json:"delta,omitempty"`
}

const quotaContinueNote = "[Multidex quota continuation] The provider previously stopped this pending response at its quota boundary before producing output or executing tools. Continue the already accepted input in this exact session. Do not repeat earlier user messages, tool calls or completed actions."

func (p *quotaNativeRetry) valid(binding *nativeBinding, turn Turn, fingerprint nativeFingerprint, cwd string, original []inference.Message) bool {
	return binding != nil && binding.State == nativeStatePending && binding.PendingTurnID == turn.ID && binding.NativeID == p.ID && binding.Generation == p.Generation && binding.Fingerprint == p.Fingerprint && binding.Fingerprint == fingerprint && binding.CWD == p.CWD && binding.CWD == cwd && p.InputSHA256 == messagesSHA256(original) && (p.Mode == "unsubmitted" || p.Mode == "continue" && p.ID != "")
}

func quotaRetryDelta(p *quotaNativeRetry, original []inference.Message) ([]inference.Message, error) {
	if p.Mode == "continue" {
		return []inference.Message{{Role: "user", Content: quotaContinueNote}}, nil
	}
	files := map[string]inference.Attachment{}
	for _, message := range original {
		for _, file := range message.Attachments {
			files[file.ID] = file
		}
	}
	delta := append([]inference.Message(nil), p.Delta...)
	for i := range delta {
		delta[i].Attachments = append([]inference.Attachment(nil), delta[i].Attachments...)
		for j, file := range delta[i].Attachments {
			current, ok := files[file.ID]
			if !ok {
				return nil, quotaResumeError("attachment evidence changed")
			}
			delta[i].Attachments[j] = current
		}
	}
	return delta, nil
}

// Called with the native slot held, after the adapter closed its steer handle.
// A typed classification alone is insufficient: its transport proof and this
// exact owned native outcome must agree, with no additional host-side error.
func (s *Service) retainQuotaNative(ctx context.Context, sessionID string, run *activeTurn, turn Turn, slot *nativeSlot, binding *nativeBinding, native *inference.NativeSessionRequest, original, bootstrapMessages []inference.Message, result inference.Result, err error, uncertain bool) (bool, error) {
	q := inference.CLIQuotaFromError(err)
	if q == nil || q.RetryMode == "" || uncertain || ctx.Err() != nil || result.Text != "" {
		run.quotaNative = nil
		return false, err
	}
	outcome := result.Native
	// Failed quota terminals naturally use nonzero exit codes. RetryMode is
	// the adapter's stronger proof of the expected natural exit, zero activity
	// and a confirmed terminal; ordinary native failures still require the
	// unchanged ExitedCleanly guard in completeNative.
	if outcome == nil || outcome.ID != binding.NativeID || q.RetryMode == "continue" && outcome.ID == "" {
		run.quotaNative = nil
		return false, err
	}
	bootstrap := native.Action == inference.NativeActionCreate || native.RetryBootstrap || outcome.Reseeded
	if q.RetryMode == "continue" {
		bootstrap = false
	}
	plan := &quotaNativeRetry{ID: outcome.ID, Generation: binding.Generation, Fingerprint: binding.Fingerprint, CWD: binding.CWD, InputSHA256: messagesSHA256(original), Mode: q.RetryMode, Bootstrap: bootstrap, Delta: native.Delta}
	if plan.Bootstrap {
		// This packet includes the host facts and plan actually submitted, not
		// merely the logical history used for the delivery cursor. Preferences
		// may change while waiting; an unsubmitted retry still reuses this input.
		plan.Delta = bootstrapMessages
		plan.BootstrapPacket = true
	}
	// Do not mark the native context suspect for this one proven boundary.
	// The turn checkpoint is written next, before exposing a runnable timer.
	binding.State, binding.PendingTurnID = nativeStatePending, turn.ID
	if saveErr := s.saveNativeSlot(sessionID, slot, binding); saveErr != nil {
		run.quotaNative = nil
		return false, errors.Join(err, &Error{Code: "storage", Detail: "record quota continuation: " + saveErr.Error()})
	}
	run.quotaNative = plan
	return true, err
}
