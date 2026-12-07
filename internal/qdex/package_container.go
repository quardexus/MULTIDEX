// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"errors"
	"strings"

	"github.com/quardexus/dexus/dockerclient"
)

// MaxContainerImageBytes is the image archive bound Dexus enforces when it
// loads a module container, so a package that passes here also loads there.
const MaxContainerImageBytes = dockerclient.MaxImageArchiveBytes

func validateContainerLaunch(l Launch, artifacts map[string]Artifact) error {
	c := l.Container
	if !ContainerTarget(l.Target) || l.Executable != "" || l.Runtime != "" || l.Entrypoint != "" || len(l.RuntimeArgs) > 0 || len(l.EnvRefs) > 0 || l.CWD != "." {
		return errors.New("container launch cannot also declare native/runtime execution or host directory references")
	}
	image := artifacts[c.ImageArtifact]
	if image.Size > MaxContainerImageBytes {
		return errors.New("container image exceeds 8 GiB bound")
	}
	if image.Role != "container-image" || len(image.Targets) != 1 || image.Targets[0] != l.Target || !strings.HasPrefix(c.ImageID, "sha256:") || !packageHash.MatchString(strings.TrimPrefix(c.ImageID, "sha256:")) || c.Port < 1 || c.Port > 65535 || !dockerclient.ValidContainerDataPath(l.Target, c.DataPath) {
		return errors.New("invalid container image identity/target/port/data path")
	}
	if l.Readiness.Kind != "http" || l.Readiness.Path != "/health" {
		return errors.New("module containers require HTTP /health readiness")
	}
	return nil
}
