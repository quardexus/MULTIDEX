// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"time"
)

// NativeSteerer belongs to exactly one active native invocation. It never
// interrupts or starts another process. The host sends only new user messages;
// it must retain a durable claim before calling Steer and commit its receipt
// before returning from the callback that clears this handle.
type NativeSteerer interface {
	Steer(context.Context, []Message) error
}

// NativeSteeringTimeout lets a transport wait for its actual admission receipt.
// Zero inherits the active call's context: Claude acknowledges queued stream
// input only when it starts processing it, possibly after a long model reply.
// Transports without this policy retain the host's bounded RPC timeout.
type NativeSteeringTimeout interface {
	SteerTimeout() time.Duration
}

var (
	// ErrNativeSteerUnavailable proves this input was not admitted. It can
	// remain queued for a later turn.
	ErrNativeSteerUnavailable = errors.New("native steering is unavailable for this active turn")
	// ErrNativeSteerUncertain means delivery may have occurred. Retrying the
	// same input automatically could duplicate a real user message.
	ErrNativeSteerUncertain = errors.New("native steering delivery could not be confirmed")
)
