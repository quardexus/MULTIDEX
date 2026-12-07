// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
)

func environmentProfileIdentity(base [32]byte, tools map[string]ToolExecutable) [32]byte {
	selected := map[string]ToolExecutable{}
	for name, tool := range tools {
		if strings.HasPrefix(name, "tooling/") || strings.HasPrefix(name, "framework/") || strings.HasPrefix(name, "php_ext_") || name == "composer_phar" || name == "gradle_launcher" || name == "maven_launcher" {
			selected[name] = tool
		}
	}
	if len(selected) == 0 {
		return base
	}
	raw, _ := json.Marshal(selected)
	return sha256.Sum256(append(append([]byte{}, base[:]...), raw...))
}

// ProfileEnvironmentReady checks recorded tool evidence, not an ambient PATH.
// Fresh content verification still occurs when the environment is resolved.
func ProfileEnvironmentReady(profile string, environment Environment) bool {
	if environment.RuntimeOnly {
		return false // Runtime admission does not imply compiler availability.
	}
	tool := ""
	switch profile {
	case "multidex.php/composer-http":
		if _, err := PHPComposerArguments(environment); err != nil {
			return false
		}
		tool = "composer_phar"
	case "multidex.jvm/maven-http":
		tool = "maven_launcher"
	case "multidex.jvm/gradle-http":
		tool = "gradle_launcher"
	case "multidex.dotnet/framework-dependent-http":
		for name, tool := range environment.Tools {
			if strings.HasPrefix(name, "framework/dotnet/") && tool.SHA256 != "" {
				return true
			}
		}
		return false
	default:
		return true
	}
	pin, ok := environment.Tools[tool]
	return ok && pin.Path != "" && pin.SHA256 != ""
}
