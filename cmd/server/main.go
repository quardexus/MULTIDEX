// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Command server runs Multidex headless (no webview): it loads config, runs
// migrations and serves the HTTP API plus the embedded webapp.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/quardexus/multidex/internal/api"
	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/consoleui"
	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/web"
)

func main() {
	consoleMode := flag.Bool("console", false, "run the interactive pseudographic module console")
	tuiMode := flag.Bool("tui", false, "alias for --console")
	flag.Parse()
	interactive := *consoleMode || *tuiMode
	if interactive {
		consoleui.EnableModuleEnvironment()
	}
	installationDirectory, err := os.Getwd()
	if err != nil {
		log.Fatalf("Failed to resolve installation directory: %v", err)
	}
	if exe, executableErr := os.Executable(); executableErr == nil {
		installationDirectory = filepath.Dir(exe)
	}
	if err := os.Chdir(installationDirectory); err != nil {
		log.Fatalf("Failed to enter installation directory: %v", err)
	}
	layout, err := portableruntime.Resolve(installationDirectory)
	if err != nil {
		log.Fatalf("Failed to resolve portable storage: %v", err)
	}
	if err := portableruntime.Prepare(layout); err != nil {
		log.Fatalf("Failed to prepare portable storage: %v", err)
	}
	if err := portableruntime.HardenPrivateState(layout); err != nil {
		log.Fatalf("Failed to protect portable private state: %v", err)
	}
	legacySecurityRoot, err := securematerial.LegacyDefaultDir()
	if err != nil {
		log.Fatalf("Failed to locate previous protected storage: %v", err)
	}
	if err := securematerial.ImportLegacyStore(legacySecurityRoot, layout.Security, installationDirectory, false); err != nil {
		log.Fatalf("Failed to import previous protected storage: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		// Load returns clean defaults with the correct protected persistence path
		// even when the stored payload is malformed. Replacing that value with a
		// bare Default would make the next Save create multidex.json by the exe.
		log.Printf("Warning: could not fully load config (%v), using protected defaults", err)
		if cfg == nil {
			log.Fatalf("Failed to establish protected configuration storage")
		}
	}

	webFS, err := web.FS()
	if err != nil {
		log.Fatalf("Failed to load embedded webapp: %v", err)
	}

	srv, err := api.NewServer(cfg, webFS)
	if err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}

	host := "0.0.0.0"
	if cfg.OnlyLocalhost {
		host = "127.0.0.1"
	}
	addr := fmt.Sprintf("%s:%d", host, cfg.Port)
	log.Printf("Multidex listening on http://%s", addr)

	go func() {
		if err := srv.ListenAndServe(addr); err != nil {
			log.Printf("HTTP server stopped: %v", err)
			os.Exit(1)
		}
	}()
	// The headless server has no update hand-off: once it serves, it moves
	// the secrets to the new files.
	go func() { _ = srv.MigrateSecretStorage() }()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// Startup only checked the private roots. Existing private files are
	// checked once per policy version, in the background now that the server
	// listens; files created later inherit the boundary of their root.
	repairCtx, stopRepair := context.WithCancel(ctx)
	repairDone := make(chan struct{})
	go func() {
		defer close(repairDone)
		logPrivateStateRepair(portableruntime.RepairPrivateState(repairCtx, layout))
	}()
	if interactive {
		if err := consoleui.Run(srv.DexusEngine(), consoleui.Options{
			Title: "Multidex", Version: cfg.Version, AltScreen: true, Context: ctx,
		}); err != nil && ctx.Err() == nil {
			log.Printf("Console UI error: %v", err)
		}
	} else {
		<-ctx.Done()
	}

	log.Println("Shutting down...")
	stopRepair()
	<-repairDone
	srv.Shutdown()
}

func logPrivateStateRepair(result portableruntime.PrivateRepairResult, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Private data permission check stopped: %v", err)
	}
	switch {
	case result.Complete:
		log.Printf("Private data permissions checked: %d entries, %d repaired, %d could not be checked", result.Visited, result.Repaired, result.Failed)
	case result.Exhausted:
		log.Printf("Private data permission check paused after %d entries; the next start continues", result.Visited)
	}
	if result.FirstFailure != "" {
		log.Printf("First private data permission failure: %s", result.FirstFailure)
	}
}
