// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

const builtinEngineWebViewRequiredReason = "the built-in AI engine requires a native WebView runtime (Microsoft Edge WebView2 on Windows, WebKitGTK on Linux, or a graphical session on macOS)"

type fallbackTrayHandle interface {
	Close()
}

type noopFallbackTray struct{}

func (noopFallbackTray) Close() {}

type browserFallbackConfig struct {
	URL                    string
	NavigateURL            string
	WindowTitle            string
	Version                string
	UpdateHealthPath       string
	LocksDir               string
	Reason                 string
	HostCtx                context.Context
	HostCancel             context.CancelFunc
	ServerErrCh            <-chan error
	DesktopExit            *desktopShutdown
	MarkDirectLaunch       func() error
	SignalUpdateReady      func(ctx context.Context, healthPath, version string) error
	ArchiveMaintenanceDone chan struct{}
	MaintenanceReady       func()
	DisableBuiltinEngine   func(reason string)
	OpenBrowser            func(string) error
	StartActivation        func(locksDir string, restore func()) (*desktopActivation, error)
	StartTray              func(tooltip string, onOpen, onQuit func()) (fallbackTrayHandle, error)
}

// validateBrowserFallbackURL permits only the local HTTP loopback origin that
// this Multidex host serves. Refusing other schemes and hosts keeps OS URL
// openers (ShellExecuteW, open, xdg-open) from ever executing local files,
// network shares, or arbitrary protocol handlers.
func validateBrowserFallbackURL(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", errors.New("browser fallback URL contains control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("browser fallback URL is empty")
	}
	parsed, err := neturl.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid browser fallback URL: %w", err)
	}
	if parsed.Scheme != "http" || parsed.User != nil || parsed.Hostname() != "127.0.0.1" {
		return "", fmt.Errorf("refusing non-loopback browser fallback URL %q", trimmed)
	}
	portNum, err := strconv.Atoi(parsed.Port())
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("browser fallback URL has invalid port %q", parsed.Port())
	}
	return parsed.String(), nil
}

// runDesktopBrowserFallback runs the desktop host without a native WebView
// window: it opens the local UI in the system's default browser, keeps single-
// instance re-activation and self-update health handshakes working, attaches a
// lightweight system tray when supported, and shuts down cleanly on cancel,
// server error, or tray Quit.
func runDesktopBrowserFallback(cfg browserFallbackConfig) int {
	targetURL := cfg.NavigateURL
	if targetURL == "" {
		targetURL = cfg.URL
	}
	validatedURL, err := validateBrowserFallbackURL(targetURL)
	if err != nil {
		log.Printf("Desktop browser fallback refused invalid target URL: %v", err)
		cfg.HostCancel()
		code, _ := cfg.DesktopExit.complete(nil)
		if code == 0 {
			code = 1
		}
		return code
	}

	reason := strings.TrimSpace(cfg.Reason)
	if reason == "" {
		reason = "native WebView unavailable"
	}
	log.Printf("Desktop window: native WebView unavailable (%s); opening %s in default browser", reason, validatedURL)
	fmt.Fprintf(os.Stderr, "Multidex: native WebView unavailable (%s); open %s in your browser\n", reason, validatedURL)

	if cfg.DisableBuiltinEngine != nil {
		cfg.DisableBuiltinEngine(builtinEngineWebViewRequiredReason)
	}

	if cfg.UpdateHealthPath == "" && cfg.MarkDirectLaunch != nil {
		if err := cfg.MarkDirectLaunch(); err != nil {
			log.Printf("Portable migration adoption failed: %v", err)
			cfg.HostCancel()
			code, _ := cfg.DesktopExit.complete(nil)
			if code == 0 {
				code = 1
			}
			return code
		}
	}
	if cfg.SignalUpdateReady != nil {
		if err := cfg.SignalUpdateReady(cfg.HostCtx, cfg.UpdateHealthPath, cfg.Version); err != nil {
			log.Printf("Browser fallback update readiness failed: %v", err)
			cfg.HostCancel()
			code, _ := cfg.DesktopExit.complete(nil)
			if code == 0 {
				code = 1
			}
			return code
		}
	}
	if cfg.ArchiveMaintenanceDone != nil {
		close(cfg.ArchiveMaintenanceDone)
	}
	if cfg.MaintenanceReady != nil {
		cfg.MaintenanceReady()
	}

	var openMu sync.Mutex
	openBrowser := func(trigger string) {
		if cfg.OpenBrowser == nil {
			return
		}
		openMu.Lock()
		defer openMu.Unlock()
		if err := cfg.OpenBrowser(validatedURL); err != nil {
			log.Printf("Browser fallback (%s): could not open default browser (%v); open %s manually", trigger, err, validatedURL)
			return
		}
		log.Printf("Browser fallback (%s): opened %s in default browser", trigger, validatedURL)
	}

	var activation *desktopActivation
	if cfg.StartActivation != nil && cfg.LocksDir != "" {
		var actErr error
		activation, actErr = cfg.StartActivation(cfg.LocksDir, func() {
			if cfg.HostCtx.Err() == nil {
				go openBrowser("activation")
			}
		})
		if actErr != nil {
			log.Printf("Browser fallback restore channel unavailable: %v", actErr)
		}
	}

	var tray fallbackTrayHandle
	if cfg.StartTray != nil {
		tooltip := strings.TrimSpace(cfg.WindowTitle)
		if tooltip == "" {
			tooltip = "Multidex"
		}
		var trayErr error
		tray, trayErr = cfg.StartTray(
			tooltip,
			func() {
				if cfg.HostCtx.Err() == nil {
					openBrowser("tray")
				}
			},
			func() {
				cfg.HostCancel()
			},
		)
		if trayErr != nil {
			log.Printf("Browser fallback tray unavailable: %v", trayErr)
		}
	}

	if cfg.HostCtx.Err() == nil {
		openBrowser("startup")
	}

	select {
	case srvErr := <-cfg.ServerErrCh:
		if srvErr != nil {
			log.Printf("Server error: %v", srvErr)
		}
		cfg.HostCancel()
	case <-cfg.HostCtx.Done():
	}

	code, _ := cfg.DesktopExit.complete(func() {
		if activation != nil {
			activation.Close()
		}
		if tray != nil {
			tray.Close()
		}
		cfg.HostCancel()
		log.Println("Shutting down browser fallback runtime...")
	})
	return code
}
