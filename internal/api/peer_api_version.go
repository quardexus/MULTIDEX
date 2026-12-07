// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Select the endpoint with a read-only probe BEFORE signing/sending an action.
// Never resend a mutation at a second URL after a timeout, error or redirect.
// Older peers and standalone QBOX Stores have no versioned discovery endpoint.
func resolvePeerAPIEndpoint(ctx context.Context, base, path string) (string, error) {
	base = strings.TrimRight(base, "/")
	for _, prefix := range []string{apiV1 + "/p2p/sharing", "/api/v1.0/p2p/sharing", "/api/p2p/sharing"} {
		if strings.HasSuffix(base, prefix) {
			base = strings.TrimSuffix(base, prefix)
			break
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+apiV1+"/version", nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("peer API discovery failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		var info struct {
			Versions []string `json:"api_versions"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&info) == nil {
			for _, version := range info.Versions {
				if version == "1.0" || version == "1" {
					return base + path, nil
				}
			}
			if len(info.Versions) > 0 {
				return "", fmt.Errorf("peer does not support API v1")
			}
		}
	} else if response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusMethodNotAllowed {
		return "", fmt.Errorf("peer API discovery returned HTTP %d", response.StatusCode)
	}
	return base + strings.Replace(path, apiV1+"/", "/api/", 1), nil
}

// A redirect can replay a POST after the peer has already performed its effect.
// Discovery chooses a URL once; the signed request is never resent elsewhere.
func rejectPeerRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}
