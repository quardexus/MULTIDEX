// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"path/filepath"

	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/securematerial"
)

// portableRuntimeLayout is the process-local scratch/runtime namespace. It is
// derived from the same multistor contract as the Library rather than from the
// inherited current directory or the system temporary directory.
type portableRuntimeLayout = portableruntime.Layout

func resolvePortableRuntimeLayout(installationDirectory string) (portableRuntimeLayout, error) {
	return portableruntime.Resolve(installationDirectory)
}

func preparePortableRuntime(layout portableRuntimeLayout) error {
	return portableruntime.Prepare(layout)
}

func hardenPortablePrivateState(layout portableRuntimeLayout) error {
	return portableruntime.HardenPrivateState(layout)
}

func newPortableDefaultConfig(layout portableRuntimeLayout) (*config.Config, error) {
	installationSecurity, err := securematerial.PortableInstallationDir(layout.Security)
	if err != nil {
		return nil, err
	}
	cfg := config.Default()
	cfg.SetProtectedPersistencePath(filepath.Join(installationSecurity, "multidex-config.protected.json"))
	return cfg, nil
}

// Single-app wrappers keep their baked command, identity and temporary Dexus
// configuration. Only desktop preferences carry over from the protected host
// settings; loading the full saved config would resurrect stale runtime paths.
func restoreSingleAppDesktopPreferences(cfg *config.Config) error {
	saved, err := config.Load()
	if err != nil {
		return err
	}
	cfg.CloseToTray = saved.CloseToTray
	return nil
}
