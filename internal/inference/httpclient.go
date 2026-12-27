// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// httpclient.go holds the shared HTTP client for API providers. Connection
// establishment is bounded (dial + TLS handshake) so an unreachable server
// fails fast; an ESTABLISHED stream is never cut by the transport — the
// client deliberately has no overall Timeout and no ResponseHeaderTimeout,
// because a model may legitimately stay silent for a very long time (prompt
// prefill, deep reasoning) before its first byte.
package inference

import (
	"net"
	"net/http"
	"time"
)

// Provider credentials are scoped to the configured origin. Go deliberately
// strips Authorization on many cross-host redirects, but provider-specific
// headers such as api-key, X-API-Key and user-configured ExtraHeaders can be
// copied. Never follow a redirect for an authenticated provider request; the
// caller receives the 3xx response and can report the configuration error.
func refuseProviderRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

var providerHTTPClient = &http.Client{
	CheckRedirect: refuseProviderRedirect,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2: true,
		// A connection lost in a change of the network is noticed; a server
		// answers a ping also while its model thinks.
		HTTP2:                 &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
	},
}

// ProviderTransport exposes the shared streaming transport to platform
// components that proxy provider traffic (the /api/v1/providers/ data plane in
// internal/api). Reusing it keeps one contract everywhere: bounded connection
// establishment, environment proxy honored, and no cut of an established
// stream.
func ProviderTransport() http.RoundTripper { return providerHTTPClient.Transport }

// Metadata calls (model listings) are the opposite trade-off: nothing streams,
// the answer is small, and the UI is sitting on a spinner. A configured host
// that black-holes packets (unplugged LAN box) must fail in dial time, not eat
// the full request budget. Only establishment is bounded: once a host has
// answered, the caller's context is the whole budget. A local runtime (Ollama,
// LM Studio) can be mid-load when it is asked for its catalog, and a client
// Timeout here would report a loading server broken.
const metadataDialTimeout = 3 * time.Second

var metadataHTTPClient = &http.Client{
	CheckRedirect: refuseProviderRedirect,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout: metadataDialTimeout,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
	},
}
