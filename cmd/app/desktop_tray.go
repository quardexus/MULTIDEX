// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// The native close callback only decides whether to keep the window in the
// background (hide to an available tray, otherwise minimize). It never cancels
// the runtime: schedules, agents, modules and the engine still belong to this
// installation while its desktop window is hidden.
type desktopTrayPolicy struct {
	ctx       context.Context
	enabled   func() bool
	cancel    context.CancelFunc
	terminate func()
	quitOnce  sync.Once
}

func (p *desktopTrayPolicy) shouldHideOnClose() bool {
	return p.ctx.Err() == nil && p.enabled != nil && p.enabled()
}

// Explicit shutdown bypasses the window-close preference. Both the tray menu
// and the frontend bridge use the same path as signals and a verified update.
func (p *desktopTrayPolicy) requestQuit() {
	p.quitOnce.Do(func() {
		p.cancel()
		p.terminate()
	})
}

func desktopTrayLabels(show, quit string) (string, string, bool) {
	show, quit = strings.TrimSpace(show), strings.TrimSpace(quit)
	for _, label := range []string{show, quit} {
		if label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > 128 || strings.ContainsFunc(label, unicode.IsControl) {
			return "", "", false
		}
	}
	return show, quit, true
}
