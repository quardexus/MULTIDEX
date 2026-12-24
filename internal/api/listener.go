// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// listener.go contains the HTTP listener lifecycle for the Multidex server:
// binding, serving, graceful shutdown, and live rebinding of the listen
// address when network settings change.
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type rebindRequest struct {
	addr string
	resp chan rebindResult
}

type rebindResult struct {
	changed bool
	err     error
}

const (
	httpReadHeaderTimeout    = 10 * time.Second
	httpReadTimeout          = 2 * time.Minute
	httpIdleTimeout          = 90 * time.Second
	httpMaxHeaderBytes       = 1 << 20
	httpRebindOutcomeTimeout = 5 * time.Second
)

// newBoundedHTTPServer bounds the desktop listener's requests.
// WriteTimeout deliberately stays zero: SSE and provider streaming
// responses may remain active, while unauthenticated peers are still bounded
// during headers, request bodies, and idle keep-alive periods.
func newBoundedHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
		WriteTimeout:      0,
	}
}

// steadyUpload lets the body of an upload take as long as it keeps arriving:
// the read limit counts from the last piece, not from the start.
func steadyUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = &steadyBody{ReadCloser: r.Body, limit: http.NewResponseController(w).SetReadDeadline}
}

type steadyBody struct {
	io.ReadCloser
	limit func(time.Time) error
	next  time.Time
	done  bool
}

func (b *steadyBody) Read(p []byte) (int, error) {
	if now := time.Now(); !b.done && now.After(b.next) {
		b.next = now.Add(httpReadTimeout / 8)
		_ = b.limit(now.Add(httpReadTimeout))
	}
	n, err := b.ReadCloser.Read(p)
	b.done = b.done || err != nil // from here on the deadline belongs to the server again
	return n, err
}

// ListenAndServe binds addr and serves it. Desktop startup reserves its
// listener earlier and calls Serve directly so no other process can steal the
// selected port while the rest of the server is being initialized.
func (s *Server) ListenAndServe(addr string) error {
	if err := s.validateListenAddress(addr); err != nil {
		s.signalServeDone()
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.signalServeDone()
		return err
	}
	return s.Serve(ln)
}

// Serve starts the HTTP server on an already-bound listener. Ownership of ln
// transfers to Server even when validation fails.
func (s *Server) Serve(ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("listener is required")
	}
	addr := ln.Addr().String()
	if err := s.validateListenAddress(addr); err != nil {
		_ = ln.Close()
		return err
	}

	httpSrv := newBoundedHTTPServer(s)
	s.mu.Lock()
	if s.httpStopping {
		s.mu.Unlock()
		_ = ln.Close()
		return fmt.Errorf("server HTTP listener is stopping")
	}
	if s.listener != nil {
		current := s.listenAddr
		s.mu.Unlock()
		_ = ln.Close()
		return fmt.Errorf("server is already listening on %s", current)
	}
	s.httpSrv = httpSrv
	s.listener = ln
	s.listenAddr = addr
	s.mu.Unlock()
	s.cfgMu.RLock()
	mcpPort := 0
	if s.cfg != nil {
		mcpPort = s.cfg.MCPPort
	}
	s.cfgMu.RUnlock()
	if err := s.ApplyMCPPort(mcpPort); err != nil {
		// A conflicting optional port must not make the desktop unavailable.
		log.Printf("MCP port not opened: %v", err)
	}
	// Only the call that acquired the listener owns the serve lifecycle. A
	// rejected duplicate must not tell Rebind that the active loop has stopped.
	defer s.signalServeDone()

	for {
		s.mu.Lock()
		ln := s.listener
		s.mu.Unlock()
		if ln == nil {
			return nil
		}

		serveErr := make(chan error, 1)
		go func() {
			serveErr <- httpSrv.Serve(ln)
		}()

		for {
			select {
			case req := <-s.rebindCh:
				result := s.replaceListener(req.addr)
				req.resp <- result
				if result.changed {
					if err := <-serveErr; err != nil && !isListenerClosedError(err) {
						return err
					}
					goto nextListener
				}
			case err := <-serveErr:
				if err != nil && !errors.Is(err, http.ErrServerClosed) && !isListenerClosedError(err) {
					return err
				}
				return nil
			}
		}

	nextListener:
	}
}

func (s *Server) signalServeDone() {
	if s.serveDone != nil {
		s.serveOnce.Do(func() { close(s.serveDone) })
	}
}

// StopAcceptingHTTP atomically forbids later binds/rebinds and closes the actual
// acceptor before any runtime cleanup can block. Existing HTTP connections are
// drained by Shutdown. The returned port is the last bound listener's address,
// never the configured preferred port; zero means no listener was established.
func (s *Server) StopAcceptingHTTP() (port int, stopErr error) {
	s.mu.Lock()
	if s.httpStopDone != nil {
		done := s.httpStopDone
		s.mu.Unlock()
		<-done
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.httpStoppedPort, s.httpStopErr
	}
	s.httpStopDone = make(chan struct{})
	s.httpStopping = true
	ln := s.listener
	s.listener = nil
	addr := s.listenAddr
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.httpStoppedPort, s.httpStopErr = port, stopErr
		close(s.httpStopDone)
		s.mu.Unlock()
	}()
	var closeErr error
	if ln != nil {
		closeErr = ln.Close()
		if errors.Is(closeErr, net.ErrClosed) {
			closeErr = nil
		}
	}
	if addr == "" {
		return 0, closeErr
	}
	_, value, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("actual HTTP listener address is invalid: %w", err)
	}
	port, err = strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("actual HTTP listener port is invalid")
	}
	return port, closeErr
}

// ShutdownTimeout gives the desktop/console host enough time for the concurrent
// module cleanup plus HTTP drainage and the remaining host teardown. Native-only
// hosts retain the existing 15-second bound; Docker's acknowledged stop can take
// longer than that (including its declared graceful-stop interval).
func (s *Server) ShutdownTimeout() time.Duration {
	if s == nil || s.dexus == nil {
		return 15 * time.Second
	}
	return runtimeShutdownTimeout(s.dexus.ModuleShutdownTimeout())
}

func runtimeShutdownTimeout(moduleBudget time.Duration) time.Duration {
	return max(15*time.Second, moduleBudget+10*time.Second)
}

// Shutdown first stops accepting HTTP traffic, then tears down the remaining
// runtime. Releasing the listener first is important during self-update: a
// slow module shutdown must not keep the replacement off the configured port.
func (s *Server) Shutdown() {
	if _, err := s.StopAcceptingHTTP(); err != nil {
		log.Printf("Close HTTP listener: %v", err)
	}
	s.mu.Lock()
	httpSrv := s.httpSrv
	s.mu.Unlock()
	if httpSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := httpSrv.Shutdown(ctx); err != nil {
			// Bound active SSE/request drainage before runtime teardown.
			_ = httpSrv.Close()
		}
		cancel()
	}
	s.plexus.close() // other devices must not act on a host that is going down
	s.closeMCPDevelopment()
	s.closeStackManager()
	s.appBuildMigration.cancel()
	defer s.appBuildMigration.wait()
	s.maintenance.stop()
	defer s.maintenance.wait()
	if s.agentSchedules != nil {
		s.agentSchedules.Close()
	}
	if s.conversations != nil {
		s.conversations.Close()
	}
	if s.providers != nil {
		_ = s.providers.Close()
	}
	s.pollOnce.Do(func() { close(s.pollDone) })
	if s.cron != nil {
		s.cron.Close()
	}
	s.stopMCP()
	s.stopDebug()
	s.closeDebugUIBroker()
	s.dexus.Shutdown()
}

func (s *Server) Rebind(ctx context.Context, addr string) error {
	if strings.TrimSpace(addr) == "" {
		return fmt.Errorf("listen address is required")
	}
	if err := s.validateListenAddress(addr); err != nil {
		return err
	}
	s.mu.Lock()
	current := s.listenAddr
	stopping := s.httpStopping
	s.mu.Unlock()
	if stopping {
		return fmt.Errorf("server HTTP listener is stopping")
	}
	if current == "" || sameListenAddr(current, addr) {
		return nil
	}

	resp := make(chan rebindResult, 1)
	req := rebindRequest{addr: addr, resp: resp}

	// Guard the unbuffered send: if the serve loop has already exited there is
	// nobody to receive, so block here would hang the HTTP handler forever.
	// Bail out on the request context or once the serve loop is gone.
	select {
	case s.rebindCh <- req:
	case <-s.serveDone:
		return fmt.Errorf("server is not running")
	case <-ctx.Done():
		return ctx.Err()
	}

	// After handoff, cancellation does not mean the rebind was cancelled: the
	// serve loop may already have changed the socket. Reconcile this exact
	// request before the settings handler can persist or roll back its config.
	// Never enqueue a second operation while this one's outcome is unknown.
	timer := time.NewTimer(httpRebindOutcomeTimeout)
	defer timer.Stop()
	select {
	case result := <-resp:
		return result.err
	case <-s.serveDone:
		// A completed replacement can close the serve loop immediately after
		// placing its result in the buffered response channel.
		select {
		case result := <-resp:
			return result.err
		default:
		}
	case <-timer.C:
	}
	// No acknowledgement is not a rollback. Stop accepting and forbid any
	// delayed replaceListener from widening the interface after we return.
	_, stopErr := s.StopAcceptingHTTP()
	if stopErr != nil {
		return fmt.Errorf("rebind outcome not acknowledged; HTTP listener stopped: %w", stopErr)
	}
	return fmt.Errorf("rebind outcome not acknowledged; HTTP listener stopped")
}

func (s *Server) replaceListener(addr string) rebindResult {
	s.mu.Lock()
	if s.httpStopping {
		s.mu.Unlock()
		return rebindResult{err: fmt.Errorf("server HTTP listener is stopping")}
	}
	old := s.listener
	oldAddr := s.listenAddr
	if sameListenAddr(oldAddr, addr) {
		s.mu.Unlock()
		return rebindResult{}
	}
	if old != nil {
		_ = old.Close()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if oldAddr != "" {
			if restored, restoreErr := net.Listen("tcp", oldAddr); restoreErr == nil {
				s.listener = restored
				s.listenAddr = restored.Addr().String()
				s.mu.Unlock()
				return rebindResult{changed: true, err: err}
			} else {
				err = fmt.Errorf("%w; restore %s: %v", err, oldAddr, restoreErr)
			}
		}
		s.listener = nil
		s.listenAddr = ""
		s.mu.Unlock()
		return rebindResult{changed: true, err: err}
	}
	s.listener = ln
	s.listenAddr = ln.Addr().String()
	s.mu.Unlock()
	return rebindResult{changed: true}
}

func (s *Server) rebindForSettings(ctx context.Context, debugPort, mcpPort int) error {
	s.mu.Lock()
	current := s.listenAddr
	s.mu.Unlock()
	s.cfgMu.RLock()
	onlyLocalhost := s.cfg.OnlyLocalhost
	oldDebugPort := s.cfg.DebugPort
	s.cfgMu.RUnlock()
	if current != "" {
		_, port, err := net.SplitHostPort(current)
		if err != nil {
			return err
		}
		host := "0.0.0.0"
		if onlyLocalhost {
			host = "127.0.0.1"
		}
		if err := s.Rebind(ctx, net.JoinHostPort(host, port)); err != nil {
			return err
		}
	}
	// The debug port is passwordless but obeys the same global network
	// restriction. Apply also checks the host when the port number is unchanged.
	// It closes its acceptor synchronously and drains existing requests in the
	// background, including a settings request arriving through this port.
	if err := s.ApplyDebugPort(debugPort); err != nil {
		// ApplyDebugPort leaves a failed replacement closed. Restore the main
		// address before the caller restores the old config; if that fails, do
		// not leave a widened listener behind an old loopback-only setting.
		if current != "" {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			restoreErr := s.Rebind(rollbackCtx, current)
			cancel()
			if restoreErr != nil {
				_, _ = s.StopAcceptingHTTP()
				return fmt.Errorf("debug listener: %w; restore network listener: %v; HTTP listener stopped", err, restoreErr)
			}
		}
		return fmt.Errorf("debug listener: %w", err)
	}
	if mcpPort > 0 || s.mcpPort != 0 {
		if err := s.ApplyMCPPort(mcpPort); err != nil {
			s.cfgMu.Lock()
			s.cfg.OnlyLocalhost = !onlyLocalhost
			s.cfgMu.Unlock()
			_ = s.ApplyDebugPort(oldDebugPort)
			if current != "" {
				rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				restoreErr := s.Rebind(rollbackCtx, current)
				cancel()
				if restoreErr != nil {
					_, _ = s.StopAcceptingHTTP()
					return fmt.Errorf("MCP listener: %w; restore network listener: %v; HTTP listener stopped", err, restoreErr)
				}
			}
			return fmt.Errorf("MCP listener: %w", err)
		}
	}
	return nil
}

// validateListenAddress rejects malformed addresses before a listener is
// opened. Binding beyond loopback is an explicit supported setting; when no
// admin token is configured the startup/settings paths surface a prominent
// warning instead of silently overriding the user's choice.
func (s *Server) validateListenAddress(addr string) error {
	_, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	return nil
}

func sameListenAddr(a, b string) bool {
	if a == b {
		return true
	}
	ah, ap, aErr := net.SplitHostPort(a)
	bh, bp, bErr := net.SplitHostPort(b)
	if aErr != nil || bErr != nil {
		return false
	}
	return normalizeListenHost(ah) == normalizeListenHost(bh) && ap == bp
}

func normalizeListenHost(host string) string {
	switch host {
	case "", "::", "[::]":
		return "0.0.0.0"
	default:
		return host
	}
}

func isListenerClosedError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "use of closed network connection")
}
