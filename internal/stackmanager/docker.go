// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/quardexus/dexus/dockerclient"
)

var containerTargets = []string{"docker-linux-amd64", "docker-linux-arm64", "docker-windows-amd64", "docker-windows-arm64"}

func ValidContainerTarget(target string) bool {
	for _, known := range containerTargets {
		if target == known {
			return true
		}
	}
	return false
}
func HasContainerTargets(targets []string) bool {
	for _, target := range targets {
		if ValidContainerTarget(target) {
			return true
		}
	}
	return false
}
func HasNativeTargets(targets []string) bool {
	for _, target := range targets {
		if ValidTarget(target) && !ValidContainerTarget(target) {
			return true
		}
	}
	return false
}

// BuildTargets returns the targets that must actually be compiled on this host
// (all requested targets minus any verified targets preserved from BaseRef).
func BuildTargets(spec BuildSpec) []string {
	if len(spec.PreserveTargets) == 0 {
		return append([]string(nil), spec.Targets...)
	}
	preserved := map[string]bool{}
	for _, target := range spec.PreserveTargets {
		preserved[target] = true
	}
	out := make([]string, 0, len(spec.Targets))
	for _, target := range spec.Targets {
		if !preserved[target] {
			out = append(out, target)
		}
	}
	return out
}
func dockerTarget(environment *dockerclient.Environment) string {
	if environment == nil {
		return ""
	}
	return "docker-" + environment.OS + "-" + environment.Arch
}
func cloneDocker(environment *dockerclient.Environment) *dockerclient.Environment {
	if environment == nil {
		return nil
	}
	copy := *environment
	return &copy
}

// Discovery never starts a daemon, installs a tool, switches a context or
// accesses containers. Desktop callers can have an old PATH, so include the
// vendor's normal installation directories without executing shell profiles.
func discoverDocker(ctx context.Context, selected string) (dockerclient.Environment, error) {
	candidates := []string{}
	if selected != "" {
		if !filepath.IsAbs(selected) {
			return dockerclient.Environment{}, &Failure{Code: "invalid_executable", Message: "Select an absolute Docker executable path."}
		}
		candidates = append(candidates, selected)
	} else {
		if executable, err := exec.LookPath("docker"); err == nil {
			candidates = append(candidates, executable)
		}
		home, _ := os.UserHomeDir()
		if runtime.GOOS == "windows" {
			for _, root := range []string{os.Getenv("ProgramFiles"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs")} {
				if filepath.IsAbs(root) {
					for _, rel := range []string{"Docker/Docker/resources/bin/docker.exe", "DockerDesktop/resources/bin/docker.exe"} {
						candidates = append(candidates, filepath.Join(root, filepath.FromSlash(rel)))
					}
				}
			}
		} else {
			candidates = append(candidates, "/usr/bin/docker", "/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/Applications/Docker.app/Contents/Resources/bin/docker", filepath.Join(home, ".docker", "bin", "docker"))
		}
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		return dockerclient.Probe(ctx, candidate)
	}
	return dockerclient.Environment{Status: "not_found", ReasonCode: "docker_not_found", Message: "Docker was not found. Install and start Docker outside Multidex, then scan again."}, nil
}

func (m *Manager) executeDockerProbe(ctx context.Context, rec operationRecord) (*Environment, bool, error) {
	value, err := m.options.DockerProbe(ctx, rec.Request.Executable)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if err != nil {
		value.Status = "unavailable"
		if value.ReasonCode == "" {
			value.ReasonCode = "docker_probe_failed"
		}
		value.Message = err.Error()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneState(m.state)
	next.Docker = &value
	err = m.commitLocked(ctx, rec, next)
	return nil, err == nil, err
}

func (m *Manager) withContainerCapabilitiesLocked(providers []Provider) []Provider {
	for pi := range providers {
		provider := &providers[pi]
		provider.Profiles = append([]Profile(nil), provider.Profiles...)
		for fi := range provider.Profiles {
			profile := &provider.Profiles[fi]
			// Keep persisted custom descriptors immutable while deriving availability.
			profile.Capabilities = append([]Capability(nil), profile.Capabilities...)
			for _, target := range containerTargets {
				index := -1
				for ci, c := range profile.Capabilities {
					if c.Target == target {
						index = ci
						break
					}
				}
				if !provider.Builtin && index < 0 {
					continue
				}
				c := Capability{Target: target, Build: "unavailable", ReasonCode: "docker_not_scanned", Message: "Scan Docker to determine its current engine and architecture."}
				available, reason := ContainerProfileAvailable(provider.ID, profile.ID, target)
				if !provider.Builtin {
					available = false
					reason = "Custom adapters do not yet implement the signed container-image build contract. Native custom profiles remain available."
				}
				if !available {
					c.ReasonCode = "container_profile_unavailable"
					if !provider.Builtin {
						c.ReasonCode = "container_adapter_required"
					}
					c.Message = reason
				} else if d := m.state.Docker; d != nil {
					if d.Status != "ready" {
						c.ReasonCode = d.ReasonCode
						c.Message = d.Message
					} else if target != dockerTarget(d) {
						c.ReasonCode = "container_target_mismatch"
						c.Message = "The available Docker engine cannot build and run this exact OS/architecture. Configure a compatible engine and scan again."
					} else if d.OS == "windows" && WindowsContainerFamily(d.OSVersion) == "" {
						c.ReasonCode = "windows_container_kernel_unsupported"
						c.Message = "The Windows container recipe requires a verified Server 2022 or Server 2025 engine kernel."
					} else {
						c.Build = "native"
						c.Run = true
						c.ReasonCode = ""
						c.Message = ""
					}
				}
				if index < 0 {
					profile.Capabilities = append(profile.Capabilities, c)
				} else {
					profile.Capabilities[index] = c
				}
			}
		}
	}
	return providers
}

func (m *Manager) bindDockerLocked(spec *BuildSpec) error {
	buildTargets := BuildTargets(*spec)
	if !HasContainerTargets(buildTargets) {
		spec.Docker = nil
		return nil
	}
	d := m.state.Docker
	if d == nil || d.Status != "ready" {
		return &Failure{Code: "docker_unavailable", Message: "Discover an available Docker engine before selecting container delivery."}
	}
	for _, target := range buildTargets {
		if strings.HasPrefix(target, "docker-") && target != dockerTarget(d) {
			return &Failure{Code: "container_target_mismatch", Message: "The selected container target differs from the available Docker engine."}
		}
	}
	if spec.Docker != nil && digestJSON(spec.Docker) != digestJSON(d) {
		return &Failure{Code: "docker_environment_changed", Message: "Docker changed after this plan was selected. Create a new plan with the current engine."}
	}
	spec.Docker = cloneDocker(d)
	return nil
}

// CurrentDocker returns the engine of this computer. Docker often starts after
// Multidex, so one that did not answer then is looked for again.
func (m *Manager) CurrentDocker(ctx context.Context) (*dockerclient.Environment, error) {
	m.mu.Lock()
	saved := cloneDocker(m.state.Docker)
	m.mu.Unlock()
	if saved != nil && saved.Status == "ready" {
		return m.ResolveDocker(ctx, saved)
	}
	value, err := m.options.DockerProbe(ctx, "")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || value.Status != "ready" {
		return nil, &Failure{Code: "docker_unavailable", Message: "Docker does not answer. Start Docker, then start the application again."}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneState(m.state)
	next.Docker = &value
	if err := m.saveStateLocked(next); err != nil {
		return nil, err
	}
	return cloneDocker(&value), nil
}

// ResolveDocker proves the pinned daemon still exists before an executable
// boundary. A CLI binary or stale catalog snapshot alone is insufficient.
func (m *Manager) ResolveDocker(ctx context.Context, expected *dockerclient.Environment) (*dockerclient.Environment, error) {
	if expected == nil || expected.Status != "ready" {
		return nil, &Failure{Code: "docker_unavailable", Message: "This plan has no available Docker engine."}
	}
	if err := m.options.DockerVerify(ctx, *expected); err != nil {
		return nil, &Failure{Code: "docker_environment_changed", Message: err.Error()}
	}
	return cloneDocker(expected), nil
}
