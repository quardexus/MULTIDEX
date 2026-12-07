// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/http"
	"runtime/pprof"
	"strconv"
	"time"
)

const (
	defaultDebugProfileSeconds = 10
	maxDebugProfileSeconds     = 30
)

// handleDebugProfile answers "what is this process doing" for a host that is
// slow or busy while idle. Without it the only evidence was process counters.
// kind=cpu (default) samples for ?seconds=N; kind=goroutine and kind=heap
// return the runtime's current profile. The answer is in pprof format: stacks
// and counts, never the contents of memory.
func (s *Server) handleDebugProfile(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	kind := query.Get("kind")
	if kind == "" {
		kind = "cpu"
	}
	switch kind {
	case "cpu":
		seconds := defaultDebugProfileSeconds
		if raw := query.Get("seconds"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > maxDebugProfileSeconds {
				jsonErr(w, "seconds must be between 1 and "+strconv.Itoa(maxDebugProfileSeconds), http.StatusBadRequest)
				return
			}
			seconds = value
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="multidex-cpu.pprof"`)
		// The runtime allows one CPU profile at a time.
		if err := pprof.StartCPUProfile(w); err != nil {
			w.Header().Del("Content-Disposition")
			jsonErr(w, "a CPU profile is already running", http.StatusConflict)
			return
		}
		select {
		case <-time.After(time.Duration(seconds) * time.Second):
		case <-r.Context().Done():
		}
		pprof.StopCPUProfile()
	case "goroutine", "heap":
		profile := pprof.Lookup(kind)
		if profile == nil {
			jsonErr(w, "profile is unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="multidex-`+kind+`.pprof"`)
		_ = profile.WriteTo(w, 0)
	default:
		jsonErr(w, "kind must be cpu, goroutine or heap", http.StatusBadRequest)
	}
}
