// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"net/url"
	"strings"
)

func isLoopbackBaseURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.Trim(parsed.Hostname(), "[]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
