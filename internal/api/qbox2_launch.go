// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"

	"github.com/quardexus/dexus/dockerclient"
	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/installer"
)

// Format support is broader than this executor. Unsupported declarations are
// explicit admission errors, never silently downgraded execution promises.
func validateQBOX2ExecutionSupport(manifest *installer.Manifest, selected ...string) error {
	if manifest == nil || manifest.Package == nil {
		return nil
	}
	target := runtime.GOOS + "-" + runtime.GOARCH
	if len(selected) > 0 && selected[0] != "" {
		target = selected[0]
	}
	for _, launch := range manifest.Package.Launches {
		if launch.Target != target {
			continue
		}
		if launch.Container == nil && (launch.Shutdown.GraceMS != 0 || launch.Limits.MemoryBytes != 0 || launch.Limits.Processes != 0) {
			return &installer.AdmissionError{Code: "execution_policy_unsupported", Detail: "This host supports immediate process-tree termination and does not yet enforce declared grace periods or resource limits."}
		}
		for _, ref := range launch.EnvRefs {
			if ref != "host.port" && ref != "host.app_dir" && ref != "host.app_name" {
				return &installer.AdmissionError{Code: "environment_reference_unsupported", Detail: "This host does not provide the requested environment reference."}
			}
		}
	}
	return nil
}

func qbox2RuntimePolicy(launch *installer.ResolvedLaunch, appDir string) *dexussrv.ModuleRuntimePolicy {
	if launch == nil {
		return nil
	}
	return &dexussrv.ModuleRuntimePolicy{Container: dockerclient.CloneModuleSpec(launch.Container), ReadinessKind: launch.Readiness.Kind, ReadinessPath: launch.Readiness.Path, ReadinessTimeoutMS: launch.Readiness.TimeoutMS, EnvRefs: cloneStringMap(launch.EnvRefs), AppDir: appDir}
}

// YAML omits an empty env_refs map. No environment exports and no arguments
// have the same meaning before and after that round trip; every actual field,
// policy presence and container identity must still match exactly.
func qbox2RuntimePoliciesEqual(a, b *dexussrv.ModuleRuntimePolicy) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !maps.Equal(a.EnvRefs, b.EnvRefs) {
		return false
	}
	left, right := *a, *b
	left.EnvRefs, right.EnvRefs = nil, nil
	left.Container = dockerclient.CloneModuleSpec(a.Container)
	right.Container = dockerclient.CloneModuleSpec(b.Container)
	return reflect.DeepEqual(left, right)
}

// Re-resolve at every executable boundary. Persisted absolute runtime paths
// and author receipts alone do not prove the currently installed environment.
func (s *Server) validateQBOX2LaunchProfile(name string, receipt moduleLineage, configured *dexussrv.ModuleConfig) error {
	if receipt.PackageFormat != "2.0" {
		if len(configured.CommandArgs) != 0 || configured.RuntimePolicy != nil || len(receipt.CommandArgs) != 0 || receipt.LaunchWorkDir != "" {
			return fmt.Errorf("legacy module %s has an unexpected structured launch", name)
		}
		return nil
	}
	manifest, err := installer.ReadInstalledManifest(receipt.WorkDir)
	if err != nil {
		return fmt.Errorf("read signed launch contract: %w", err)
	}
	if manifest.Package == nil {
		return fmt.Errorf("module %s lost its QBOX2 launch contract", name)
	}
	if err := validateQBOX2ExecutionSupport(manifest, receipt.ExecutionTarget); err != nil {
		return err
	}
	options, err := s.resolveStackInstallOptions(context.Background(), manifest, receipt.RuntimeEnvironments, nil, receipt.ExecutionTarget)
	if err != nil {
		return err
	}
	launch, err := installer.InstalledLaunchWithOptions(manifest, receipt.WorkDir, options)
	if err != nil {
		return err
	}
	if launch == nil {
		if configured.Command != "" || len(configured.CommandArgs) != 0 || configured.RuntimePolicy != nil || len(receipt.CommandArgs) != 0 || receipt.LaunchWorkDir != "" {
			return fmt.Errorf("static package acquired an executable launch")
		}
		return nil
	}
	if launch.Container != nil {
		launch.Container.DataIdentity = receipt.OriginID
	}
	if receipt.LaunchSHA256 != "" && receipt.LaunchSHA256 != resolvedLaunchDigest(launch) {
		return fmt.Errorf("module %s resolved launch differs from its protected activation receipt", name)
	}
	if configured.Command != launch.Executable || !slices.Equal(configured.CommandArgs, launch.Argv()) || !slices.Equal(receipt.CommandArgs, launch.Argv()) || filepath.Clean(configured.WorkDir) != filepath.Clean(launch.WorkDir) || filepath.Clean(receipt.LaunchWorkDir) != filepath.Clean(launch.WorkDir) || !qbox2RuntimePoliciesEqual(configured.RuntimePolicy, qbox2RuntimePolicy(launch, receipt.WorkDir)) {
		return fmt.Errorf("module %s structured launch differs from its signed package and resolved runtime", name)
	}
	return nil
}
