// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

// The module-only host has the same download-click support as the main shell,
// scoped to its own module and native lifetime. All callbacks run on the UI
// thread. Native destruction clears remaining leases in WebView.Destroy.
func moduleWindowDownloadBindings(name string, current func() bool,
	validOrigin func(string, string) bool,
	arm func(string, int64) string, revoke func(string)) map[string]interface{} {
	return map[string]interface{}{
		"nativeArmDownloadPermission": func(app, origin string, requestedAtMillis int64) string {
			if !current() || app != name || !validOrigin(app, origin) {
				return ""
			}
			// Preserve the caller's original timestamp: a delayed native callback
			// must not create a fresh five-second allowance.
			return arm(origin, requestedAtMillis)
		},
		"nativeRevokeDownloadPermission": func(id string) {
			if current() && id != "" {
				revoke(id)
			}
		},
	}
}
