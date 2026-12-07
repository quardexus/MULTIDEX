// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package main

type webView2UDFRoles struct {
	Configured        bool
	EngineFolder      string
	GUIFolder         string
	EngineFingerprint string
	GUIFingerprint    string
	MarkerWarning     string
}

func configureDesktopWebView2UDFRoles(bool) (webView2UDFRoles, error) {
	return webView2UDFRoles{}, nil
}

func newWebView2EngineStartGate(webView2UDFRoles, bool) func() error {
	return nil
}

func cleanupStaleWebView2ImportDirectories(string) error {
	return nil
}

// protectDesktopWebView2Profiles has nothing to do without WebView2 profiles.
func protectDesktopWebView2Profiles(portableRuntimeLayout, webView2UDFRoles) {}
