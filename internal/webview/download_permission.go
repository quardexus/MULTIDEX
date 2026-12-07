// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

import (
	"runtime"
	"strconv"
	"sync"
	"time"
)

const downloadPermissionTTL = 5 * time.Second

type downloadAllowance struct {
	id      string
	origin  string
	expires time.Time
	timer   *time.Timer
}

type downloadAllowanceStore struct {
	mu      sync.Mutex
	next    uint64
	windows map[uintptr]*downloadAllowance
}

var nativeDownloadAllowances downloadAllowanceStore

// ArmDownloadPermission is called by the trusted shell's native binding after
// the host validates the installed module origin. It authorizes one permission
// request, not a file count. COM callbacks and JS receipts are asynchronous, so
// success leaves only this short allowance; a failed click can revoke its ID.
func ArmDownloadPermission(view WebView, origin string, requestedAtMillis int64) string {
	if runtime.GOOS != "windows" || view == nil {
		return ""
	}
	return nativeDownloadAllowances.arm(uintptr(view.Window()), origin, time.UnixMilli(requestedAtMillis).Add(downloadPermissionTTL))
}

func RevokeDownloadPermission(view WebView, id string) {
	if view != nil {
		nativeDownloadAllowances.revoke(uintptr(view.Window()), id)
	}
}

func (s *downloadAllowanceStore) arm(window uintptr, origin string, expires time.Time) string {
	if window == 0 || origin == "" {
		return ""
	}
	now := time.Now()
	if !now.Before(expires) {
		return ""
	}
	if latest := now.Add(downloadPermissionTTL); expires.After(latest) {
		expires = latest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.windows == nil {
		s.windows = make(map[uintptr]*downloadAllowance)
	}
	if old := s.windows[window]; old != nil {
		old.timer.Stop()
	}
	s.next++
	a := &downloadAllowance{id: strconv.FormatUint(s.next, 10), origin: origin, expires: expires}
	a.timer = time.AfterFunc(time.Until(expires), func() { s.revoke(window, a.id) })
	s.windows[window] = a
	return a.id
}

func (s *downloadAllowanceStore) revoke(window uintptr, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.windows[window]; a != nil && (id == "" || a.id == id) {
		a.timer.Stop()
		delete(s.windows, window)
	}
}

func (s *downloadAllowanceStore) consume(window uintptr, origin string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.windows[window]
	if a == nil || a.origin != origin {
		return false
	}
	a.timer.Stop()
	delete(s.windows, window)
	return time.Now().Before(a.expires)
}
