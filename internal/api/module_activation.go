// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/quardexus/multidex/internal/qboxstore"
)

func validArchivedChannel(channel string) bool {
	return channel == "" || qboxstore.ValidChannel(channel)
}

// Omitting channel preserves the legacy stable-first lookup. An explicit
// channel is exact, including in downloads and source snapshots.
func archivedReleaseChannel(r *http.Request) (string, error) {
	values := r.URL.Query()["channel"]
	if len(values) > 1 || len(values) == 1 && !validArchivedChannel(values[0]) {
		return "", fmt.Errorf("invalid archive channel; expected stable, beta or nightly")
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return "", nil
}

func (s *Server) activeModulePackageDigest(name, version string) string {
	if version != "" && s.moduleLineages != nil {
		if receipt, ok := s.moduleLineages.entry(name); ok && !receipt.Tombstoned && receipt.Version == version {
			return receipt.PackageDigest
		}
	}
	return ""
}

// StartModule accepts an asynchronous launch. A successful enqueue is not
// proof that exec succeeded. Observe a bounded launch transition; slow starts
// remain pending and are subsequently reported by the ordinary status stream.
// No automatic rollback/retry is safe once package code may have executed.
func (s *Server) observeVersionActivationStart(ctx context.Context, out *installOutcome) {
	if !out.Restarted || out.RestartErr != nil || out.Result == nil {
		return
	}
	out.Restarted = false
	out.RestartPending = true
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, module := range s.dexus.ListModules() {
			if module.Name != out.Result.Manifest.Name {
				continue
			}
			switch module.Status {
			case "running":
				out.Restarted, out.RestartPending = true, false
				return
			case "starting":
				// The process launch has not been acknowledged yet.
			default:
				out.RestartPending = false
				if module.LastError != "" {
					out.RestartErr = fmt.Errorf("%s", module.LastError)
				} else {
					out.RestartErr = fmt.Errorf("module is %s after activation", module.Status)
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
