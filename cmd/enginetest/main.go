// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Command enginetest exercises the built-in Bonsai engine end to end without
// the full app: it hosts the engine window, downloads the selected weight
// build if needed, loads it and runs one generation, printing every stage
// (and the crash forensics) to stdout. Use it to diagnose machines where the
// built-in inference misbehaves:
//
//	enginetest [-dir <engine dist>] [-ctx 163840] [-variant q1|v25_pq2|v25_ptq1] [-prompt "..."]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/engineprofile"
	"github.com/quardexus/multidex/internal/enginewindow"
	"github.com/quardexus/multidex/internal/inference"
)

func main() {
	if engineURL, engineProfile, handled, err := engineprofile.ParseHostArgs(os.Args[1:]); handled {
		if err != nil {
			log.Fatalf("engine child arguments: %v", err)
		}
		enginewindow.Run(engineURL, "Multidex — engine test", engineProfile, false)
		return
	}

	log.SetFlags(log.Ltime)
	log.SetOutput(os.Stdout)

	dir := flag.String("dir", "", "engine dist directory (default: auto-discover)")
	ctxSize := flag.Int("ctx", 0, "context size (default 163840; lower on small GPUs)")
	variant := flag.String("variant", "q1", "weight build: q1 | v25_pq2 | v25_ptq1")
	prompt := flag.String("prompt", "Hello! Reply with one short sentence.", "test prompt")
	hidden := flag.Bool("hidden", false, "run the engine window hidden, exactly like the app does")
	connectOnly := flag.Bool("connect-only", false, "only verify the engine page connects; no model download/load")
	flag.Parse()
	if *hidden {
		log.Printf("mode: HIDDEN engine window (the app's production path)")
	} else {
		// The spawner hides the window by default; keep it visible for
		// diagnostics unless -hidden was requested.
		_ = os.Setenv("MULTIDEX_ENGINE_WINDOW", "visible")
	}
	if err := configureEngineTestWebView2Profile(); err != nil {
		log.Fatalf("engine WebView2 profile: %v", err)
	}
	log.Printf("engine WebView2 profile preflight: isolated child role ready")

	inference.EnableEngineWindowSpawner()
	if err := inference.InitBuiltinHost(*dir, *ctxSize); err != nil {
		log.Fatalf("engine init: %v", err)
	}
	host := inference.GetBuiltinHost()
	if host == nil {
		log.Fatalf("no engine dist found — pass -dir <path to the bonsai dist>")
	}
	if err := host.StartEngineWindow(); err != nil {
		log.Fatalf("start engine window: %v", err)
	}
	log.Printf("engine window spawned, waiting for the page…")
	if !waitFor(30*time.Second, host.PageConnected) {
		log.Fatalf("engine page never connected (WebView2 runtime missing or blocked?)")
	}
	log.Printf("page connected")
	if *connectOnly {
		log.Printf("VERDICT: engine window path works — page relay is up (no model touched)")
		return
	}

	// StartVariant falls back to the first build for an unknown id; check first
	// so a retired id (such as "q2") never downloads or loads another model.
	if _, ok := host.ResolveExplicitVariantID(*variant); !ok {
		log.Fatalf("variant %q not present in the engine manifest", *variant)
	}
	host.StartVariant(*variant)
	lastLine := ""
	for {
		st, ok := findVariant(host.Status(), *variant)
		if !ok {
			log.Fatalf("variant %q not present in the engine manifest", *variant)
		}
		line := fmt.Sprintf("%s: %-12s %3.0f%%  (%d / %d MB)",
			st.ID, st.State, st.Progress*100, st.LoadedBytes>>20, st.TotalBytes>>20)
		if line != lastLine {
			log.Print(line)
			lastLine = line
		}
		if st.State == "loaded" {
			break
		}
		if st.State == "error" {
			log.Fatalf("variant failed: %s", st.Error)
		}
		time.Sleep(2 * time.Second)
	}

	provider, err := inference.BuiltinChatProvider(*variant)
	if err != nil {
		log.Fatalf("provider: %v", err)
	}
	log.Printf("generating: %q", *prompt)
	start := time.Now()
	var firstToken time.Duration
	text, err := provider.Stream(context.Background(), "",
		[]inference.Message{{Role: "user", Content: *prompt}},
		func(delta string) {
			if firstToken == 0 {
				firstToken = time.Since(start)
			}
			fmt.Print(delta)
		})
	fmt.Println()
	if err != nil {
		log.Printf("GENERATION FAILED: %v", err)
		// Give the crash forensics goroutine time to pull the backend report.
		time.Sleep(6 * time.Second)
		os.Exit(1)
	}
	log.Printf("OK: %d chars, first token in %s, total %s",
		len(text), firstToken.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
}

func configureEngineTestWebView2Profile() error {
	const (
		engineMarker = "MULTIDEX_ENGINE_WEBVIEW2_USER_DATA_FOLDER"
		webView2UDF  = "WEBVIEW2_USER_DATA_FOLDER"
	)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return err
	}
	// enginetest has no controller WebView of its own. Preserve an explicit
	// WebView2 override as the engine cache; otherwise select the exact legacy
	// path webview_go would have used for this executable.
	engineProfile := strings.TrimSpace(os.Getenv(webView2UDF))
	if engineProfile == "" {
		configDir, configErr := os.UserConfigDir()
		if configErr != nil {
			return configErr
		}
		engineProfile = filepath.Join(configDir, filepath.Base(exe))
	}
	if !filepath.IsAbs(engineProfile) {
		engineProfile = filepath.Join(filepath.Dir(exe), engineProfile)
	}
	engineProfile = filepath.Clean(engineProfile)
	if !filepath.IsAbs(engineProfile) || strings.HasPrefix(engineProfile, `\\`) {
		return fmt.Errorf("engine WebView2 profile must be an absolute local path")
	}
	if err := os.Setenv(engineMarker, engineProfile); err != nil {
		return err
	}
	// The parent owns no WebView. Remove the ordinary override so the backend's
	// child-only environment rewrite is the sole place that selects this UDF.
	return os.Unsetenv(webView2UDF)
}

func findVariant(st inference.BuiltinStatus, id string) (inference.BuiltinVariantStatus, bool) {
	for _, v := range st.Variants {
		if v.ID == id {
			return v, true
		}
	}
	return inference.BuiltinVariantStatus{}, false
}

func waitFor(timeout time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}
