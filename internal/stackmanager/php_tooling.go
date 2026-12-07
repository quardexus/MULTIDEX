// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"fmt"
	"path/filepath"
	"strings"
)

// PHPComposerArguments uses the selected Windows distribution's extensions.
// -n ignores user/registry ini files that may belong to a different PHP ABI.
// Unix distributions supply their platform extension dependencies through the
// attached OS installation; their normal system configuration remains in use.
func PHPComposerArguments(e Environment) ([]string, error) {
	if !strings.HasPrefix(e.Target, "windows-") {
		return nil, nil
	}
	args := []string{"-n"}
	for _, name := range []string{"openssl", "zip"} {
		tool, ok := e.Tools["php_ext_"+name]
		if !ok || !filepath.IsAbs(tool.Path) || tool.SHA256 == "" {
			return nil, fmt.Errorf("selected PHP lacks its pinned %s extension", name)
		}
		args = append(args, "-d", "extension="+tool.Path)
	}
	return args, nil
}
