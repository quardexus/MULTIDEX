// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// remote_auth.go implements admin authentication for requests that do not
// come from the local user: connections from other hosts, and loopback
// connections relayed by a tunnel or reverse proxy.
//
// Trust model:
//   - A direct loopback connection that addresses the app by a loopback host
//     (127.0.0.1, localhost, ::1) is the desktop user; it never needs a token.
//   - A direct LAN client may use the API without credentials only when the
//     operator explicitly disabled only_localhost and configured no token.
//   - Every other remote client must present the admin token
//     (MULTIDEX_ADMIN_TOKEN): either as "Authorization: Bearer <token>"
//     (curl, scripts) or as the session cookie issued by
//     POST /api/v1/auth/session. The cookie exists because a browser cannot
//     attach headers to EventSource (/api/v1/events) or to top-level
//     navigations (/v1/<module>/ pages). The cookie value is a random
//     server-side session id, never the admin token itself, so a leaked
//     cookie exposes one revocable session rather than the standing secret.
//
// A tunnel agent connects from 127.0.0.1 too, but its requests keep the
// public hostname in Host and carry forwarding headers — both demote the
// request to remote. The forwarding headers are only ever used to RESTRICT
// trust: a spoofed header can demote a request, never elevate it (see
// TestForwardedLoopbackDoesNotBypassRemoteAuthentication).
package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// adminSessionCookie carries a random admin session id for browser sessions
// (issued by handlePostAuthSession, validated against s.adminSessions).
// HttpOnly + SameSite=Strict: invisible to page scripts, never sent
// cross-site, dies with the browser session.
const (
	adminSessionCookie = "multidex_session"
	adminCSRFCookie    = "multidex_csrf"

	adminSessionTTL       = 7 * 24 * time.Hour
	adminSessionMaxCount  = 256
	adminLoginFailLimit   = 10
	adminLoginFailWindow  = time.Minute
	adminLoginFailMaxKeys = 512
)

// forwardedRequestHeaders are set by reverse proxies and tunnel agents on
// relayed requests. Their presence on a loopback connection means the real
// client is somewhere else.
var forwardedRequestHeaders = []string{
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"Forwarded",
	"X-Real-Ip",
	"Cf-Connecting-Ip",
}

// requestIsForwarded reports whether the request was relayed by a proxy or
// tunnel agent rather than issued directly by the connecting client.
func requestIsForwarded(r *http.Request) bool {
	for _, h := range forwardedRequestHeaders {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// requestHostIsLocal reports whether the Host header names this machine's
// loopback — how a local user actually addresses the app (127.0.0.1:8000,
// localhost, [::1]). A tunneled request keeps its public hostname (e.g.
// sharing.example) even though the tunnel agent connects from 127.0.0.1,
// and a DNS-rebinding page carries the attacker's hostname — neither may
// enjoy loopback trust.
func requestHostIsLocal(r *http.Request) bool {
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requestHostIsDirectLANAddress accepts the unambiguous form used for
// warning-only LAN access: a concrete non-loopback IP address. An arbitrary
// hostname is not enough because a hostile public name can be DNS-rebound to
// this listener while remaining same-origin from the browser's perspective.
// Operators who need hostname/tunnel access can configure the admin token.
func requestHostIsDirectLANAddress(r *http.Request) bool {
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsLoopback() && !ip.IsUnspecified()
}

// requestTrustedLocal reports whether the request comes directly from the
// local user: loopback TCP peer, loopback Host, and no proxy in between.
func requestTrustedLocal(r *http.Request) bool {
	return requestIsLoopback(r) && requestHostIsLocal(r) && !requestIsForwarded(r)
}

// requiresAdminToken reports whether this request must present the admin token.
// One rule for the whole API, with no per-route exceptions: what the API exposes
// is governed by the Only-localhost switch, and the token — when set — is the
// lock on top of it.
func (s *Server) requiresAdminToken(r *http.Request) bool {
	if !remoteAdminRoute(r) {
		return false
	}
	return s.clientNeedsAdminToken(r)
}

// clientNeedsAdminToken is the single source of truth for who must authenticate.
// Both the request gate and the /api/v1/auth/session probe use it, so the webapp can
// never draw an unlock prompt the backend does not enforce.
//
//   - The trusted local user never needs a token.
//   - A direct LAN client is allowed without a token only in the explicit
//     only_localhost=false warning mode. Setting a token locks LAN access.
//   - A loopback connection that is not the local user was relayed by a tunnel or
//     reverse proxy and always needs one: the bind address does not gate it, so
//     it reaches the internet rather than the room.
func (s *Server) clientNeedsAdminToken(r *http.Request) bool {
	if requestTrustedLocal(r) {
		return false
	}
	// A forwarded request, or a loopback peer addressing a non-local Host, is a
	// tunnel/proxy/DNS-rebinding path. It stays closed even in anonymous LAN
	// mode because it can reach beyond the operator's local network.
	if requestIsForwarded(r) || requestIsLoopback(r) {
		return true
	}
	if strings.TrimSpace(s.adminToken) != "" {
		return true
	}
	if !requestHostIsDirectLANAddress(r) {
		return true
	}
	s.cfgMu.RLock()
	openLAN := s.cfg != nil && !s.cfg.OnlyLocalhost
	s.cfgMu.RUnlock()
	return !openLAN
}

// refusalReason states why the request was refused. Only a relayed client can
// see the first message: a direct client from the network is refused solely
// because a token is configured, and then the token is what it needs.
func (s *Server) refusalReason() string {
	if s.adminToken == "" {
		return "remote access is disabled: start Multidex with MULTIDEX_ADMIN_TOKEN set"
	}
	return "unauthorized: admin token required"
}

type adminBearerKey struct{}

// adminBearer is decided once per request: every answer that depends on the
// token would otherwise be a way to try guesses that nobody counts.
type adminBearer struct{ valid, limited bool }

func (s *Server) judgeAdminBearer(r *http.Request) *http.Request {
	if s.adminToken == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !s.clientNeedsAdminToken(r) {
		return r
	}
	verdict := adminBearer{valid: s.validAdminToken(r)}
	// Beside a session or an app identity the header may carry a module's own token.
	if !s.adminCookieValid(r) && s.credentialAppForRequest(r) == "" {
		if verdict.limited = s.adminLoginRateLimited(r); verdict.limited {
			verdict.valid = false
		} else if !verdict.valid {
			s.recordAdminLoginFailure(r)
		}
	}
	return r.WithContext(context.WithValue(r.Context(), adminBearerKey{}, verdict))
}

// refuseAdmin answers a client that has not proved it is the administrator.
func (s *Server) refuseAdmin(w http.ResponseWriter, r *http.Request, realm, reason string) {
	if verdict, judged := r.Context().Value(adminBearerKey{}).(adminBearer); judged && verdict.limited {
		w.Header().Set("Retry-After", strconv.Itoa(int(adminLoginFailWindow/time.Second)))
		jsonErr(w, "too many failed authentication attempts; try again shortly", http.StatusTooManyRequests)
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm+`"`)
	jsonErr(w, reason, http.StatusUnauthorized)
}

func (s *Server) adminCookieValid(r *http.Request) bool {
	c, err := r.Cookie(adminSessionCookie)
	return err == nil && c.Value != "" && s.adminSessionValid(c.Value)
}

// remoteAuthorized reports whether a remote request carries valid admin
// credentials: the admin token in the Authorization header, or a session
// cookie previously issued in exchange for that token.
func (s *Server) remoteAuthorized(r *http.Request) bool {
	if s.validAdminToken(r) {
		return true
	}
	return s.adminToken != "" && s.adminCookieValid(r)
}

// newAdminSession issues and records a fresh random session id, pruning
// expired entries and bounding total active sessions.
func (s *Server) newAdminSession() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(buf)
	now := time.Now()
	s.sessionMu.Lock()
	if s.adminSessions == nil {
		s.adminSessions = map[string]time.Time{}
	}
	for existing, issuedAt := range s.adminSessions {
		if now.Sub(issuedAt) > adminSessionTTL {
			delete(s.adminSessions, existing)
			delete(s.adminCSRF, existing)
		}
	}
	for len(s.adminSessions) >= adminSessionMaxCount {
		var oldestID string
		var oldestAt time.Time
		for existing, issuedAt := range s.adminSessions {
			if oldestID == "" || issuedAt.Before(oldestAt) {
				oldestID = existing
				oldestAt = issuedAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.adminSessions, oldestID)
		delete(s.adminCSRF, oldestID)
	}
	s.adminSessions[id] = now
	s.sessionMu.Unlock()
	return id, nil
}

func (s *Server) setAdminSessionCSRF(id string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	s.sessionMu.Lock()
	if s.adminCSRF == nil {
		s.adminCSRF = map[string]string{}
	}
	if _, ok := s.adminSessions[id]; !ok {
		s.sessionMu.Unlock()
		return "", errors.New("admin session is not active")
	}
	s.adminCSRF[id] = token
	s.sessionMu.Unlock()
	return token, nil
}

func (s *Server) validAdminSessionCSRF(r *http.Request) bool {
	session, err := r.Cookie(adminSessionCookie)
	if err != nil || session.Value == "" {
		return false
	}
	s.sessionMu.Lock()
	expected := s.adminCSRF[session.Value]
	s.sessionMu.Unlock()
	provided := strings.TrimSpace(r.Header.Get("X-Multidex-CSRF"))
	return expected != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// adminSessionValid reports whether id was issued by newAdminSession and has
// neither expired nor been revoked.
func (s *Server) adminSessionValid(id string) bool {
	now := time.Now()
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	issuedAt, ok := s.adminSessions[id]
	if !ok {
		return false
	}
	if now.Sub(issuedAt) > adminSessionTTL {
		delete(s.adminSessions, id)
		delete(s.adminCSRF, id)
		return false
	}
	return true
}

// adminClientRateKey names the client a failed admin sign-in is counted for; only
// a local reverse proxy may name it, by the X-Forwarded-For address it appended.
func adminClientRateKey(r *http.Request) string {
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return host
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return host
	}
	entries := strings.Split(values[len(values)-1], ",")
	if client := strings.TrimSpace(entries[len(entries)-1]); net.ParseIP(client) != nil {
		return client
	}
	return host
}

func (s *Server) adminLoginRateLimited(r *http.Request) bool {
	key := adminClientRateKey(r)
	now := time.Now()
	cutoff := now.Add(-adminLoginFailWindow)
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if len(s.adminAuthFails) == 0 {
		return false
	}
	times := s.adminAuthFails[key]
	kept := times[:0]
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(s.adminAuthFails, key)
		return false
	}
	s.adminAuthFails[key] = kept
	return len(kept) >= adminLoginFailLimit
}

func (s *Server) recordAdminLoginFailure(r *http.Request) {
	key := adminClientRateKey(r)
	now := time.Now()
	cutoff := now.Add(-adminLoginFailWindow)
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if s.adminAuthFails == nil {
		s.adminAuthFails = map[string][]time.Time{}
	}
	if len(s.adminAuthFails) >= adminLoginFailMaxKeys {
		for k, list := range s.adminAuthFails {
			if len(list) == 0 || !list[len(list)-1].After(cutoff) {
				delete(s.adminAuthFails, k)
			}
		}
		if _, exists := s.adminAuthFails[key]; !exists {
			for len(s.adminAuthFails) >= adminLoginFailMaxKeys {
				var oldestKey string
				var oldestTime time.Time
				first := true
				for k, list := range s.adminAuthFails {
					ts := time.Time{}
					if len(list) > 0 {
						ts = list[len(list)-1]
					}
					if first || ts.Before(oldestTime) {
						oldestKey = k
						oldestTime = ts
						first = false
					}
				}
				if oldestKey == "" {
					break
				}
				delete(s.adminAuthFails, oldestKey)
			}
		}
	}
	times := s.adminAuthFails[key]
	kept := times[:0]
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.adminAuthFails[key] = append(kept, now)
}

func (s *Server) clearAdminLoginFailures(r *http.Request) {
	key := adminClientRateKey(r)
	s.sessionMu.Lock()
	delete(s.adminAuthFails, key)
	s.sessionMu.Unlock()
}

// revokeAdminSession forgets one issued session id.
func (s *Server) revokeAdminSession(id string) {
	s.sessionMu.Lock()
	delete(s.adminSessions, id)
	delete(s.adminCSRF, id)
	s.sessionMu.Unlock()
}

func adminTokenEqual(provided, expected string) bool {
	p := []byte(strings.TrimSpace(provided))
	e := []byte(expected)
	return len(p) == len(e) && subtle.ConstantTimeCompare(p, e) == 1
}

// requestScheme returns the effective client-facing scheme ("http" or "https"),
// honoring the tunnel/proxy X-Forwarded-Proto (first hop, case-insensitive) so
// Secure cookies work behind an https tunnel that terminates TLS in front of
// the plain-http local listener.
func requestScheme(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-Proto"); fwd != "" {
		first, _, _ := strings.Cut(fwd, ",")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "https":
			return "https"
		case "http":
			return "http"
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// ── /api/v1/auth/session ────────────────────────────────────────────────────────

// handleGetAuthSession tells the webapp whether this request needs the admin
// token and whether it already has valid credentials, so the UI can decide to
// show the unlock prompt. The route is public: it reveals only what probing
// any protected endpoint would reveal through its status code.
func (s *Server) handleGetAuthSession(w http.ResponseWriter, r *http.Request) {
	// required mirrors what the request gate actually does, so an open-mode LAN
	// client is told "nothing required" rather than being shown a prompt that
	// unlocks nothing.
	required := s.clientNeedsAdminToken(r)
	jsonOK(w, map[string]interface{}{
		"required":      required,
		"authenticated": !required || s.remoteAuthorized(r),
		"configured":    s.adminToken != "",
	})
}

// handlePostAuthSession exchanges the admin token for a browser session
// cookie carrying a fresh random session id. EventSource and top-level module
// navigations cannot carry an Authorization header, so browsers authenticate
// once here and the cookie covers every subsequent request.
func (s *Server) handlePostAuthSession(w http.ResponseWriter, r *http.Request) {
	const maxAuthSessionBody = 4 << 10
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthSessionBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Token string `json:"token"`
	}
	if err := decoder.Decode(&body); err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		jsonErr(w, err.Error(), status)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = errors.New("request body must contain exactly one JSON object")
		}
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		jsonErr(w, err.Error(), status)
		return
	}
	if s.adminToken == "" {
		jsonErr(w, "remote access is disabled: start Multidex with MULTIDEX_ADMIN_TOKEN set", http.StatusUnauthorized)
		return
	}
	if s.adminLoginRateLimited(r) {
		jsonErr(w, "too many failed authentication attempts; try again shortly", http.StatusTooManyRequests)
		return
	}
	if !adminTokenEqual(body.Token, s.adminToken) {
		s.recordAdminLoginFailure(r)
		jsonErr(w, "invalid admin token", http.StatusUnauthorized)
		return
	}
	s.clearAdminLoginFailures(r)
	if oldCookie, err := r.Cookie(adminSessionCookie); err == nil && oldCookie.Value != "" {
		s.revokeAdminSession(oldCookie.Value)
	}
	id, err := s.newAdminSession()
	if err != nil {
		jsonErr(w, "issue session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	csrf, err := s.setAdminSessionCSRF(id)
	if err != nil {
		s.revokeAdminSession(id)
		jsonErr(w, "issue CSRF token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	secure := requestScheme(r) == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name: adminCSRFCookie, Value: csrf, Path: "/",
		HttpOnly: false, SameSite: http.SameSiteStrictMode,
		Secure: secure,
	})
	jsonOK(w, map[string]string{"status": "ok"})
}

// handleDeleteAuthSession logs the browser session out: the issued session id
// is revoked server-side and the cookie is expired.
func (s *Server) handleDeleteAuthSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(adminSessionCookie); err == nil && c.Value != "" {
		if (requestLooksLikeBrowser(r) || requestFromUntrustedBrowser(r)) && s.adminSessionValid(c.Value) &&
			(requestFromUntrustedBrowser(r) || !s.validAdminSessionCSRF(r)) {
			jsonErr(w, "unsafe browser administration requires an exact-origin CSRF token", http.StatusForbidden)
			return
		}
		s.revokeAdminSession(c.Value)
	}
	secure := requestScheme(r) == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name: adminCSRFCookie, Value: "", Path: "/",
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   -1,
	})
	jsonOK(w, map[string]string{"status": "ok"})
}
