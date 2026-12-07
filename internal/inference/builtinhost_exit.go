// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

// A clean process exit is still a failed model operation, but is not evidence
// of a GPU crash or an out-of-memory condition.
type engineProcessExitError struct {
	cause   error
	message string
}

func (e *engineProcessExitError) Error() string {
	if e.message != "" {
		return e.message
	}
	if e.cause != nil {
		return fmt.Sprintf("Built-in engine process exited (%v)", e.cause)
	}
	return "Built-in engine process exited"
}

func (e *engineProcessExitError) Unwrap() error { return e.cause }

// Called under loadMu, which also protects exit invalidation. A successful
// load response may already have left pending when its process exits; do not
// let that late response resurrect a model whose worker no longer exists.
func (h *BuiltinHost) engineLoadCommitError(epoch uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.engineEpoch.Load() == epoch && !h.restarting && h.connected && h.connectedEpoch == epoch && h.helloEpoch == epoch {
		return nil
	}
	if h.engineEpoch.Load() == epoch && strings.HasPrefix(h.startError, "Built-in engine process exited") {
		return &engineProcessExitError{message: h.startError}
	}
	return errors.New("Built-in engine page disconnected before model loading completed")
}

// Keep only the end of the child's diagnostics; native runtimes can be noisy.
// This belongs in the host log, not in user-visible failure details.
type engineDiagnosticTail struct {
	mu   sync.Mutex
	data []byte
}

const engineDiagnosticTailLimit = 16 << 10

func (b *engineDiagnosticTail) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if len(p) >= engineDiagnosticTailLimit {
		b.data = append(b.data[:0], p[len(p)-engineDiagnosticTailLimit:]...)
	} else {
		if extra := len(b.data) + len(p) - engineDiagnosticTailLimit; extra > 0 {
			copy(b.data, b.data[extra:])
			b.data = b.data[:len(b.data)-extra]
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}

func (b *engineDiagnosticTail) text() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.ToValidUTF8(string(b.data), "�")
}
