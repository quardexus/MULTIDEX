// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type acquisitionProfileKey struct{}
type profileTooling struct {
	Name     string
	Artifact acquisitionArtifact
}

func acquisitionProfile(ctx context.Context) string {
	profile, _ := ctx.Value(acquisitionProfileKey{}).(string)
	return profile
}

// AcquireProfile preserves the ordinary SDK recipe while pinning the selected
// profile's additional tools inside the same immutable managed environment.
func (a *ManagedAcquirer) AcquireProfile(ctx context.Context, p Provider, version, profile, root string, progress func(string, Progress)) (Environment, error) {
	known := profile == ""
	for _, candidate := range p.Profiles {
		if candidate.ID == profile {
			known = true
			break
		}
	}
	if !known {
		return Environment{}, &Failure{Code: "unknown_profile", Message: "Select a profile registered by this exact provider version."}
	}
	return a.Acquire(context.WithValue(ctx, acquisitionProfileKey{}, profile), p, version, root, progress)
}

func (a *ManagedAcquirer) resolveProfileTooling(ctx context.Context, p Provider) ([]profileTooling, error) {
	profile := acquisitionProfile(ctx)
	var tool profileTooling
	switch profile {
	case "multidex.php/composer-http":
		tool = profileTooling{"composer", acquisitionArtifact{Version: "2.11.2", URL: "https://getcomposer.org/download/2.11.2/composer.phar", Algorithm: "sha256", Hash: "dd158c0afd41d15fac89e1b4e47b5d42911fe316c3687cd5edac98319b25d028", Format: "phar", Vendor: "Composer", MetadataURL: "https://getcomposer.org/download/"}}
	case "multidex.jvm/maven-http":
		base := "https://archive.apache.org/dist/maven/maven-3/3.9.16/binaries/apache-maven-3.9.16-bin.zip"
		raw, err := a.metadata(ctx, base+".sha512")
		if err != nil {
			return nil, err
		}
		fields := strings.Fields(string(raw))
		if len(fields) == 0 {
			return nil, fmt.Errorf("Maven checksum metadata is empty")
		}
		tool = profileTooling{"maven", acquisitionArtifact{Version: "3.9.16", URL: base, Algorithm: "sha512", Hash: strings.ToLower(fields[0]), Format: "zip", Vendor: "Apache Maven", MetadataURL: base + ".sha512", MetadataSHA256: digestJSON(string(raw))}}
	case "multidex.jvm/gradle-http":
		tool = profileTooling{"gradle", acquisitionArtifact{Version: "9.9.2", URL: "https://services.gradle.org/distributions/gradle-9.9.2-bin.zip", Algorithm: "sha256", Hash: "971fcd7150ca4ba04852c0b2ca0d2d0ab9468e14b03473eab19528809914c76b", Format: "zip", Vendor: "Gradle", MetadataURL: "https://gradle.org/release-checksums/"}}
	default:
		return nil, nil
	}
	if !strings.HasPrefix(profile, p.ID+"/") {
		return nil, &Failure{Code: "unknown_profile", Message: "The selected preparation profile belongs to a different stack."}
	}
	return []profileTooling{tool}, nil
}

func (a *ManagedAcquirer) installProfileTooling(ctx context.Context, tree string, environment *Environment, tools []profileTooling, progress func(string, Progress)) error {
	for _, tool := range tools {
		root := filepath.Join(tree, ".multidex-tools", tool.Name)
		if err := os.MkdirAll(root, 0700); err != nil {
			return err
		}
		archive := filepath.Join(root, "distribution")
		if err := a.download(ctx, tool.Artifact, archive, progress); err != nil {
			return err
		}
		if tool.Artifact.Format == "phar" {
			if err := os.Rename(archive, filepath.Join(root, "composer.phar")); err != nil {
				return err
			}
		} else {
			toolArtifact := tool.Artifact
			toolArtifact.allowCaseDistinct = a.host.OS == "linux"
			if err := extractAcquisition(ctx, archive, root, toolArtifact); err != nil {
				return err
			}
			if err := os.Remove(archive); err != nil {
				return err
			}
		}
	}
	if len(tools) == 0 {
		return nil
	}
	found, err := discoverProfileTooling(ctx, environment.Executable)
	if err != nil {
		return err
	}
	if environment.Tools == nil {
		environment.Tools = map[string]ToolExecutable{}
	}
	for name, tool := range found {
		environment.Tools[name] = tool
	}
	return nil
}

// Every distribution file is pinned, including launcher libraries. Pinning only
// the Java/PHP interpreter or one launcher does not pin the code it executes.
func discoverProfileTooling(ctx context.Context, executable string) (map[string]ToolExecutable, error) {
	result := map[string]ToolExecutable{}
	parent := filepath.Dir(executable)
	for depth := 0; depth < 6; depth++ {
		root := filepath.Join(parent, ".multidex-tools")
		if info, err := os.Lstat(root); err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("profile tooling root must be a regular directory")
			}
			count := 0
			var total int64
			err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if entry.Type()&os.ModeSymlink != 0 {
					return fmt.Errorf("profile tooling contains a link")
				}
				if entry.IsDir() {
					return nil
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				count++
				total += info.Size()
				if !info.Mode().IsRegular() || count > 4096 || total > 1<<30 {
					return fmt.Errorf("profile tooling exceeds its regular-file bounds")
				}
				rel, err := filepath.Rel(root, name)
				if err != nil {
					return err
				}
				rel = filepath.ToSlash(rel)
				digest, err := fileHash(ctx, name)
				if err != nil {
					return err
				}
				tool := ToolExecutable{Path: name, SHA256: digest}
				result["tooling/"+rel] = tool
				switch {
				case rel == "composer/composer.phar":
					result["composer_phar"] = tool
				case strings.HasPrefix(rel, "maven/") && strings.Contains(rel, "/boot/plexus-classworlds-") && strings.HasSuffix(rel, ".jar"):
					result["maven_launcher"] = tool
				case strings.HasPrefix(rel, "gradle/") && strings.Contains(rel, "/lib/gradle-launcher-") && strings.HasSuffix(rel, ".jar"):
					result["gradle_launcher"] = tool
				}
				return nil
			})
			return result, err
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	return result, nil
}
