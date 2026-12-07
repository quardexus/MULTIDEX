// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !darwin

package selfupdate

import (
	"context"
	"errors"
)

var errBundlePlatform = errors.New("application bundle updates are supported only on macOS")

type BundleUpdate struct{}

func PrepareBundleUpdate(context.Context, Manifest, BundleUpdateOptions, ProgressFunc) (*BundleUpdate, error) {
	return nil, errBundlePlatform
}
func PrepareBundleUpdateFromArchive(context.Context, Manifest, BundleUpdateOptions, string) (*BundleUpdate, error) {
	return nil, errBundlePlatform
}
func (*BundleUpdate) Activate() error                                 { return errBundlePlatform }
func (*BundleUpdate) VerifyActivated() error                          { return errBundlePlatform }
func (*BundleUpdate) VerifyCurrent() error                            { return errBundlePlatform }
func (*BundleUpdate) Rollback() error                                 { return errBundlePlatform }
func (*BundleUpdate) DiscardStaged() error                            { return errBundlePlatform }
func (*BundleUpdate) Close() error                                    { return nil }
func (*BundleUpdate) Executable() string                              { return "" }
func (*BundleUpdate) HealthPath() string                              { return "" }
func ValidateBundleHealthPath(string, string) error                   { return errBundlePlatform }
func CompleteAcceptedBundleUpdate(string, string, func() error) error { return errBundlePlatform }
