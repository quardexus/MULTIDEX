// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

import (
	"fmt"
	"net/url"
	"strings"
)

// A permission diagnostic needs the origin, never credentials, page paths,
// query parameters or a data/blob payload.
func permissionOrigin(raw string) string {
	if strings.HasPrefix(raw, "blob:") {
		raw = strings.TrimPrefix(raw, "blob:")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "unavailable"
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host != "" {
			return strings.ToLower(u.Scheme) + "://" + u.Host
		}
	case "file":
		return "file://"
	case "data":
		return "data:"
	case "about":
		return "about:"
	}
	return "unavailable"
}

func permissionRequestedLogMessage(kind, userInitiated int, uri string) string {
	name := "other"
	// The pinned SDK predates this enum name; current WebView2 sends value 7.
	if kind == 7 {
		name = "multiple_automatic_downloads"
	} else if kind < 0 {
		name = "unavailable"
	}
	initiated := "unavailable"
	if userInitiated == 0 {
		initiated = "false"
	} else if userInitiated == 1 {
		initiated = "true"
	}
	return fmt.Sprintf("WebView2 permission requested: kind=%s(%d) user_initiated=%s origin=%q", name, kind, initiated, permissionOrigin(uri))
}
