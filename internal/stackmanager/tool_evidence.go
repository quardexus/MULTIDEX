// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"unicode"
)

// A profile records up to 4096 immutable distribution files plus its launchers
// and SDK companions. The existing 1 MiB receipt and 16 MiB state limits still
// bound serialized data; ordinary tool identifiers retain their old limit.
func validateStoredTools(tools map[string]ToolExecutable) error {
	if len(tools) > 8192 {
		return fmt.Errorf("stored environment has too many companion tools")
	}
	for name, tool := range tools {
		valid := name != "" && len(name) <= 64
		if strings.HasPrefix(name, "tooling/") {
			rel := strings.TrimPrefix(name, "tooling/")
			valid = len(name) <= 1024 && rel != "" && rel != "." && !strings.HasPrefix(rel, "/") && path.Clean(rel) == rel && rel != ".." && !strings.HasPrefix(rel, "../") && !strings.ContainsAny(rel, ":\\")
		}
		if !valid || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.IndexFunc(tool.Path, unicode.IsControl) >= 0 || !filepath.IsAbs(tool.Path) || !sha256Pattern.MatchString(tool.SHA256) {
			return fmt.Errorf("invalid stored companion tool")
		}
	}
	return nil
}
