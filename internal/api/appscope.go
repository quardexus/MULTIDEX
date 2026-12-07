// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// App scoping. Desktop app documents use independent a-<hash>.localhost origins
// while the shell is canonicalized to 127.0.0.1. Other authorized shell origins
// use an opaque sandbox and origin-bound capabilities. The iframe policy is
// duplicated by a response CSP in modules.go. The shell mints one random, expiring, signed capability
// for each frame navigation and the backend derives caller identity only from
// it. A capability authorizes the app-scoped data plane, never admin routes.
//
// Referer is retained only as a legacy signal. The security boundary is the
// isolated-origin/capability pair plus a deny-by-default rule for the module
// Host, opaque Origin and cross-site Fetch Metadata. A module therefore cannot
// turn referrer suppression or no-cors mode into shell/CLI authority.

package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/appcontract"
)

// appTokenHeader carries an opaque scoped credential on module API requests.
const appTokenHeader = "X-Multidex-App-Token"

const (
	frameTokenMarker = "frame"
	frameNonceBytes  = 18
	frameTokenTTL    = 4 * time.Hour
	frameTokenIdle   = 30 * time.Minute
	moduleHostSuffix = ".localhost"
)

type frameCapability struct {
	App         string
	Binding     string
	ShellOrigin string
	LocalOrigin bool // true for direct local loopback shells (e.g. localhost, [::1])
	Tunneled    bool // true for authenticated reverse-proxied/tunneled loopback admin frames
	Generation  uint64
	Minted      uint64 // mint order, kept across renewal
	Expires     time.Time
	LastUsed    time.Time
}

// newAppIdentitySecret returns the per-process key that signs app tokens.
// A process that cannot read entropy gets an empty secret, which makes every
// token check fail closed rather than accept unsigned identities.
func newAppIdentitySecret() []byte {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil
	}
	return secret
}

// AppToken mints the identity token for one installed app. The secret is
// per process, so tokens never outlive the run that issued them — app
// documents are served fresh and carry the current one.
func (s *Server) AppToken(name string) string {
	if len(s.appSecret) == 0 || !moduleNameRe.MatchString(name) {
		return ""
	}
	mac := hmac.New(sha256.New, s.appSecret)
	mac.Write([]byte(name))
	return name + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// FrameToken mints a unique capability for one module frame navigation. The
// random nonce prevents two frames of the same app from sharing a bearer
// value; the process-local MAC makes the app name backend-authoritative.
func (s *Server) FrameToken(name string) string {
	return s.frameTokenUntilBinding(name, "", time.Now().Add(frameTokenTTL))
}

func (s *Server) frameTokenUntil(name string, expires time.Time) string {
	return s.frameTokenUntilBinding(name, "", expires)
}

func (s *Server) frameTokenUntilBinding(name, binding string, expires time.Time) string {
	return s.frameTokenUntilBindingOrigin(name, binding, "", expires)
}

func (s *Server) frameTokenUntilBindingOrigin(name, binding, origin string, expires time.Time) string {
	token, _ := s.mintFrameToken(name, binding, origin, expires, false)
	return token
}

// mintFrameToken issues one frame capability. Unless the module may run in
// several windows, the new frame replaces the module's other frames. With
// ifUnowned it refuses instead (owned) while another frame is still live, so
// an automatic recovery never takes a module from a window that uses it.
func (s *Server) mintFrameToken(name, binding, origin string, expires time.Time, ifUnowned bool) (string, bool) {
	return s.mintFrameTokenScoped(name, binding, origin, false, false, expires, ifUnowned)
}

func (s *Server) mintFrameTokenScoped(name, binding, origin string, localOrigin, tunneled bool, expires time.Time, ifUnowned bool) (string, bool) {
	if len(s.appSecret) == 0 || !moduleNameRe.MatchString(name) {
		return "", false
	}
	nonce := make([]byte, frameNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return "", false
	}
	encodedNonce := base64.RawURLEncoding.EncodeToString(nonce)
	expires = expires.Truncate(time.Second)
	expiry := strconv.FormatInt(expires.Unix(), 10)
	now := time.Now()
	s.frameMu.Lock()
	if s.frameTokens == nil {
		s.frameTokens = make(map[string]frameCapability)
	}
	if s.frameGenerations == nil {
		s.frameGenerations = make(map[string]uint64)
	}
	multiple := s.multipleFrameWindowsLocked(name)
	if ifUnowned && !multiple && s.frameOwnedLocked(name, now) {
		s.frameMu.Unlock()
		return "", true
	}
	// One app UI has one current backend-owned frame generation. Minting a
	// replacement invalidates the old frame before the new URL is returned, so
	// stale pages cannot consume inbox work or submit results for the new page.
	// Frames of a module allowed in several windows share the generation.
	if !multiple || s.frameGenerations[name] == 0 {
		s.frameGenerations[name]++
	}
	generation := s.frameGenerations[name]
	var replaced []string
	if !multiple {
		for token, capability := range s.frameTokens {
			if capability.App == name {
				s.retireFrameSessionLocked(name, frameSessionID(token), frameSuperseded, now)
				replaced = append(replaced, frameSessionID(token))
				delete(s.frameTokens, token)
			}
		}
	}
	generationText := strconv.FormatUint(generation, 10)
	mac := hmac.New(sha256.New, s.appSecret)
	mac.Write([]byte("frame\x00"))
	mac.Write([]byte(name))
	mac.Write([]byte{0})
	mac.Write([]byte(expiry))
	mac.Write([]byte{0})
	mac.Write([]byte(generationText))
	mac.Write([]byte{0})
	mac.Write([]byte(encodedNonce))
	token := name + "." + frameTokenMarker + "." + expiry + "." + generationText + "." + encodedNonce + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	minted := s.nextFrameMintLocked()
	s.frameTokens[token] = frameCapability{
		App: name, Binding: binding, ShellOrigin: origin,
		LocalOrigin: localOrigin, Tunneled: tunneled,
		Generation: generation,
		Minted:     minted, Expires: expires, LastUsed: now,
	}
	// Mint and readiness invalidation are one generation transition. Holding
	// frameMu across the registry clear prevents an older concurrent mint from
	// clearing a newer frame after that newer document has registered handlers.
	if s.appRegistry != nil && !multiple {
		s.appRegistry.ClearFrameReady(name)
	}
	s.frameMu.Unlock()
	for _, session := range replaced {
		s.releaseFrameInboxClaims(name, session)
	}
	if !multiple {
		s.publishFrameTaken(name, frameSessionID(token), minted)
	}
	return token, false
}

// BusToken binds the credential accepted by one native callee to one process
// generation. A domain separator prevents app identity tokens from being
// reused as native bus credentials.
func (s *Server) BusToken(name string, generation uint64) string {
	if len(s.appSecret) == 0 || !moduleNameRe.MatchString(name) || generation == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, s.appSecret)
	mac.Write([]byte("bus\x00"))
	mac.Write([]byte(name))
	mac.Write([]byte{0})
	mac.Write([]byte(strconv.FormatUint(generation, 10)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) currentBusToken(name string) string {
	s.busTokenMu.RLock()
	defer s.busTokenMu.RUnlock()
	return s.busTokens[name]
}

// appFromToken returns the app a token authorizes, or "" when the token is
// absent, malformed or forged.
func (s *Server) appFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) == 6 && parts[1] == frameTokenMarker {
		return s.appFromFrameToken(token)
	}
	if len(parts) != 2 || !moduleNameRe.MatchString(parts[0]) {
		return ""
	}
	expected := s.AppToken(parts[0])
	if expected == "" || !hmac.Equal([]byte(token), []byte(expected)) {
		return ""
	}
	return parts[0]
}

// appFromFrameToken accepts only the random, domain-separated frame format.
// Keeping this stricter helper separate lets HTML injection reject the stable
// native-process token even though both credentials address the same scoped
// API surface.
func (s *Server) appFromFrameToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 6 || parts[1] != frameTokenMarker || !moduleNameRe.MatchString(parts[0]) {
		return ""
	}
	expires, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return ""
	}
	generation, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil || generation == 0 {
		return ""
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil || len(nonce) != frameNonceBytes {
		return ""
	}
	mac := hmac.New(sha256.New, s.appSecret)
	mac.Write([]byte("frame\x00"))
	mac.Write([]byte(parts[0]))
	mac.Write([]byte{0})
	mac.Write([]byte(parts[2]))
	mac.Write([]byte{0})
	mac.Write([]byte(parts[3]))
	mac.Write([]byte{0})
	mac.Write([]byte(parts[4]))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[5]), []byte(expected)) {
		return ""
	}
	now := time.Now()
	s.frameMu.Lock()
	capability, ok := s.frameTokens[token]
	if !ok || capability.App != parts[0] || capability.Generation != generation ||
		s.frameGenerations[parts[0]] != generation {
		s.frameMu.Unlock()
		return ""
	}
	if expires <= now.Unix() || !now.Before(capability.Expires) || now.Sub(capability.LastUsed) > frameTokenIdle {
		s.clearFrameReadyLocked(token, capability)
		s.frameMu.Unlock()
		return ""
	}
	capability.LastUsed = now
	s.frameTokens[token] = capability
	if s.appRegistry != nil {
		s.appRegistry.TouchFrameReadySession(capability.App, frameSessionID(token), frameValidUntil(capability))
	}
	s.frameMu.Unlock()
	if capability.Binding != "" {
		binding, err := s.moduleRevisionBinding(parts[0])
		if err != nil || !hmac.Equal([]byte(binding), []byte(capability.Binding)) {
			s.retireFrameToken(token, frameRevision)
			return ""
		}
	}
	return parts[0]
}

func (s *Server) revokeFrameToken(token string) {
	s.retireFrameToken(token, "")
}

// retireFrameToken revokes one credential. A reason is remembered for the
// session so that a later renewal learns why its frame stopped.
func (s *Server) retireFrameToken(token, reason string) {
	s.frameMu.Lock()
	capability, ok := s.frameTokens[token]
	if ok {
		s.clearFrameReadyLocked(token, capability)
		if reason != "" {
			s.retireFrameSessionLocked(capability.App, frameSessionID(token), reason, time.Now())
		}
	}
	delete(s.frameTokens, token)
	s.frameMu.Unlock()
	if ok {
		s.releaseFrameInboxClaims(capability.App, frameSessionID(token))
	}
}

// commitCurrentFrameToken linearizes a token-bound state mutation with frame
// minting and revocation. Callers must authenticate the complete request first;
// membership in frameTokens then supplies the final generation check at commit.
func (s *Server) commitCurrentFrameToken(token, expectedApp string, commit func(session string, validUntil time.Time)) bool {
	session := frameSessionID(token)
	if session == "" || expectedApp == "" || commit == nil {
		return false
	}
	now := time.Now()
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	capability, ok := s.frameTokens[token]
	if !ok || capability.App != expectedApp || capability.Generation != s.frameGenerations[expectedApp] {
		return false
	}
	if !now.Before(capability.Expires) || now.Sub(capability.LastUsed) > frameTokenIdle {
		s.clearFrameReadyLocked(token, capability)
		return false
	}
	commit(session, frameValidUntil(capability))
	return true
}

func (s *Server) revokeFrameTokens(name string) {
	s.frameMu.Lock()
	if s.frameGenerations == nil {
		s.frameGenerations = make(map[string]uint64)
	}
	s.frameGenerations[name]++
	var revoked []string
	for token, capability := range s.frameTokens {
		if capability.App == name {
			revoked = append(revoked, frameSessionID(token))
			delete(s.frameTokens, token)
		}
	}
	// Clear readiness under frameMu alongside generation increment so a
	// concurrent mintFrameToken + ready registration cannot have its new
	// readiness wiped by an unlock-then-clear race, and callers like
	// handleSelfRestart cannot leave stale frame readiness behind.
	if s.appRegistry != nil {
		s.appRegistry.ClearFrameReady(name)
	}
	s.frameMu.Unlock()
	for _, session := range revoked {
		s.releaseFrameInboxClaims(name, session)
	}
}

// frameSessionID is a non-authorizing revocation handle returned only to the
// trusted shell. It names one exact generation/nonce without exposing a token
// that can call app APIs. A delayed close for an old iframe therefore cannot
// revoke a newer frame opened under the same app alias.
func frameSessionID(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 6 || parts[1] != frameTokenMarker {
		return ""
	}
	if _, err := strconv.ParseUint(parts[3], 10, 64); err != nil {
		return ""
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil || len(nonce) != frameNonceBytes {
		return ""
	}
	return parts[3] + "." + parts[4]
}

func validFrameSessionID(session string) bool {
	parts := strings.Split(session, ".")
	if len(parts) != 2 {
		return false
	}
	if generation, err := strconv.ParseUint(parts[0], 10, 64); err != nil || generation == 0 {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && len(nonce) == frameNonceBytes
}

func (s *Server) revokeFrameSession(name, session string) bool {
	if !moduleNameRe.MatchString(name) || !validFrameSessionID(session) {
		return false
	}
	s.frameMu.Lock()
	for token, capability := range s.frameTokens {
		if capability.App != name || frameSessionID(token) != session ||
			capability.Generation != s.frameGenerations[name] {
			continue
		}
		delete(s.frameTokens, token)
		// Closing one of several windows leaves the module's other frames live.
		if !s.multipleFrameWindowsLocked(name) {
			s.frameGenerations[name]++
		}
		s.frameMu.Unlock()
		s.releaseFrameInboxClaims(name, session)
		return true
	}
	s.frameMu.Unlock()
	return false
}

// activeFrameTokenForApp returns the module's live frame credential. A module
// open in several windows has several; the most recently used one serves.
func (s *Server) activeFrameTokenForApp(name string) string {
	now := time.Now()
	s.frameMu.Lock()
	var activeToken string
	var active frameCapability
	for token, capability := range s.frameTokens {
		if capability.App != name || capability.Generation != s.frameGenerations[name] {
			continue
		}
		if !now.Before(capability.Expires) || now.Sub(capability.LastUsed) > frameTokenIdle {
			s.clearFrameReadyLocked(token, capability)
			continue
		}
		if activeToken == "" || capability.LastUsed.After(active.LastUsed) {
			activeToken, active = token, capability
		}
	}
	if activeToken == "" {
		s.frameMu.Unlock()
		return ""
	}
	active.LastUsed = now
	s.frameTokens[activeToken] = active
	s.frameMu.Unlock()
	if active.Binding != "" {
		binding, err := s.moduleRevisionBinding(name)
		if err != nil || !hmac.Equal([]byte(binding), []byte(active.Binding)) {
			s.retireFrameToken(activeToken, frameRevision)
			return ""
		}
	}
	return activeToken
}

func frameValidUntil(capability frameCapability) time.Time {
	until := capability.LastUsed.Add(frameTokenIdle)
	if capability.Expires.Before(until) {
		return capability.Expires
	}
	return until
}

// Called with frameMu held and only for a token still in frameTokens. A
// replaced bearer of the same document must never clear its successor's ready.
func (s *Server) clearFrameReadyLocked(token string, capability frameCapability) {
	if capability.Generation == s.frameGenerations[capability.App] && s.appRegistry != nil {
		s.appRegistry.ClearFrameReadySession(capability.App, frameSessionID(token))
	}
}

// Renewal is a trusted-parent operation, not authorization by an expired
// bearer. Retaining one expired current record permits sleep recovery; close,
// replacement and revision changes still retire it. Repeated requests return
// the current bearer, so a lost response does not rotate a second credential.
func (s *Server) renewFrameSession(name, session, binding string) string {
	return s.renewFrameSessionOrigin(name, session, binding, "")
}

func (s *Server) renewFrameSessionOrigin(name, session, binding, origin string) string {
	token, _ := s.renewFrameSessionReason(name, session, binding, origin)
	return token
}

// renewFrameSessionReason also says why a session cannot be renewed:
// superseded (another window holds the module), revision, origin, or unknown
// (the host never saw it or forgot it, for example after a restart).
func (s *Server) renewFrameSessionReason(name, session, binding, origin string) (string, string) {
	now := time.Now()
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	for token, capability := range s.frameTokens {
		if capability.App != name || frameSessionID(token) != session ||
			capability.Generation != s.frameGenerations[name] {
			continue
		}
		if capability.Binding != binding {
			return "", frameRevision
		}
		if !sameFrameShellOrigin(capability.ShellOrigin, origin) {
			return "", frameOrigin
		}
		if now.Add(time.Minute).Before(capability.Expires) && now.Sub(capability.LastUsed) <= frameTokenIdle {
			capability.LastUsed = now
			s.frameTokens[token] = capability
			if s.appRegistry != nil {
				s.appRegistry.TouchFrameReadySession(name, session, frameValidUntil(capability))
			}
			return token, ""
		}
		parts := strings.Split(token, ".")
		parts[2] = strconv.FormatInt(now.Add(frameTokenTTL).Unix(), 10)
		mac := hmac.New(sha256.New, s.appSecret)
		mac.Write([]byte("frame\x00" + name + "\x00" + parts[2] + "\x00" + parts[3] + "\x00" + parts[4]))
		parts[5] = base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		fresh := strings.Join(parts, ".")
		s.clearFrameReadyLocked(token, capability)
		delete(s.frameTokens, token)
		capability.Expires = time.Unix(now.Add(frameTokenTTL).Unix(), 0)
		capability.LastUsed = now
		s.frameTokens[fresh] = capability
		return fresh, ""
	}
	if reason := s.frameRetirementLocked(name, session, now); reason != "" {
		return "", reason
	}
	return "", frameUnknown
}

func (s *Server) activeFrameForApp(name string) bool {
	return s.activeFrameTokenForApp(name) != ""
}

// isSelfRoute reports the scoped namespace an app is allowed to use. The
// exact-match arm keeps a sibling route like /api/selfcheck out of it.
func isSelfRoute(path string) bool {
	return path == "/api/v1/self" || strings.HasPrefix(path, "/api/v1/self/")
}

func isAppBusRoute(method, path string) bool {
	switch {
	case method == http.MethodPost && (path == "/api/v1/bus/call" || path == "/api/v1/bus/emit" || path == "/api/v1/bus/ready" || path == "/api/v1/bus/inbox/ack"):
		return true
	case method == http.MethodDelete && path == "/api/v1/bus/ready":
		return true
	case method == http.MethodGet && (path == "/api/v1/bus/registry" || path == "/api/v1/bus/stream" || path == "/api/v1/bus/inbox"):
		return true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/bus/results/"):
		return strings.TrimPrefix(path, "/api/v1/bus/results/") != ""
	default:
		return false
	}
}

func isAppCapabilityRoute(method, path string) bool {
	if isUILanguagesRoute(method, path) {
		return true
	}
	if isAgentCatalogRoute(method, path) {
		return true
	}
	if isAgentInstanceRoute(method, path) {
		return true
	}
	if isSelfRoute(path) {
		switch {
		case method == http.MethodGet && path == "/api/v1/self":
			return true
		case method == http.MethodDelete && path == "/api/v1/self/frame":
			return true
		case method == http.MethodPost && path == "/api/v1/self/restart":
			return true
		case method == http.MethodPost && strings.HasPrefix(path, "/api/v1/self/versions/") && strings.HasSuffix(path, "/activate"):
			version := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/self/versions/"), "/activate")
			return moduleVersionRe.MatchString(version)
		default:
			return false
		}
	}
	if strings.HasPrefix(path, "/api/v1/bus/") {
		return isAppBusRoute(method, path)
	}
	if strings.HasPrefix(path, "/api/v1/providers/") {
		return providerInferenceRoute(method, path)
	}
	if strings.HasPrefix(path, "/modules/") {
		return moduleNameFromScopedPath(path) != "" && (method == http.MethodGet || method == http.MethodHead)
	}
	if strings.HasPrefix(path, "/v1/") {
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			return moduleNameFromScopedPath(path) != ""
		}
	}
	return false
}

// isReservedPlatformModuleName lists platform & embedded-Dexus control-plane
// route aliases that no installable module may ever claim.
func isReservedPlatformModuleName(name string) bool {
	return appcontract.IsReservedAppName(name)
}

func sameFrameShellOrigin(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	pa, errA := url.Parse(a)
	pb, errB := url.Parse(b)
	if errA != nil || errB != nil || pa.User != nil || pb.User != nil ||
		pa.Path != "" || pb.Path != "" || pa.RawQuery != "" || pb.RawQuery != "" ||
		pa.Fragment != "" || pb.Fragment != "" {
		return false
	}
	if !strings.EqualFold(pa.Scheme, pb.Scheme) {
		return false
	}
	return strings.EqualFold(canonicalHostPort(pa.Host, pa.Scheme), canonicalHostPort(pb.Host, pb.Scheme))
}

func canonicalHostPort(hostPort, scheme string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(hostPort))
	if err != nil {
		host = strings.Trim(strings.TrimSpace(hostPort), "[]")
		if strings.EqualFold(scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(strings.Trim(host, "[]")), port)
}

func moduleNameFromScopedPath(path string) string {
	for _, prefix := range []string{"/modules/", "/v1/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		name := strings.TrimPrefix(path, prefix)
		if cut := strings.IndexByte(name, '/'); cut >= 0 {
			name = name[:cut]
		}
		if moduleNameRe.MatchString(name) && !isReservedPlatformModuleName(name) {
			return name
		}
	}
	return ""
}

func appOwnsScopedModuleRoute(app, method, path string) bool {
	if moduleNameFromScopedPath(path) != app {
		return false
	}
	if strings.HasPrefix(path, "/modules/") {
		return method == http.MethodGet || method == http.MethodHead
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// requestAppDocument names the installed app whose document issued this
// request, or "" for the shell's own pages and non-browser callers. Browsers
// send the full same-origin URL as Referer, and app frames are always served
// under /modules/<name>/ (web apps) or /v1/<name>/ (proxied native apps).
func requestAppDocument(r *http.Request) string {
	referer := r.Header.Get("Referer")
	if referer == "" {
		return ""
	}
	parsed, err := url.Parse(referer)
	if err != nil {
		return ""
	}
	for _, prefix := range []string{"/modules/", "/v1/"} {
		if !strings.HasPrefix(parsed.Path, prefix) {
			continue
		}
		name := strings.TrimPrefix(parsed.Path, prefix)
		if cut := strings.IndexByte(name, '/'); cut >= 0 {
			name = name[:cut]
		}
		if decoded, err := url.PathUnescape(name); err == nil {
			name = decoded
		}
		if moduleNameRe.MatchString(name) {
			return name
		}
	}
	return ""
}

// requestFromUntrustedBrowser reports requests a module's opaque document can
// initiate even after it suppresses Referer. Normal curl/CLI clients send none
// of these browser-owned headers and retain the existing local admin API.
func requestFromUntrustedBrowser(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if strings.EqualFold(origin, "null") {
		return true
	}
	if origin != "" && !requestOriginMatches(r, origin) {
		return true
	}
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site == "cross-site" || site == "same-site" {
		return true
	}
	if requestUsesModuleHost(r) && requestLooksLikeBrowser(r) {
		return true
	}
	if requestAppDocument(r) != "" {
		return true
	}
	// Older embedded engines may omit Fetch Metadata. A browser-looking API
	// request must still prove the exact shell origin with Origin, Referer, or
	// an explicit same-origin marker; otherwise a no-referrer installed frame
	// could navigate/no-cors GET privileged loopback endpoints. Headerless CLI
	// clients do not carry a browser user-agent and retain their contract.
	if requestLooksLikeBrowser(r) && (strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/modules/")) {
		if origin != "" && requestOriginMatches(r, origin) {
			return false
		}
		if referer := strings.TrimSpace(r.Referer()); referer != "" && requestOriginMatches(r, referer) {
			return false
		}
		if site == "same-origin" {
			return false
		}
		return true
	}
	// Unsafe browser requests have to prove their exact origin. This closes
	// sibling-subdomain and older-WebView CSRF even when Fetch Metadata is
	// omitted. Headerless non-browser clients retain the local CLI contract.
	if requestLooksLikeBrowser(r) && !methodIsSafe(r.Method) {
		if origin != "" {
			return !requestOriginMatches(r, origin)
		}
		referer := strings.TrimSpace(r.Referer())
		return referer == "" || !requestOriginMatches(r, referer)
	}
	return false
}

func requestHostname(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

func requestUsesModuleHost(r *http.Request) bool {
	host := requestHostname(r)
	if !strings.HasPrefix(host, "a-") || !strings.HasSuffix(host, moduleHostSuffix) {
		return false
	}
	digest := strings.TrimSuffix(strings.TrimPrefix(host, "a-"), moduleHostSuffix)
	if len(digest) != 32 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func requestUsesLegacyLocalhost(r *http.Request) bool {
	return requestHostname(r) == "localhost"
}

func methodIsSafe(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func requestOriginMatches(r *http.Request, raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		return false
	}
	want, err := url.Parse(requestScheme(r) + "://" + strings.TrimSpace(r.Host))
	if err != nil {
		return false
	}
	canonicalPort := func(scheme, port string) string {
		if (strings.EqualFold(scheme, "http") && port == "80") ||
			(strings.EqualFold(scheme, "https") && port == "443") {
			return ""
		}
		return port
	}
	return strings.EqualFold(parsed.Scheme, want.Scheme) &&
		strings.EqualFold(parsed.Hostname(), want.Hostname()) &&
		canonicalPort(parsed.Scheme, parsed.Port()) == canonicalPort(want.Scheme, want.Port())
}

func moduleHostForApp(name string) string {
	return moduleHostForLineage(name, "test-fallback")
}

func moduleHostForLineage(name, lineage string) string {
	if !moduleNameRe.MatchString(name) {
		return ""
	}
	// v3 includes a persisted per-install lineage. It evacuates legacy shared
	// origins once, stays stable for same-publisher updates/restarts, and rotates
	// on uninstall or publisher takeover so alias reuse cannot inherit storage.
	digest := sha256.Sum256([]byte("multidex-module-origin-v3-lineage\x00" + name + "\x00" + lineage))
	return "a-" + hex.EncodeToString(digest[:16]) + moduleHostSuffix
}

func (s *Server) moduleHostForApp(name string) string {
	if s.moduleLineages == nil {
		return moduleHostForApp(name)
	}
	lineage, ok := s.moduleLineages.originID(name)
	if !ok {
		return ""
	}
	return moduleHostForLineage(name, lineage)
}

func (s *Server) requestUsesAppModuleHost(r *http.Request, app string) bool {
	return requestHostname(r) == s.moduleHostForApp(app)
}

func (s *Server) directAppModuleHost(r *http.Request, app string) bool {
	return requestScheme(r) == "http" && requestIsLoopback(r) && !requestIsForwarded(r) &&
		s.requestUsesAppModuleHost(r, app)
}

func requestLooksLikeBrowser(r *http.Request) bool {
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" ||
		r.Header.Get("Sec-Fetch-Mode") != "" || r.Header.Get("Sec-Fetch-Dest") != "" || r.Referer() != "" {
		return true
	}
	userAgent := strings.ToLower(r.UserAgent())
	return strings.Contains(userAgent, "mozilla/") || strings.Contains(userAgent, "applewebkit/") ||
		strings.Contains(userAgent, "chrome/")
}

// canonicalShellRedirectURL reserves localhost for installed modules. A user
// who manually opens the desktop listener through localhost is moved to the
// fixed 127.0.0.1 shell origin before any shell JavaScript runs. Headerless
// CLI/API traffic is deliberately untouched.
func canonicalShellRedirectURL(r *http.Request) string {
	if !requestUsesLegacyLocalhost(r) || !requestIsLoopback(r) || requestIsForwarded(r) ||
		requestScheme(r) != "http" || !requestLooksLikeBrowser(r) || !requestWantsDocument(r) ||
		!shellDocumentPath(r.URL.Path) {
		return ""
	}
	_, port, _ := net.SplitHostPort(strings.TrimSpace(r.Host))
	host := "127.0.0.1"
	if port != "" {
		host += ":" + port
	}
	target := *r.URL
	target.Scheme = "http"
	target.Host = host
	return target.String()
}

// shellDocumentRequest identifies the trusted management document itself.
// Installed apps may navigate their own sandboxed frame, so the shell must
// also refuse to render inside that frame after an absolute/relative redirect.
func shellDocumentPath(path string) bool {
	return path == "/" || path == "/index.html" || path == "/module-window.html"
}

func shellDocumentRequest(r *http.Request) bool {
	return requestWantsDocument(r) && shellDocumentPath(r.URL.Path)
}

func setShellDocumentSecurityHeaders(w http.ResponseWriter) {
	// frame-ancestors is the modern boundary; X-Frame-Options keeps older
	// embedded WebViews from turning the same-origin shell into a frame target.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
}

func (s *Server) frameNavigationAuthorized(r *http.Request) bool {
	if !requestWantsDocument(r) || !requestLooksLikeBrowser(r) {
		return false
	}
	name := moduleNameFromScopedPath(r.URL.Path)
	return name != "" && s.directAppModuleHost(r, name) &&
		s.appFromFrameToken(r.URL.Query().Get(frameCapabilityQuery)) == name
}

func (s *Server) sameOriginFrameReloadAuthorized(r *http.Request) bool {
	if !requestWantsDocument(r) || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return false
	}
	name := moduleNameFromScopedPath(r.URL.Path)
	return name != "" && s.directAppModuleHost(r, name) && s.activeFrameForApp(name)
}

func providerInferenceRoute(method, path string) bool {
	if method != http.MethodPost || !strings.HasPrefix(path, "/api/v1/providers/") {
		return false
	}
	rest := strings.TrimPrefix(path, "/api/v1/providers/")
	cut := strings.IndexByte(rest, '/')
	if cut <= 0 || cut == len(rest)-1 {
		return false
	}
	operation := rest[cut:]
	switch operation {
	case "/chat/completions", "/responses", "/v1/chat/completions", "/v1/responses",
		"/v1/messages", "/api/chat", "/api/generate":
		return true
	default:
		return false
	}
}

func (s *Server) credentialAppForRequest(r *http.Request) string {
	token := r.Header.Get(appTokenHeader)
	if token == "" {
		return ""
	}
	parts := strings.Split(token, ".")
	if len(parts) == 6 && parts[1] == frameTokenMarker {
		if !requestLooksLikeBrowser(r) {
			return ""
		}
		return s.appFromFrameRequest(r, token)
	}
	// Stable process tokens are intentionally non-browser credentials. Native
	// module processes can call their scoped API, but an installed document
	// cannot replay one on either the shell or module origin.
	if requestLooksLikeBrowser(r) || !requestTrustedLocal(r) {
		return ""
	}
	return s.appFromToken(token)
}

func (s *Server) moduleHostOwnRead(r *http.Request) bool {
	app := moduleNameFromScopedPath(r.URL.Path)
	if app == "" || !s.directAppModuleHost(r, app) ||
		(r.Method != http.MethodGet && r.Method != http.MethodHead) || requestWantsDocument(r) {
		return false
	}
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site != "" && site != "same-origin" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !requestOriginMatches(r, origin) {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		if !requestOriginMatches(r, r.Header.Get("Origin")) {
			return false
		}
	}
	return s.activeFrameForApp(app)
}

func requestedCORSHeadersAllowed(raw string) bool {
	for _, value := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(value))
		if name == "" || name == strings.ToLower(appTokenHeader) || name == "content-type" {
			continue
		}
		return false
	}
	return true
}

func setAppCapabilityCORS(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Origin")), "null") {
		w.Header().Set("Access-Control-Allow-Origin", "null")
		w.Header().Add("Vary", "Origin")
	}
}

// serveAppCapabilityPreflight permits the opaque frame to send its capability
// header, but only toward routes that the actual credential can authorize.
// A preflight never proves identity; the following request still must carry a
// valid token and pass appScopeVerdict.
func serveAppCapabilityPreflight(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodOptions ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Origin")), "null") {
		return false
	}
	method := strings.ToUpper(strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")))
	if !isAppCapabilityRoute(method, r.URL.Path) ||
		!requestedCORSHeadersAllowed(r.Header.Get("Access-Control-Request-Headers")) {
		http.Error(w, "opaque module frames may preflight only scoped capability routes", http.StatusForbidden)
		return true
	}
	setAppCapabilityCORS(w, r)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, "+appTokenHeader)
	w.Header().Set("Access-Control-Allow-Methods", method)
	w.Header().Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return true
}

// appScopeVerdict decides whether a request may proceed. It returns 0 to let
// it through, or an HTTP status and message to reject it with.
func (s *Server) appScopeVerdict(r *http.Request) (int, string) {
	path := r.URL.Path
	token := r.Header.Get(appTokenHeader)
	credentialApp := s.credentialAppForRequest(r)
	if moduleNameFromScopedPath(path) != "" && requestIsModuleServiceWorker(r) {
		return http.StatusForbidden, "persistent service workers are disabled for installed apps"
	}

	if isSelfRoute(path) {
		if credentialApp == "" {
			return http.StatusUnauthorized, "a valid app identity token is required for /api/v1/self"
		}
		if !isAppCapabilityRoute(r.Method, path) {
			return http.StatusForbidden, "this self-service operation is not available to app credentials"
		}
		return 0, ""
	}
	if strings.HasPrefix(path, "/api/v1/bus/") && token != "" {
		if credentialApp == "" {
			return http.StatusUnauthorized, "a valid app identity token is required for app bus routes"
		}
		if !isAppBusRoute(r.Method, path) {
			return http.StatusForbidden, "this bus route is not available to app credentials"
		}
		return 0, ""
	}
	if path == agentInstancesPath || strings.HasPrefix(path, agentInstancesPath+"/") {
		if token != "" {
			if credentialApp == "" {
				return http.StatusUnauthorized, "a valid app identity token is required for agent instances"
			}
			if !isAgentInstanceRoute(r.Method, path) {
				return http.StatusForbidden, "this agent operation is not available through the instance API"
			}
			return 0, ""
		}
		if requestFromUntrustedBrowser(r) {
			return http.StatusForbidden, "installed apps must present their app identity token for agent instances"
		}
		return 0, ""
	}
	if path == agentCatalogPath || strings.HasPrefix(path, agentCatalogPath+"/") {
		if token != "" {
			if credentialApp == "" {
				return http.StatusUnauthorized, "a valid app identity token is required for the agent catalog"
			}
			if !isAgentCatalogRoute(r.Method, path) {
				return http.StatusForbidden, "only read-only agent catalog operations are available to app credentials"
			}
			return 0, ""
		}
		if requestFromUntrustedBrowser(r) {
			return http.StatusForbidden, "installed apps must present their app identity token for the agent catalog"
		}
		return 0, ""
	}
	if path == uiLanguagesPath || strings.HasPrefix(path, uiLanguagesPath+"/") {
		if token != "" {
			if credentialApp == "" {
				return http.StatusUnauthorized, "a valid app identity token is required for UI languages"
			}
			if !isUILanguagesRoute(r.Method, path) {
				return http.StatusForbidden, "only read-only UI language discovery is available to app credentials"
			}
			return 0, ""
		}
		if requestFromUntrustedBrowser(r) {
			return http.StatusForbidden, "installed apps must present their app identity token for UI languages"
		}
		return 0, ""
	}
	// The provider proxy is the one /v1/ surface modules address with their
	// own identity. Token validity alone is not capability authorization: the
	// resolved app must also pass the same bus policy a providers call would
	// (signed uses declaration, grant or open mode — see Bus.AuthorizeAppTool),
	// keyed on the explicit "infer" write capability of the providers virtual
	// app. This makes declared dependency and user consent checks
	// part of the credential-injection boundary.
	// A module document that withholds its token gets no shell ride-along;
	// tokenless non-module requests keep today's verdicts exactly.
	if strings.HasPrefix(path, "/api/v1/providers/") {
		if token != "" {
			if credentialApp == "" {
				return http.StatusUnauthorized, "a valid app identity token is required for the provider proxy"
			}
			if !providerInferenceRoute(r.Method, path) {
				return http.StatusForbidden, "app credentials may use only approved provider inference operations"
			}
			if s.appBus == nil {
				return http.StatusForbidden, "the app bus policy engine is disabled"
			}
			providerID := providerIDFromProxyPath(path)
			if s.providers == nil || providerID == "" {
				return http.StatusForbidden, "provider-specific authorization is unavailable"
			}
			provider, ok := s.providers.Store().Get(providerID)
			if !ok {
				return http.StatusNotFound, "provider is not configured"
			}
			if denied := s.appBus.AuthorizeAppToolWithScopedGrant(credentialApp, "providers", "infer"); denied != nil {
				return http.StatusForbidden, denied.Message
			}
			if !s.appBus.Grants().Allowed(s.appBus.GrantPrincipal(credentialApp), providerGrantTarget(provider), "infer") {
				s.publishProviderGrantRequired(credentialApp, provider)
				return http.StatusForbidden, "this provider/model requires an explicit provider-specific grant"
			}
			return 0, ""
		}
		if requestFromUntrustedBrowser(r) {
			return http.StatusForbidden, "installed apps must present their app identity token to use the provider proxy"
		}
		return 0, ""
	}
	if token != "" {
		if credentialApp == "" {
			return http.StatusUnauthorized, "a valid app identity token is required for module routes"
		}
		if appOwnsScopedModuleRoute(credentialApp, r.Method, path) {
			return 0, ""
		}
	}
	// An app token is a scoped credential, never an admin one. Refusing it
	// outright (instead of ignoring it) keeps an app from probing which admin
	// routes it might otherwise reach.
	if token != "" {
		return http.StatusForbidden, "an app identity token authorizes only its /api/v1/self and whitelisted /api/v1/bus endpoints"
	}
	if (strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/modules/")) &&
		s.frameNavigationAuthorized(r) {
		return 0, ""
	}
	if s.sameOriginFrameReloadAuthorized(r) {
		return 0, ""
	}
	if s.moduleHostOwnRead(r) {
		return 0, ""
	}
	if requestUsesModuleHost(r) && requestLooksLikeBrowser(r) {
		if methodIsSafe(r.Method) && (path == "/js/sdk/multidex-app.js" || path == "/js/app-runtime-debug.js" || path == "/js/native-selects.js") {
			return 0, ""
		}
		return http.StatusForbidden, "the isolated module origin may access only its own signed data plane"
	}
	if isProfileOAuthCallbackNavigation(r) {
		return 0, ""
	}
	if (strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/modules/")) && requestFromUntrustedBrowser(r) {
		return http.StatusForbidden, "untrusted browser documents must use a scoped app capability"
	}
	return 0, ""
}

// isProfileOAuthCallbackNavigation admits the system browser's cross-site
// top-level redirect back from IAM to Multidex's local loopback OAuth callback.
// Module frames, app tokens, opaque origins, and non-document fetches stay blocked.
func isProfileOAuthCallbackNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/profile/oauth/callback" {
		return false
	}
	if !requestTrustedLocal(r) || requestUsesModuleHost(r) || requestAppDocument(r) != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Origin")), "null") {
		return false
	}
	if dest := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest"))); dest != "" && dest != "document" {
		return false
	}
	if mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode"))); mode != "" && mode != "navigate" {
		return false
	}
	return true
}
