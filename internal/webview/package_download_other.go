// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !darwin

package webview

// Other platforms retain their existing browser/File System Access save paths.
func EnablePackageDownloads(view WebView, origin string) error { return nil }

func StopPackageDownloads(view WebView) bool { return true }

func stopPackageDownloads(w *webview) {}
