// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
)

const (
	debugProcessTargetHeader   = "X-Multidex-Debug-Process-Target"
	debugProcessIdentityHeader = "X-Multidex-Debug-Process-Identity"
)

// The managed-install identity survives application restarts. A separate
// ephemeral process identity lets an owned observer reject the replacement
// listener before a request reaches any mutating route, even if the install,
// port, executable or PID is reused. This is target selection, not access
// authentication; callers that omit the header retain the manual debug API.
var currentDebugProcessIdentity = newDebugProcessIdentity()

func newDebugProcessIdentity() string {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic("cannot initialize debug process identity")
	}
	return hex.EncodeToString(nonce[:])
}

func guardDebugProcessTarget(next http.Handler) http.Handler {
	return debugProcessTargetGuard(next, currentDebugProcessIdentity)
}

// The explicit identity argument keeps deterministic listener-replacement
// fixtures separate from the immutable process identity used in production.
func debugProcessTargetGuard(next http.Handler, identity string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(debugProcessTargetHeader)
		if target == "" {
			next.ServeHTTP(w, r)
			return
		}
		if len(identity) != 64 || len(target) != len(identity) || subtle.ConstantTimeCompare([]byte(target), []byte(identity)) != 1 {
			jsonErr(w, "debug target does not match this Multidex process", http.StatusConflict)
			return
		}
		w.Header().Set(debugProcessIdentityHeader, identity)
		next.ServeHTTP(w, r)
	})
}
