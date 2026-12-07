// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"fmt"
	"os"
)

// prepareEngineHostPortableRuntime runs before the private WebView child can
// create browser or temporary state. The child is a directly invokable mode
// of the production executable, so it must establish the same installation-
// local contract instead of relying only on environment inherited from the
// desktop parent.
func prepareEngineHostPortableRuntime(profile string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	location, err := resolveHostRuntimeLocation(executable)
	if err != nil {
		return fmt.Errorf("resolve installation directory: %w", err)
	}
	if err := preparePackagedInstallation(location); err != nil {
		return err
	}
	layout, err := resolvePortableRuntimeLayout(location.Installation)
	if err != nil {
		return err
	}
	if err := preparePortableRuntime(layout); err != nil {
		return err
	}
	return validateEngineHostPortableProfile(layout, profile)
}
