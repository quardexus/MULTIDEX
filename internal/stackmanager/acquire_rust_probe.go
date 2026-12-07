// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
)

func resolveRustSDKExecutable(ctx context.Context, executable string, host Target) (string, error) {
	// Freshly extracted Rust distributions (~160 MB of Mach-O dylibs on macOS)
	// can take >8s on first execution while OS code-signature verification scans
	// librustc_driver/libLLVM. Caller cancellation still aborts immediately.
	queryCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	command := exec.Command(executable, "--print", "sysroot")
	output := &acquisitionAdapterOutput{limit: 64 << 10}
	stderr := &acquisitionAdapterOutput{limit: 64 << 10}
	command.Stdout = output
	command.Stderr = stderr
	if err := processguard.Run(queryCtx, command); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		if len(detail) > 256 {
			detail = detail[:256]
		}
		return "", &Failure{Code: "rust_toolchain_unavailable", Message: "rustc could not identify its installed toolchain (" + detail + "). Select or prepare a complete Rust SDK."}
	}
	return rustSDKExecutableFromOutput(output.String(), host)
}
func rustSDKExecutableFromOutput(output string, host Target) (string, error) {
	root := strings.TrimSpace(output)
	if root == "" || strings.ContainsAny(root, "\x00\r\n") || !filepath.IsAbs(root) {
		return "", &Failure{Code: "invalid_toolchain", Message: "Rust reported an invalid SDK root."}
	}
	name := "rustc"
	if host.OS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, "bin", name), nil
}
