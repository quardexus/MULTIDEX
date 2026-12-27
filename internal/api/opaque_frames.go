// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/net/html"
	"golang.org/x/net/http/httpguts"
)

const opaqueFramePrefix = "/_multidex/frame/"

// A network frame cannot use *.localhost: it points at the browser's machine.
// Its sandbox therefore has an opaque origin. The resource URL carries a
// read-only capability because opaque subresources cannot use admin cookies.
// The key survives bearer renewal, but not close, replacement, or revision
// change. It is distinct from the non-authorizing session handle.
func (s *Server) frameResourceKey(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 6 || frameSessionID(token) == "" {
		return ""
	}
	value := parts[0] + "." + frameSessionID(token)
	mac := hmac.New(sha256.New, s.appSecret)
	mac.Write([]byte("frame-resource\x00" + value))
	return value + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) frameShellOrigin(token string) string {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	return s.frameTokens[token].ShellOrigin
}

func (s *Server) frameTokenForResourceKey(name, key string) string {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	for token, capability := range s.frameTokens {
		if capability.App == name && capability.Generation == s.frameGenerations[name] &&
			hmac.Equal([]byte(key), []byte(s.frameResourceKey(token))) {
			return token
		}
	}
	return ""
}

func (s *Server) frameExposureAllowed(r *http.Request) bool {
	if requestTrustedLocal(r) {
		return true
	}
	s.cfgMu.RLock()
	openLAN := s.cfg != nil && !s.cfg.OnlyLocalhost
	s.cfgMu.RUnlock()
	if openLAN {
		return true
	}
	// Tunneled loopback requests (e.g. local reverse proxy/tunnel with MULTIDEX_ADMIN_TOKEN)
	// are admitted when their opaque capability itself was minted as Tunneled.
	return requestIsLoopback(r) && s.adminToken != ""
}

// The caller holds cfgMu for reading. Keeping the exposure decision locked
// through credential validation makes an accepted lease touch precede, rather
// than race past, a transition to local-only mode.
func (s *Server) frameRequestOriginAllowedLocked(r *http.Request, token string) bool {
	s.frameMu.Lock()
	capability, ok := s.frameTokens[token]
	current := ok && capability.Generation == s.frameGenerations[capability.App]
	s.frameMu.Unlock()
	if !current {
		return false
	}
	if capability.ShellOrigin == "" {
		return s.directAppModuleHost(r, capability.App)
	}
	exposed := requestTrustedLocal(r) || (s.cfg != nil && !s.cfg.OnlyLocalhost) ||
		(capability.Tunneled && requestIsLoopback(r) && s.adminToken != "")
	return exposed && requestOriginMatches(r, capability.ShellOrigin)
}

func (s *Server) appFromFrameRequest(r *http.Request, token string) string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if !s.frameRequestOriginAllowedLocked(r, token) {
		return ""
	}
	return s.appFromFrameToken(token)
}

// Called only after local-only rebinding succeeds. Removing records makes
// revocation permanent across a later network reopen, including idle sessions
// that could otherwise be renewed. Direct desktop and local loopback frames survive.
func (s *Server) revokeRemoteFrameSessions() {
	type revokedFrame struct {
		app     string
		session string
	}
	var revoked []revokedFrame
	s.frameMu.Lock()
	for token, capability := range s.frameTokens {
		if capability.ShellOrigin == "" || capability.LocalOrigin {
			continue
		}
		s.clearFrameReadyLocked(token, capability)
		revoked = append(revoked, revokedFrame{app: capability.App, session: frameSessionID(token)})
		delete(s.frameTokens, token)
		// Desktop frames of a module allowed in several windows share the
		// generation; they must survive the remote revocation.
		if capability.Generation == s.frameGenerations[capability.App] && !s.multipleFrameWindowsLocked(capability.App) {
			s.frameGenerations[capability.App]++
		}
	}
	s.frameMu.Unlock()
	for _, item := range revoked {
		s.releaseFrameInboxClaims(item.app, item.session)
	}
}

func opaqueResourcePathAllowed(name, path string) bool {
	return appOwnsScopedModuleRoute(name, http.MethodGet, path) ||
		path == "/js/sdk/multidex-app.js" || path == "/js/app-runtime-debug.js" || path == "/js/native-selects.js"
}

// This is a scoped resource dispatcher, not an alternate admin API. Every
// request proves a live, origin-bound frame before the normal signed static
// file/native document handlers run. Absolute package links are rewritten to
// this namespace; relative imports inherit it directly from the document URL.
// Documents/stylesheets remain bounded buffers; other typed responses stream.
func (s *Server) serveOpaqueFrameResource(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, opaqueFramePrefix) {
		return false
	}
	key, path, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, opaqueFramePrefix), "/")
	name, _, _ := strings.Cut(key, ".")
	if !ok || !moduleNameRe.MatchString(name) || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		!opaqueResourcePathAllowed(name, "/"+path) || !s.frameExposureAllowed(r) {
		http.Error(w, "frame resource is not available", http.StatusForbidden)
		return true
	}
	token := s.frameTokenForResourceKey(name, key)
	if token == "" || s.frameShellOrigin(token) == "" || s.appFromFrameRequest(r, token) != name {
		http.Error(w, "a current frame resource capability is required", http.StatusForbidden)
		return true
	}
	// Resource capabilities authorize HTTP bytes, never a raw upgraded socket.
	if strings.TrimSpace(r.Header.Get("Upgrade")) != "" {
		http.Error(w, "protocol upgrades are not supported for frame resources", http.StatusBadRequest)
		return true
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	request := r.Clone(ctx)
	request.URL.Path, request.URL.RawPath = "/"+path, ""
	query := request.URL.Query()
	query.Set(frameCapabilityQuery, token)
	request.URL.RawQuery = query.Encode()
	request.Header = r.Header.Clone()
	// No conditional or compressed representation can bypass instrumentation.
	for _, header := range []string{"Accept-Encoding", "If-None-Match", "If-Modified-Since", "Range", "If-Range", "Cookie", "Authorization", appTokenHeader} {
		request.Header.Del(header)
	}
	if r.Method == http.MethodHead {
		request.Method = http.MethodGet
	}
	base := opaqueFramePrefix + key
	rewrite := func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.User != nil || strings.HasPrefix(parsed.Path, opaqueFramePrefix) {
			return raw
		}
		if parsed.IsAbs() || parsed.Host != "" {
			if parsed.Scheme == "" {
				parsed.Scheme = requestScheme(r)
			}
			if !requestOriginMatches(r, parsed.Scheme+"://"+parsed.Host) {
				return raw
			}
		}
		if !strings.HasPrefix(parsed.Path, "/") || !opaqueResourcePathAllowed(name, parsed.Path) {
			return raw
		}
		parsed.Scheme, parsed.Host = "", ""
		parsed.Path = base + parsed.Path
		return parsed.String()
	}
	capture := &opaqueResourceResponse{
		header: make(http.Header), target: w, ctx: ctx, cancel: cancel,
		head: r.Method == http.MethodHead, rewrite: rewrite,
		authorized: func() bool { return s.appFromFrameRequest(r, token) == name },
	}
	s.mux.ServeHTTP(capture, request)
	header, status, body, overflow, streaming, committed := capture.result()
	if streaming {
		if !committed {
			http.Error(w, "module frame identity changed while loading", http.StatusConflict)
		}
		return true
	}
	if overflow {
		http.Error(w, "frame resource exceeds 32 MiB", http.StatusBadGateway)
		return true
	}
	if s.appFromFrameRequest(r, token) != name {
		http.Error(w, "module frame identity changed while loading", http.StatusConflict)
		return true
	}
	contentType := strings.ToLower(header.Get("Content-Type"))
	if strings.Contains(contentType, "text/html") {
		body = rewriteOpaqueHTML(body, rewrite)
		imports := map[string]string{}
		for _, root := range []string{"/modules/" + name + "/", "/v1/" + name + "/"} {
			imports[root] = base + root
		}
		mapping, _ := json.Marshal(map[string]interface{}{"imports": imports})
		body = []byte(injectAfterHead(string(body), `<script type="importmap">`+string(mapping)+`</script>`))
	} else if strings.Contains(contentType, "text/css") {
		body = rewriteOpaqueCSS(body, rewrite)
	}
	setOpaqueResourceHeaders(w, header, rewrite)
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}

func setOpaqueResourceHeaders(w http.ResponseWriter, headers http.Header, rewrite func(string) string) {
	for header, values := range headers {
		if strings.EqualFold(header, "Trailer") || strings.HasPrefix(header, http.TrailerPrefix) {
			continue
		}
		w.Header()[header] = append([]string(nil), values...)
	}
	if location := headers.Get("Location"); location != "" {
		w.Header().Set("Location", rewrite(location))
	}
	// These responses carry frame-private bytes and can be fetched by a module
	// script/font loader whose serialized origin is null. Never allow cookies.
	dropOriginWideHeaders(w.Header())
	w.Header().Del("Content-Length")
	w.Header().Del("ETag")
	w.Header().Del("Set-Cookie")
	w.Header().Del("Access-Control-Allow-Credentials")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "null")
	w.Header().Add("Vary", "Origin")
}

func opaqueResourceTrailerAllowed(name string) bool {
	if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) {
		return false
	}
	name = http.CanonicalHeaderKey(name)
	if strings.HasPrefix(name, "Access-Control-") || strings.HasPrefix(name, "X-Multidex-") {
		return false
	}
	switch name {
	case "Cookie", "Set-Cookie", "Set-Cookie2", "Etag", "Vary", "Location", "Content-Security-Policy", "Content-Security-Policy-Report-Only", "Permissions-Policy":
		return false
	}
	return true
}

func opaqueResourceTrailerNames(headers http.Header) []string {
	var names []string
	seen := make(map[string]bool)
	for _, value := range headers.Values("Trailer") {
		for _, field := range strings.Split(value, ",") {
			name := http.CanonicalHeaderKey(strings.TrimSpace(field))
			if opaqueResourceTrailerAllowed(name) && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

type opaqueResourceResponse struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	body        bytes.Buffer
	overflow    bool
	target      http.ResponseWriter
	ctx         context.Context
	cancel      context.CancelFunc
	head        bool
	rewrite     func(string) string
	authorized  func() bool
	streaming   bool
	committed   bool
	writeErr    error
	finished    bool
	closeNotify chan bool
	trailers    []string
}

var _ http.Flusher = (*opaqueResourceResponse)(nil)

func (w *opaqueResourceResponse) Header() http.Header { return w.header }
func (w *opaqueResourceResponse) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeHeaderLocked(status)
}

func (w *opaqueResourceResponse) writeHeaderLocked(status int) {
	if w.finished || w.status != 0 || status < 200 {
		return
	}
	w.status = status
	contentType := strings.ToLower(w.header.Get("Content-Type"))
	// An untyped response may still be a document. Never release its bytes
	// until the normal bounded rewrite path has inspected the complete body.
	w.streaming = contentType != "" && !strings.Contains(contentType, "text/html") && !strings.Contains(contentType, "text/css")
	if !w.streaming || !w.allowWriteLocked() {
		return
	}
	setOpaqueResourceHeaders(w.target, w.header, w.rewrite)
	w.trailers = opaqueResourceTrailerNames(w.header)
	if len(w.trailers) != 0 {
		w.target.Header().Set("Trailer", strings.Join(w.trailers, ", "))
	}
	w.target.WriteHeader(status)
	w.committed = true
	if w.head {
		// HEAD must not consume an indefinite GET stream merely to discard it.
		if err := http.NewResponseController(w.target).Flush(); err != nil {
			w.writeErr = err
		}
		w.cancel()
	}
}

func (w *opaqueResourceResponse) allowWriteLocked() bool {
	if w.writeErr != nil {
		return false
	}
	if err := w.ctx.Err(); err != nil {
		w.writeErr = err
	} else if !w.authorized() {
		w.writeErr = errors.New("module frame identity changed while streaming")
	}
	if w.writeErr != nil {
		w.cancel()
		return false
	}
	return true
}

func (w *opaqueResourceResponse) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return 0, io.ErrClosedPipe
	}
	w.writeHeaderLocked(http.StatusOK)
	if w.streaming {
		if !w.allowWriteLocked() {
			return 0, w.writeErr
		}
		if w.head {
			return len(data), nil
		}
		n, err := w.target.Write(data)
		if err != nil {
			w.writeErr = err
			w.cancel()
		}
		return n, err
	}
	if w.overflow || w.body.Len()+len(data) > maxModuleStaticAsset {
		w.overflow = true
		return len(data), nil
	}
	return w.body.Write(data)
}

// ReverseProxy can flush from its own timer goroutine through Gin. Serializing
// it with Write prevents concurrent downstream access. Only transformable
// responses deliberately hold Flush; SSE and unknown-length data must advance.
func (w *opaqueResourceResponse) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return
	}
	w.writeHeaderLocked(http.StatusOK)
	if !w.streaming || !w.allowWriteLocked() || w.head {
		return
	}
	if err := http.NewResponseController(w.target).Flush(); err != nil {
		w.writeErr = err
		w.cancel()
	}
}

// Gin forwards these optional interfaces by assertion. Preserve cancellation
// without exposing the underlying writer/socket or extending frame authority.
func (w *opaqueResourceResponse) CloseNotify() <-chan bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closeNotify == nil {
		w.closeNotify = make(chan bool, 1)
		notify := w.closeNotify
		go func() { <-w.ctx.Done(); notify <- true }()
	}
	return w.closeNotify
}

func (w *opaqueResourceResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

func (w *opaqueResourceResponse) result() (http.Header, int, []byte, bool, bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finished = true
	if w.streaming && w.committed && !w.head && w.allowWriteLocked() {
		// ReverseProxy fills trailers only after copying the body. Do not copy
		// arbitrary late headers or let trailers override the resource policy.
		for _, name := range w.trailers {
			w.target.Header()[name] = append([]string(nil), w.header.Values(name)...)
		}
		for key, values := range w.header {
			if name, ok := strings.CutPrefix(key, http.TrailerPrefix); ok && opaqueResourceTrailerAllowed(name) {
				w.target.Header()[http.TrailerPrefix+http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
			}
		}
	}
	return w.header.Clone(), w.status, append([]byte(nil), w.body.Bytes()...), w.overflow, w.streaming, w.committed
}

func rewriteOpaqueHTML(body []byte, rewrite func(string) string) []byte {
	var output bytes.Buffer
	tokens := html.NewTokenizer(bytes.NewReader(body))
	style := false
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			if tokens.Err() != io.EOF {
				return body
			}
			return output.Bytes()
		}
		raw := append([]byte(nil), tokens.Raw()...)
		if kind == html.TextToken && style {
			output.Write(rewriteOpaqueCSS(raw, rewrite))
			continue
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken && kind != html.EndTagToken {
			output.Write(raw)
			continue
		}
		token := tokens.Token()
		if token.Data == "style" {
			style = kind != html.EndTagToken
		}
		changed := false
		localResource, stylesheet := false, false
		for i := range token.Attr {
			attr := &token.Attr[i]
			previous := attr.Val
			if token.Data == "link" && attr.Key == "rel" {
				for _, rel := range strings.Fields(attr.Val) {
					stylesheet = stylesheet || strings.EqualFold(rel, "stylesheet")
				}
			}
			switch attr.Key {
			case "src", "href", "action", "poster", "data":
				attr.Val = rewrite(attr.Val)
				if (token.Data == "script" && attr.Key == "src") || (token.Data == "link" && attr.Key == "href") {
					parsed, err := url.Parse(previous)
					localResource = attr.Val != previous || (err == nil && parsed.Scheme == "" && parsed.Host == "" && parsed.Path != "" && !strings.HasPrefix(parsed.Path, "/"))
				}
			case "style":
				attr.Val = string(rewriteOpaqueCSS([]byte(attr.Val), rewrite))
			case "srcset":
				parts := strings.Split(attr.Val, ",")
				for i, part := range parts {
					if fields := strings.Fields(part); len(fields) > 0 {
						parts[i] = strings.Replace(part, fields[0], rewrite(fields[0]), 1)
					}
				}
				attr.Val = strings.Join(parts, ",")
			}
			changed = changed || attr.Val != previous
		}
		if localResource {
			attributes := token.Attr[:0]
			for _, attr := range token.Attr {
				// CSS URLs change after signed-package verification. Its original
				// SRI hash cannot describe the instrumented representation.
				if stylesheet && attr.Key == "integrity" {
					changed = true
					continue
				}
				if attr.Key == "crossorigin" && attr.Val != "anonymous" {
					attr.Val, changed = "anonymous", true
				}
				attributes = append(attributes, attr)
			}
			token.Attr = attributes
		}
		if changed {
			output.WriteString(token.String())
		} else {
			output.Write(raw)
		}
	}
}

var opaqueCSSURL = regexp.MustCompile(`(?i)(url\(\s*["']?)([^\s"')]+)(["']?\s*\))|(@import\s+["'])([^"']+)(["'])`)

func rewriteOpaqueCSS(body []byte, rewrite func(string) string) []byte {
	return opaqueCSSURL.ReplaceAllFunc(body, func(match []byte) []byte {
		parts := opaqueCSSURL.FindSubmatch(match)
		if len(parts[1]) != 0 {
			return []byte(string(parts[1]) + rewrite(string(parts[2])) + string(parts[3]))
		}
		return []byte(string(parts[4]) + rewrite(string(parts[5])) + string(parts[6]))
	})
}
