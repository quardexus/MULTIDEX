// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
)

// prepareAppCallTarget is the bus's admitted-call lifecycle boundary. Discovery,
// planning and permission checks do not call it. It never sends application
// data: the bus owns the one real dispatch after readiness and revalidation.
func (s *Server) prepareAppCallTarget(ctx context.Context, target string, capability appbus.CapabilityView, revalidate func() *appbus.CallError) *appbus.CallError {
	if capability.Kind != "tool" || s.appRegistry.IsVirtual(target) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return modulePreparationError(target, err, "cancelled")
	}
	denied, err := s.ensureModuleRunningValidatedContext(ctx, target, revalidate)
	if denied != nil {
		return denied
	}
	if err != nil {
		return modulePreparationError(target, err, "start_failed")
	}
	if capability.Tool.Transport == "frame" {
		s.refreshScheduledFrame(target)
		reload := time.AfterFunc(frameReloadAfter, func() { s.requestFrameReload(target) })
		defer reload.Stop()
	}
	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.waitModuleTargetReady(readyCtx, target, capability.Tool.Name, moduleReadinessOptions{done: s.pollDone, closedMessage: "server closed"}); err != nil {
		var exit *moduleStartExit
		if errors.As(err, &exit) {
			return s.moduleStartFailure(exit)
		}
		return modulePreparationError(target, err, "start_not_ready")
	}
	return nil
}

// A frame that is not ready this long after a call started waiting will not
// become ready by itself: its document failed, its credential lapsed while it
// was hidden, or its app never registered the tool. It cannot see the calls
// the host refuses meanwhile, so the shell is asked to replace the module's
// frame. Without this, Agent Manager stayed unready for six hours
// after a host restart, until someone opened it by hand.
const (
	frameReloadAfter    = 10 * time.Second
	frameReloadInterval = 2 * time.Minute
)

// requestFrameReload asks every shell window to replace one module's frame, at
// most once per frameReloadInterval. A window replaces a background frame, and
// a frame whose session is retired even when it is an open tab: a frozen frame
// whose module another window took, or one whose renewal was refused. A live
// open tab only gets a wake.
func (s *Server) requestFrameReload(app string) {
	if s.bus == nil {
		return
	}
	now := time.Now()
	s.frameReloadMu.Lock()
	if last, ok := s.frameReloadAt[app]; ok && now.Sub(last) < frameReloadInterval {
		s.frameReloadMu.Unlock()
		return
	}
	if s.frameReloadAt == nil {
		s.frameReloadAt = map[string]time.Time{}
	}
	s.frameReloadAt[app] = now
	s.frameReloadMu.Unlock()
	log.Printf("Module %q has a call waiting but its frame is not ready; asking the shell to reload it", app)
	s.bus.Publish("module_frame_reload", map[string]interface{}{"name": app})
}

func modulePreparationError(target string, err error, fallback string) *appbus.CallError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &appbus.CallError{
			Code: "repeat", Retryable: true,
			Message: fmt.Sprintf("Module %q could not become ready before the startup deadline. The original API request was not dispatched: %v", target, err),
			Hint:    "Wait for the module to finish starting, then repeat the same API call with the same deduplication key. This attempt has not executed the API operation.",
		}
	}
	if errors.Is(err, context.Canceled) {
		return &appbus.CallError{Code: "cancelled", Message: err.Error()}
	}
	return &appbus.CallError{Code: fallback, Message: err.Error(), Retryable: fallback == "start_not_ready"}
}

type moduleReadinessOptions struct {
	done           <-chan struct{}
	closedMessage  string
	missingMessage string
	pollInterval   time.Duration
	reachable      func(context.Context, string) error
}

// Registry running status precedes a native listener binding its port. Frame
// readiness is per handler, not merely an open iframe. The shared wait performs
// only TCP connection probes; it cannot replay a tool write or focus a tab.
// A native process that has already ended ends the wait with a
// *moduleStartExit; a live one, however slow, is waited for.
func (s *Server) waitModuleTargetReady(ctx context.Context, app, tool string, options moduleReadinessOptions) error {
	interval := options.pollInterval
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	reachable := options.reachable
	if reachable == nil {
		reachable = s.nativePortReachable
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastProbe error
	for {
		select {
		case <-options.done:
			return fmt.Errorf("%s", options.closedMessage)
		default:
		}
		if err := ctx.Err(); err != nil {
			return readinessTimeout(err, lastProbe)
		}
		view, exists := s.appRegistry.Capability(app, tool)
		if !exists {
			message := options.missingMessage
			if message == "" {
				message = "module capability is no longer registered"
			}
			return fmt.Errorf("%s", message)
		}
		native := view.Tool.Transport == "http" && !s.appRegistry.IsVirtual(app)
		if view.Available {
			if !native {
				return nil
			}
			if lastProbe = reachable(ctx, app); lastProbe == nil {
				return nil
			}
		} else if native {
			if exit := s.moduleStartExitRecord(app); exit != nil {
				return exit
			}
		}
		select {
		case <-ctx.Done():
			return readinessTimeout(ctx.Err(), lastProbe)
		case <-options.done:
			return fmt.Errorf("%s", options.closedMessage)
		case <-ticker.C:
		}
	}
}

func readinessTimeout(err, lastProbe error) error {
	if lastProbe == nil {
		return err
	}
	return fmt.Errorf("%w (native port not accepting connections: %v)", err, lastProbe)
}

// nativePortReachable does not send an HTTP health check or tool request.
func (s *Server) nativePortReachable(ctx context.Context, app string) error {
	runtime := s.moduleRuntimeView()
	if runtime == nil {
		return nil
	}
	for _, module := range runtime.ListModules() {
		if module.Name != app {
			continue
		}
		if module.Status != "running" || module.Port <= 0 {
			return fmt.Errorf("module %s is %s without a bound port", app, module.Status)
		}
		dialer := net.Dialer{Timeout: time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(module.Port)))
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}
	return fmt.Errorf("module %s is not installed", app)
}
