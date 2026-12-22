// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// httpx.go contains small, stateless helpers shared across the api package:
// JSON response writers, path resolution, HTTP fetch/download utilities,
// URL normalization, and product sorting.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/selfupdate"
)

// ── Helpers ───────────────────────────────────────────────────────────────────

func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// jsonStatus writes a JSON body with a non-200 status: the Content-Type must
// be set before WriteHeader or net/http content-sniffs the body as text.
func jsonStatus(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func executableDir() string {
	exe, err := os.Executable()
	if err != nil {
		cwd, _ := os.Getwd()
		return cwd
	}
	return filepath.Dir(exe)
}

func resolveAppPath(baseDir, pathValue string) string {
	if filepath.IsAbs(pathValue) {
		return pathValue
	}
	return filepath.Join(baseDir, pathValue)
}

func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		next.ServeHTTP(w, r)
	})
}

func jsonErr(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// isBlockedIP reports whether an IP must not be reached by a server-side
// fetch of a user-supplied URL. It blocks loopback, link-local (incl. the
// 169.254.169.254 cloud metadata endpoint), unspecified, and multicast
// addresses. RFC1918 private ranges (10/8, 172.16/12, 192.168/16) are
// DELIBERATELY ALLOWED so app-sharing keeps working against LAN peers.
// allowLoopback lifts only the loopback block (dev stands run the store and
// peer instances on 127.0.0.1); all other ranges stay blocked.
func isBlockedIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() { // 127/8, ::1
		return !allowLoopback
	}
	if ip.IsLinkLocalUnicast() || // 169.254/16 (incl. 169.254.169.254), fe80::/10
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() { // 0.0.0.0, ::
		return true
	}
	return false
}

func validateOutboundHost(u *url.URL, allowLoopback bool) error {
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("URL host is required")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip, allowLoopback) {
			return fmt.Errorf("address %s is not allowed", ip)
		}
		return nil
	}
	addrs, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("could not resolve %s", host)
	}
	for _, ip := range addrs {
		if isBlockedIP(ip, allowLoopback) {
			return fmt.Errorf("address %s (%s) is not allowed", host, ip)
		}
	}
	return nil
}

// ssrfCheckRedirect re-validates every redirect target so a redirect cannot be
// used to reach a blocked internal address after the initial check passed.
func ssrfCheckRedirect(allowLoopback bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to non-http(s) scheme %q is not allowed", req.URL.Scheme)
		}
		return validateOutboundHost(req.URL, allowLoopback)
	}
}

func (s *Server) downloadDex(ctx context.Context, downloadURL string) (string, error) {
	return s.downloadDexProgress(ctx, downloadURL, nil)
}

// progressReader counts bytes as they are read and reports them to onProgress,
// throttled so a fast transfer does not flood the event bus. total is the
// advertised Content-Length (-1 when the server does not send one).
type progressReader struct {
	r          io.Reader
	total      int64
	received   int64
	last       time.Time
	onProgress func(received, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.received += int64(n)
		if p.onProgress != nil && (err == io.EOF || time.Since(p.last) >= 150*time.Millisecond) {
			p.last = time.Now()
			p.onProgress(p.received, p.total)
		}
	}
	return n, err
}

// ssrfSafeClient builds an HTTP client that resolves destination hosts at
// connect time, rejects every blocked IP range before opening any socket, and
// dials the validated IP literal directly so DNS rebinding cannot bypass checks.
func ssrfSafeClient(allowLoopback bool, timeout time.Duration) *http.Client {
	transport := publicTransport
	if allowLoopback {
		transport = loopbackTransport
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     transport(),
		CheckRedirect: ssrfCheckRedirect(allowLoopback),
	}
}

// Shared, so that requests to one server reuse their connections.
var (
	publicTransport   = sync.OnceValue(func() *http.Transport { return newSSRFSafeTransport(false) })
	loopbackTransport = sync.OnceValue(func() *http.Transport { return newSSRFSafeTransport(true) })
)

func newSSRFSafeTransport(allowLoopback bool) *http.Transport {
	baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			host = strings.Trim(host, "[]")
			if ip := net.ParseIP(host); ip != nil {
				if isBlockedIP(ip, allowLoopback) {
					return nil, fmt.Errorf("address %s is not allowed", ip)
				}
				return baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve %s: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("could not resolve %s", host)
			}
			allowed := make([]net.IP, 0, len(ips))
			for _, ipAddr := range ips {
				if isBlockedIP(ipAddr.IP, allowLoopback) {
					return nil, fmt.Errorf("address %s (%s) is not allowed", host, ipAddr.IP)
				}
				allowed = append(allowed, ipAddr.IP)
			}
			var lastErr error
			for _, ip := range allowed {
				conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
}

// No limit covers the whole transfer: a large package may take long on a slow link.
var (
	packageHeaderTimeout = 2 * time.Minute
	packageStallLimit    = 2 * time.Minute
)

func packageDownloadClient(allowLoopback bool) *http.Client {
	client := ssrfSafeClient(allowLoopback, 0)
	transport := newSSRFSafeTransport(allowLoopback)
	transport.ResponseHeaderTimeout = packageHeaderTimeout
	transport.DisableKeepAlives = true // nobody reuses this transport
	client.Transport = transport
	return client
}

// downloadDexProgress fetches a .qbox to a temp file, reporting byte progress to
// onProgress (nil to skip). A final call reports the completed byte count.
func (s *Server) downloadDexProgress(ctx context.Context, downloadURL string, onProgress func(received, total int64)) (string, error) {
	allowLoopback := s.cfg.AllowLoopbackStore
	parsed, err := parseHTTPURL(downloadURL)
	if err != nil {
		return "", err
	}
	if err := validateOutboundHost(parsed, allowLoopback); err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := packageDownloadClient(allowLoopback).Do(req)
	if err != nil {
		return "", err
	}
	guard := selfupdate.NewStallGuard(resp.Body, cancel, packageStallLimit)
	defer guard.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("remote returned HTTP %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp("", "multidex-remote-*.qbox")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()

	var body io.Reader = guard
	if onProgress != nil {
		body = &progressReader{r: body, total: resp.ContentLength, onProgress: onProgress}
	}
	n, err := io.Copy(tmp, io.LimitReader(body, maxDexSize+1))
	// Windows cannot remove a file that is still open.
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	// Readers commonly return (0, io.EOF), so progressReader cannot reliably
	// emit its documented final callback from Read itself. Always publish the
	// completed byte count here; the UI then reaches 100% even for a fast
	// transfer whose last data read did not carry io.EOF.
	if onProgress != nil {
		onProgress(n, resp.ContentLength)
	}
	if n > maxDexSize {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("package exceeds %d MB", maxDexSize/(1024*1024))
	}
	return tmpPath, nil
}

// fetchSigned performs a GET and returns the raw body plus response headers, so
// the caller can verify the qsign signature over the exact bytes received.
func fetchSigned(ctx context.Context, requestURL string, allowLoopback bool) ([]byte, http.Header, error) {
	parsed, err := parseHTTPURL(requestURL)
	if err != nil {
		return nil, nil, err
	}
	if err := validateOutboundHost(parsed, allowLoopback); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, nil, err
	}
	client := ssrfSafeClient(allowLoopback, 30*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxHTTPResponseBytes {
		return nil, nil, fmt.Errorf("HTTP response exceeds %d bytes", maxHTTPResponseBytes)
	}
	return body, resp.Header, nil
}

// urlPath returns the path component of a URL — the value a peer signs over.
func urlPath(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	return parsed.Path, nil
}

func fetchJSON(ctx context.Context, requestURL string, out interface{}, allowLoopback bool) error {
	parsed, err := parseHTTPURL(requestURL)
	if err != nil {
		return err
	}
	if err := validateOutboundHost(parsed, allowLoopback); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return err
	}
	client := ssrfSafeClient(allowLoopback, 30*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return decodeBoundedJSON(resp.Body, out, maxHTTPResponseBytes)
}

// decodeBoundedJSON decodes at most limit bytes of r into out.
func decodeBoundedJSON(r io.Reader, out interface{}, limit int) error {
	body, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("HTTP response exceeds %d bytes", limit)
	}
	return json.Unmarshal(body, out)
}

// verifyFileSHA256 checks that the file at path matches the expected lowercase
// hex SHA-256 digest supplied by a store catalog. A missing digest is an error,
// not a waiver: every catalog in the ecosystem publishes checksums, so an
// absent one means the metadata was stripped in transit.
func verifyFileSHA256(path, expected string) error {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if expected == "" {
		return fmt.Errorf("no sha256 digest was advertised for this package")
	}
	if len(expected) != 64 {
		return fmt.Errorf("invalid expected sha256 %q", expected)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("sha256 mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

func normalizeStoreURL(raw string) (string, error) {
	parsed, err := parseHTTPURL(raw)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func normalizeDownloadURL(raw string) (string, error) {
	parsed, err := parseHTTPURL(raw)
	if err != nil {
		return "", err
	}
	if !qdex.IsPackage(parsed.Path) {
		return "", fmt.Errorf("download URL must point to a .qbox file")
	}
	return parsed.String(), nil
}

// normalizeP2PBaseURL returns the peer's P2P store base (…/v1/p2p), appending
// the standard base path when the caller supplied only the peer origin.
func normalizeP2PBaseURL(raw string) (string, error) {
	parsed, err := parseHTTPURL(raw)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(parsed.String(), "/")
	if !strings.HasSuffix(base, qboxstore.P2PBasePath) && !strings.HasSuffix(base, apiV1+"/p2p/sharing") {
		base += qboxstore.P2PBasePath
	}
	return base, nil
}

// normalizeBlobURL validates a content-addressed blob URL. Unlike a .qbox
// download URL it carries no filename — the digest is the locator — so no
// suffix is required; the caller must verify the sha256 after downloading.
func normalizeBlobURL(raw string) (string, error) {
	parsed, err := parseHTTPURL(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

func parseHTTPURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("URL must use http or https")
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("URL host is required")
	}
	return parsed, nil
}

func requestBaseURL(r *http.Request) string {
	return requestScheme(r) + "://" + r.Host
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func sortProducts(products []qboxstore.Product) {
	sort.Slice(products, func(i, j int) bool {
		return products[i].Name < products[j].Name
	})
}
