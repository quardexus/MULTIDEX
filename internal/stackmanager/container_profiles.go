// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"regexp"
	"strings"
)

var windowsContainerKernel = regexp.MustCompile(`(?:^|[^0-9.])10\.0\.(20348|26100)(?:\.[0-9]+)?(?:$|[^0-9.])`)

// WindowsContainerFamily classifies the actual Docker engine kernel version,
// not a marketing name, arbitrary substring, or an unverified compatibility claim.
func WindowsContainerFamily(osVersion string) string {
	match := windowsContainerKernel.FindStringSubmatch(osVersion)
	if len(match) != 2 {
		return ""
	}
	switch match[1] {
	case "20348":
		return "ltsc2022"
	case "26100":
		return "ltsc2025"
	}
	return ""
}

// ContainerProfileAvailable describes host-owned recipes, not Docker discovery.
// A ready daemon for the exact OS/architecture is checked separately by the
// planner. Custom providers require an explicitly registered adapter capability.
func ContainerProfileAvailable(providerID, profileID, target string) (bool, string) {
	if !ValidContainerTarget(target) {
		return false, "invalid_container_target"
	}
	profile := "http"
	if providerID == "multidex.web" {
		profile = "static"
	}
	if profileID != providerID+"/"+profile {
		return false, "container_profile_unsupported"
	}
	if !strings.HasPrefix(providerID, "multidex.") {
		return false, "container_adapter_required"
	}
	if strings.HasPrefix(target, "docker-linux-") {
		switch providerID {
		case "multidex.web", "multidex.node", "multidex.go", "multidex.python", "multidex.php", "multidex.dotnet", "multidex.jvm", "multidex.rust", "multidex.cpp":
			return true, ""
		}
	}
	if target == "docker-windows-amd64" {
		switch providerID {
		case "multidex.web", "multidex.go", "multidex.python", "multidex.dotnet", "multidex.jvm":
			return true, ""
		}
		return false, "windows_container_sdk_recipe_required"
	}
	return false, "container_recipe_unavailable"
}
