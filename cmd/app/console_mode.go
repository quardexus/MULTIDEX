// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
)

const (
	defaultAuthServiceURL = "https://iam.quardexus.com"
	testAuthServiceURL    = "http://localhost"
	authServiceURLEnv     = "MULTIDEX_AUTH_URL"
)

type hostMode uint8

const (
	hostGUI hostMode = iota
	hostConsole
	hostServer
	hostDaemon
	hostDaemonChild
)

func (m hostMode) forwardCLIArgs() []string {
	switch m {
	case hostConsole:
		return []string{"--console"}
	case hostServer:
		return []string{"--server"}
	case hostDaemon:
		return []string{"--daemon"}
	case hostDaemonChild:
		return []string{"--daemon-child"}
	default:
		return nil
	}
}

type hostAuthOptions struct {
	BaseURL  string
	TestMode bool
	Explicit bool
}

func (o hostAuthOptions) forwardCLIArgs() []string {
	var args []string
	if o.TestMode {
		args = append(args, "--auth-test")
	}
	if o.Explicit && o.BaseURL != "" && !(o.TestMode && o.BaseURL == testAuthServiceURL) {
		args = append(args, "--auth-url="+o.BaseURL)
	}
	return args
}

// buildHostRestartArgs reconstructs the canonical CLI arguments that preserve
// host mode (--server/--console/--daemon-child), explicit IAM auth switches
// (--auth-test/--auth-url), and remaining module arguments (including any `--`
// delimiter and arguments containing spaces) across a self-update restart.
func buildHostRestartArgs(mode hostMode, authOpts hostAuthOptions, remaining []string) []string {
	modeArgs := mode.forwardCLIArgs()
	authArgs := authOpts.forwardCLIArgs()
	out := make([]string, 0, len(modeArgs)+len(authArgs)+len(remaining))
	out = append(out, modeArgs...)
	out = append(out, authArgs...)
	out = append(out, remaining...)
	return out
}

var (
	hostRestartArgsMu  sync.RWMutex
	hostRestartArgsSet bool
	hostRestartArgs    []string
)

func setHostRestartArgs(args []string) {
	hostRestartArgsMu.Lock()
	hostRestartArgs = append([]string(nil), args...)
	hostRestartArgsSet = true
	hostRestartArgsMu.Unlock()
}

func resetHostRestartArgsForTest() {
	hostRestartArgsMu.Lock()
	hostRestartArgs = nil
	hostRestartArgsSet = false
	hostRestartArgsMu.Unlock()
}

func currentHostRestartArgs() []string {
	hostRestartArgsMu.RLock()
	defer hostRestartArgsMu.RUnlock()
	if !hostRestartArgsSet {
		return append([]string(nil), os.Args[1:]...)
	}
	return append([]string(nil), hostRestartArgs...)
}

// extractHostMode consumes Multidex host switches before remaining arguments
// are routed to modules. Parsing stops at `--`, preserving the delimiter and
// everything after it for downstream consumers. One multidex-app binary owns
// GUI, TUI, foreground server, and detached daemon operation.
func extractHostMode(args []string) (hostMode, []string, error) {
	mode := hostGUI
	remaining := make([]string, 0, len(args))
	for i, argument := range args {
		if argument == "--" {
			remaining = append(remaining, args[i:]...)
			break
		}
		requested := hostGUI
		switch argument {
		case "--console", "--tui":
			requested = hostConsole
		case "--server":
			requested = hostServer
		case "--daemon", "-d":
			requested = hostDaemon
		case "--daemon-child":
			requested = hostDaemonChild
		default:
			remaining = append(remaining, argument)
			continue
		}
		if mode != hostGUI && mode != requested {
			return hostGUI, nil, fmt.Errorf("host modes cannot be combined: choose one of --console, --server, or --daemon/-d")
		}
		mode = requested
	}
	return mode, remaining, nil
}

// extractHostAuthOptions consumes IAM authentication host switches (--auth-test
// and --auth-url) before remaining arguments are forwarded to modules. Parsing
// stops at `--`, preserving the delimiter and trailing arguments verbatim.
// Precedence: --auth-url > --auth-test > MULTIDEX_AUTH_URL > production default.
func extractHostAuthOptions(args []string) (hostAuthOptions, []string, error) {
	opts := hostAuthOptions{BaseURL: defaultAuthServiceURL}
	remaining := make([]string, 0, len(args))
	var explicitURL string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			remaining = append(remaining, args[i:]...)
			break
		}
		switch {
		case arg == "--auth-test":
			opts.TestMode = true
		case arg == "--auth-url":
			if i+1 >= len(args) {
				return hostAuthOptions{}, nil, fmt.Errorf("--auth-url requires an http:// or https:// base URL")
			}
			i++
			explicitURL = args[i]
			opts.Explicit = true
		case strings.HasPrefix(arg, "--auth-url="):
			explicitURL = strings.TrimPrefix(arg, "--auth-url=")
			opts.Explicit = true
		default:
			remaining = append(remaining, arg)
		}
	}
	switch {
	case opts.Explicit:
		normalized, err := normalizeAuthServiceURL(explicitURL)
		if err != nil {
			return hostAuthOptions{}, nil, fmt.Errorf("invalid --auth-url: %w", err)
		}
		opts.BaseURL = normalized
	case opts.TestMode:
		opts.BaseURL = testAuthServiceURL
		opts.Explicit = true
	default:
		if envURL := strings.TrimSpace(os.Getenv(authServiceURLEnv)); envURL != "" {
			normalized, err := normalizeAuthServiceURL(envURL)
			if err != nil {
				return hostAuthOptions{}, nil, fmt.Errorf("invalid %s: %w", authServiceURLEnv, err)
			}
			opts.BaseURL = normalized
		}
	}
	return opts, remaining, nil
}

func normalizeAuthServiceURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("URL is required")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("URL must not contain control characters")
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("URL must use http or https")
	}
	if parsed.Hostname() == "" {
		return "", fmt.Errorf("URL host is required")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("URL must not include credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("URL must not include query or fragment")
	}
	parsed.Scheme = scheme
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

func terminalHostMode(mode hostMode) bool {
	return mode == hostConsole || mode == hostServer || mode == hostDaemon
}
