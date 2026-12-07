// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/quardexus/multidex/internal/stackmanager"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type composerBuildInput struct {
	Lock      map[string]any
	Downloads plannedDependencyLock
}

func preflightComposer(ctx context.Context, a Artifact, e PlanExecution) (composerBuildInput, error) {
	var result composerBuildInput
	if err := preflightComposerManifest(ctx, a, e); err != nil {
		return result, err
	}
	raw, err := readInterpretedSource(ctx, a, "composer.lock")
	if err != nil {
		return result, err
	}
	if err = json.Unmarshal(raw, &result.Lock); err != nil {
		return result, err
	}
	if value, ok := result.Lock["content-hash"].(string); !ok || len(value) != 32 {
		return result, fmt.Errorf("composer.lock requires its genuine content-hash")
	}
	packages, ok := result.Lock["packages"].([]any)
	if !ok || len(packages) > 2048 {
		return result, fmt.Errorf("composer.lock requires a bounded packages list")
	}
	if len(packages) > 0 {
		raw, err = readInterpretedSource(ctx, a, "composer-dist.lock.json")
		if err != nil {
			return result, fmt.Errorf("include composer-dist.lock.json with SHA256-pinned distribution archives: %w", err)
		}
		result.Downloads, err = decodePlannedDependencyLock(raw)
		if err != nil {
			return result, err
		}
	} else {
		result.Downloads = plannedDependencyLock{Schema: "mdx-download-lock/1"}
	}
	if len(result.Downloads.Artifacts) != len(packages) {
		return result, fmt.Errorf("Composer distribution lock must contain exactly one archive per production package")
	}
	byURL := map[string]bool{}
	for _, item := range result.Downloads.Artifacts {
		if byURL[item.URL] {
			return result, fmt.Errorf("Composer distribution URLs must be distinct")
		}
		byURL[item.URL] = true
	}
	for _, item := range packages {
		pkg, ok := item.(map[string]any)
		if !ok {
			return result, fmt.Errorf("invalid Composer package")
		}
		kind, _ := pkg["type"].(string)
		if kind != "" && kind != "library" {
			return result, fmt.Errorf("Composer plugins/custom installers are not executed by this profile")
		}
		version, _ := pkg["version"].(string)
		if version == "" || strings.Contains(strings.ToLower(version), "dev") {
			return result, fmt.Errorf("Composer runtime packages must pin stable release versions")
		}
		dist, ok := pkg["dist"].(map[string]any)
		if !ok || dist["type"] != "zip" || !byURL[fmt.Sprint(dist["url"])] {
			return result, fmt.Errorf("each Composer production package needs a SHA256-pinned ZIP dist")
		}
	}
	for _, file := range a.Files {
		if strings.HasPrefix(strings.ToLower(file.Path), "vendor/") {
			return result, fmt.Errorf("submit locked dependencies, not an authored vendor directory")
		}
	}
	return result, nil
}

func compilePlannedComposer(ctx context.Context, a Artifact, e PlanExecution, relative, work string, run nativeCommand) (string, error) {
	input, err := preflightComposer(ctx, a, e)
	if err != nil {
		return "", err
	}
	capabilityArgs, err := stackmanager.PHPComposerCapabilityArguments(e.Environment)
	if err != nil {
		return "", err
	}
	capabilities, err := run(e.Environment.Executable, capabilityArgs...)
	if err != nil {
		return capabilities, err
	}
	if err = stackmanager.ValidatePHPComposerCapabilities([]byte(capabilities)); err != nil {
		return "", err
	}
	if err = downloadPlannedDependencies(ctx, filepath.Join(work, "composer-dist"), input.Downloads, nil); err != nil {
		return "", err
	}
	byURL := map[string]plannedDependencyArtifact{}
	for _, item := range input.Downloads.Artifacts {
		byURL[item.URL] = item
	}
	for _, item := range input.Lock["packages"].([]any) {
		pkg := item.(map[string]any)
		dist := pkg["dist"].(map[string]any)
		artifact := byURL[fmt.Sprint(dist["url"])]
		file := filepath.Join(work, "composer-dist", filepath.FromSlash(artifact.Path))
		input, err := os.Open(file)
		if err != nil {
			return "", err
		}
		sum := sha1.New()
		_, copyErr := io.Copy(sum, io.LimitReader(input, (128<<20)+1))
		input.Close()
		if copyErr != nil {
			return "", copyErr
		}
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(file)}
		if !strings.HasPrefix(u.Path, "/") {
			u.Path = "/" + u.Path
		}
		dist["url"] = u.String()
		dist["shasum"] = hex.EncodeToString(sum.Sum(nil))
		delete(pkg, "source")
	}
	publish := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	lock, err := json.MarshalIndent(input.Lock, "", "  ")
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(publish, "composer.lock"), lock, 0600); err != nil {
		return "", err
	}
	composer, err := verifyInterpretedCompanion(ctx, e, "composer_phar")
	if err != nil {
		return "", err
	}
	prefix, err := stackmanager.PHPComposerArguments(e.Environment)
	if err != nil {
		return "", err
	}
	for name := range e.Environment.Tools {
		if strings.HasPrefix(name, "php_ext_") {
			if _, err = verifyInterpretedCompanion(ctx, e, name); err != nil {
				return "", err
			}
		}
	}
	prefix = append(prefix, composer)
	detail, err := run(e.Environment.Executable, append(append([]string{}, prefix...), "validate", "--strict", "--no-check-all", "--no-check-publish", "--no-interaction", "--no-plugins")...)
	if err != nil {
		return detail, err
	}
	detail, err = run(e.Environment.Executable, append(append([]string{}, prefix...), "install", "--no-dev", "--prefer-dist", "--no-interaction", "--no-progress", "--no-plugins", "--no-scripts")...)
	if err != nil {
		return detail, err
	}
	if _, err = verifyInterpretedCompanion(ctx, e, "composer_phar"); err != nil {
		return detail, err
	}
	for name := range e.Environment.Tools {
		if strings.HasPrefix(name, "php_ext_") {
			if _, err = verifyInterpretedCompanion(ctx, e, name); err != nil {
				return detail, err
			}
		}
	}
	if !nativeRegularFile(filepath.Join(publish, "vendor", "autoload.php")) {
		return detail, fmt.Errorf("Composer did not produce its runtime autoloader")
	}
	// Composer's generated installed.json may retain the private file:// dist
	// URLs. Remove that installer-only catalogue; installed.php/autoload remain.
	if err = os.Remove(filepath.Join(publish, "vendor", "composer", "installed.json")); err != nil && !os.IsNotExist(err) {
		return detail, err
	}
	// Temporary local download locations are not portable package metadata.
	for _, name := range []string{"composer.lock", "composer-dist.lock.json"} {
		if err = os.Remove(filepath.Join(publish, name)); err != nil && !os.IsNotExist(err) {
			return detail, err
		}
	}
	return detail, nil
}

func preflightComposerManifest(ctx context.Context, a Artifact, e PlanExecution) error {
	if tool, ok := e.Environment.Tools["composer_phar"]; !ok || !filepath.IsAbs(tool.Path) || tool.SHA256 == "" {
		return fmt.Errorf("prepare this PHP environment with profile_id multidex.php/composer-http to pin Composer")
	}
	if _, err := stackmanager.PHPComposerArguments(e.Environment); err != nil {
		return err
	}
	raw, err := readInterpretedSource(ctx, a, "composer.json")
	if err != nil {
		return err
	}
	var manifest map[string]any
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	for _, name := range []string{"repositories", "scripts"} {
		if _, ok := manifest[name]; ok {
			return fmt.Errorf("the locked Composer profile does not execute %s; use registry packages without custom installers", name)
		}
	}
	if config, ok := manifest["config"].(map[string]any); ok {
		for _, name := range []string{"vendor-dir", "bin-dir", "allow-plugins", "secure-http", "disable-tls", "platform", "platform-check"} {
			if _, ok := config[name]; ok {
				return fmt.Errorf("Composer config %s conflicts with the host-managed build policy", name)
			}
		}
	}
	for _, file := range a.Files {
		if strings.HasPrefix(strings.ToLower(file.Path), "vendor/") {
			return fmt.Errorf("submit locked dependencies, not an authored vendor directory")
		}
	}
	return nil
}
