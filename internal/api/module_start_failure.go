// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/consoletext"
)

// A call to a native app whose process ends while it starts cannot succeed by
// waiting: the caller learns why and that the request was never sent, instead
// of a "repeat" that it would follow forever.
const (
	// The agent's tool observation shows at most 1024 bytes of an error
	// message (agent.projectToolStep). The whole diagnosis fits in it, so the
	// newest output lines, where a crash usually prints its cause, are never
	// the part that is cut.
	moduleStartMessageBytes = 1024
	moduleStartOutputLines  = 20
	moduleStartLineBytes    = 240
	moduleStartErrorBytes   = 240
	// Text longer than this is cut before it is cleaned, which bounds the
	// work per line; nothing past it can reach the message anyway.
	moduleStartScanBytes = 16 << 10
	moduleStartHint      = "Fix the cause in the app, rebuild and install it, then call it again. Repeating this call unchanged will not help."
)

// moduleRuntimeReader is the part of the embedded Dexus engine that start
// diagnosis reads: module process records, their captured output and launch
// settings. *dexussrv.Server implements it.
type moduleRuntimeReader interface {
	ListModules() []dexussrv.ModuleInfo
	GetLogs(name string) []string
	GetModuleConfig(name string) (*dexussrv.ModuleConfig, error)
}

func (s *Server) moduleRuntimeView() moduleRuntimeReader {
	if s == nil {
		return nil
	}
	if s.moduleRuntime != nil {
		return s.moduleRuntime
	}
	if s.dexus != nil {
		return s.dexus
	}
	return nil
}

// moduleStartExit is the readiness outcome of a native app whose process has
// ended: Dexus no longer counts it as starting, running or stopping, and kept
// the error it ended with.
type moduleStartExit struct {
	app       string
	lastError string // as Dexus recorded it
}

func (e *moduleStartExit) Error() string {
	return fmt.Sprintf("module %s exits while starting: %s", e.app, e.cause(nil))
}

func (e *moduleStartExit) cause(masks []moduleOutputMask) string {
	text := strings.TrimSpace(plainModuleText(e.lastError, moduleStartErrorBytes, masks))
	if text = strings.TrimRight(text, ". "); text == "" {
		return "no exit error was recorded"
	}
	return text
}

// moduleStartExitRecord returns nil while the process is alive, however slowly
// it starts, and for a module whose record keeps no error.
func (s *Server) moduleStartExitRecord(app string) *moduleStartExit {
	runtime := s.moduleRuntimeView()
	if runtime == nil {
		return nil
	}
	for _, module := range runtime.ListModules() {
		if module.Name != app {
			continue
		}
		switch module.Status {
		case "starting", "running", "stopping":
			return nil
		}
		if strings.TrimSpace(module.LastError) == "" {
			return nil
		}
		return &moduleStartExit{app: app, lastError: module.LastError}
	}
	return nil
}

// moduleStartFailure answers a call whose native target exited while starting.
// The exit error is the host's own record. The app's output joins it only when
// the app is the agent's own work: another publisher's output may hold data
// that must never reach a model provider.
func (s *Server) moduleStartFailure(exit *moduleStartExit) *appbus.CallError {
	runtime := s.moduleRuntimeView()
	var config *dexussrv.ModuleConfig
	if runtime != nil {
		config, _ = runtime.GetModuleConfig(exit.app)
	}
	masks := s.moduleOutputMasks(exit.app, config)
	message := fmt.Sprintf("Module %q exits while starting: %s. The original API request was not dispatched.", exit.app, exit.cause(masks))
	switch {
	case !s.moduleSignedByInstance(exit.app):
		message += " Its output is not included: the app is not signed with this installation's author key."
	case config == nil:
		message += " Its output is not included: the host could not read the app's settings."
	case len(config.SecretEnvKeys) > 0:
		// Dexus never hands secret setting values back, so they cannot be
		// masked in the output; the output stays out instead.
		message += " Its output is not included: the app has secret settings that the host cannot mask in it."
	default:
		const intro = " Its last output lines:\n"
		lines := moduleOutputTail(runtime.GetLogs(exit.app), moduleStartMessageBytes-len(message)-len(intro), masks)
		if len(lines) == 0 {
			message += " It wrote no output before it exited."
		} else {
			message += intro + strings.Join(lines, "\n")
		}
	}
	return &appbus.CallError{Code: "start_failed", Message: message, Hint: moduleStartHint}
}

// moduleSignedByInstance reports whether app's installed package carries this
// installation's own author key, the one the agent builder signs with.
// Source modules and packages without a lineage are another publisher's.
func (s *Server) moduleSignedByInstance(app string) bool {
	if s.moduleLineages == nil {
		return false
	}
	lineage, ok := s.moduleLineages.entry(app)
	return ok && !lineage.Tombstoned && s.isInstanceAuthorKey(lineage.AuthorKey)
}

type moduleOutputMask struct{ value, label string }

// moduleOutputMasks lists what the host holds that a module's process can
// print: the module's environment (values inherited from the host process,
// launch-profile values, its storage directories and the credentials the host
// issues to it) and the host's administrator token. Each value is shown by its
// variable name. Values shorter than 8 bytes stay: replacing them would garble
// ordinary text without hiding anything.
func (s *Server) moduleOutputMasks(app string, config *dexussrv.ModuleConfig) []moduleOutputMask {
	labels := map[string]string{}
	add := func(label, value string) {
		if len(value) < 8 {
			return
		}
		// Go stack traces print Windows paths with forward slashes.
		for _, spelling := range []string{value, strings.ReplaceAll(value, `\`, "/")} {
			if current, exists := labels[spelling]; !exists || label < current {
				labels[spelling] = label
			}
		}
	}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" {
			add("$"+name, value)
		}
	}
	if config != nil {
		for name, value := range config.Env {
			add("$"+name, value)
		}
	}
	for name, value := range s.moduleStorageEnvironment(app) {
		add("$"+name, value)
	}
	add("$MULTIDEX_APP_TOKEN", s.AppToken(app))
	add("$MULTIDEX_BUS_TOKEN", s.currentBusToken(app))
	add("[redacted]", s.adminToken)
	masks := make([]moduleOutputMask, 0, len(labels))
	for value, label := range labels {
		masks = append(masks, moduleOutputMask{value: value, label: label})
	}
	// Longer values first: a path inside a longer one keeps the longer name.
	slices.SortFunc(masks, func(a, b moduleOutputMask) int {
		if len(a.value) != len(b.value) {
			return len(b.value) - len(a.value)
		}
		return strings.Compare(a.value, b.value)
	})
	return masks
}

func maskModuleText(text string, masks []moduleOutputMask) string {
	for _, mask := range masks {
		if strings.Contains(text, mask.value) {
			text = strings.ReplaceAll(text, mask.value, mask.label)
		}
	}
	return text
}

// moduleOutputTail returns the newest captured lines that fit in budget bytes,
// oldest first, at most moduleStartOutputLines of them. Blank lines are
// skipped. The newest line is kept even when the budget is smaller.
func moduleOutputTail(captured []string, budget int, masks []moduleOutputMask) []string {
	tail := make([]string, 0, moduleStartOutputLines)
	used := 0
	for i := len(captured) - 1; i >= 0 && len(tail) < moduleStartOutputLines; i-- {
		line := moduleOutputLine(captured[i], masks)
		if strings.TrimSpace(line) == "" {
			continue
		}
		cost := len(line)
		if len(tail) > 0 {
			cost++ // the newline that joins it
			if used+cost > budget {
				break
			}
		}
		used += cost
		tail = append(tail, line)
	}
	slices.Reverse(tail)
	return tail
}

// moduleOutputLine drops what Dexus adds to a captured line, its local time
// and stream mark ("15:04:05 [stderr] "), and cleans the rest.
func moduleOutputLine(captured string, masks []moduleOutputMask) string {
	line := captured
	if len(line) >= 9 && line[2] == ':' && line[5] == ':' && line[8] == ' ' &&
		strings.Trim(line[0:2]+line[3:5]+line[6:8], "0123456789") == "" {
		line = line[9:]
	}
	line = strings.TrimPrefix(line, "[stderr] ")
	return plainModuleText(line, moduleStartLineBytes, masks)
}

// plainModuleText makes process text fit for a message to a model: terminal
// sequences and control characters go, held values are masked before and
// after (so a control character cannot split one), and the result is cut to
// limit bytes on a character boundary.
func plainModuleText(raw string, limit int, masks []moduleOutputMask) string {
	text := maskModuleText(clipModuleText(raw, moduleStartScanBytes), masks)
	text = maskModuleText(consoletext.Line(text, moduleStartScanBytes*4), masks)
	return clipModuleText(strings.TrimRight(text, " "), limit)
}

func clipModuleText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + ellipsis
}
