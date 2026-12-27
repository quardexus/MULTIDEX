// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// plannedWork is where one target is built: outside the project, so that nothing
// left there can enter the package.
func plannedWork(a Artifact, execution PlanExecution, name string) (string, error) {
	work := filepath.Join(plannedCacheRoot(a, execution), "work-"+name)
	return work, os.MkdirAll(work, 0700)
}

func plannedCacheRoot(a Artifact, execution PlanExecution) string {
	if execution.cacheRoot != "" {
		return execution.cacheRoot
	}
	return filepath.Join(filepath.Dir(a.DexPath), "planned-cache")
}

// NuGet and several native build tools still use MAX_PATH on Windows. Keep
// their disposable caches on local disk, independent of a long/UNC project
// location, and remove only the exact directory this invocation created.
func preparePlannedCache() (string, func(), error) {
	parent := os.TempDir()
	if runtime.GOOS == "windows" && (len(parent) > 100 || strings.HasPrefix(parent, `\\`)) {
		var err error
		parent, err = os.UserCacheDir()
		if err != nil {
			return "", nil, err
		}
	}
	if !filepath.IsAbs(parent) {
		return "", nil, fmt.Errorf("compiler temporary directory must be absolute")
	}
	root, err := os.MkdirTemp(parent, "mdx-build-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { discardScratch(root) }
	for _, name := range []string{"home", "temp", "npm", "pip", "cargo", "nuget", "go-build", "go-mod", "gopath"} {
		if err = os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			cleanup()
			return "", nil, err
		}
	}
	return root, cleanup, nil
}
