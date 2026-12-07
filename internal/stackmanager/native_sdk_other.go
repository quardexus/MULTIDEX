// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build !windows

package stackmanager

import "context"

func discoverWindowsNativeSDK(ctx context.Context, _ string, _ Target) (*NativeSDK, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, sdkUnavailable("Windows SDK discovery requires an actual Windows host.")
}
