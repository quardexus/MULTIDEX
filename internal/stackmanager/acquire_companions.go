// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

func cloneEnvironment(e Environment) Environment {
	e.NativeSDK = cloneNativeSDK(e.NativeSDK)
	if e.Tooling != nil {
		tooling := *e.Tooling
		e.Tooling = &tooling
	}
	if e.Tools != nil {
		tools := make(map[string]ToolExecutable, len(e.Tools))
		for name, tool := range e.Tools {
			tools[name] = tool
		}
		e.Tools = tools
	}
	e.UsedBy = append([]string(nil), e.UsedBy...)
	e.AllowedActions = append([]AllowedAction(nil), e.AllowedActions...)
	return e
}

func requiredCompanions(provider string) []string {
	switch provider {
	case "multidex.node":
		return []string{"npm_cli"}
	case "multidex.python":
		return []string{"pip_module"}
	case "multidex.rust":
		return []string{"cargo", "rust_std"}
	case "multidex.jvm":
		return []string{"java", "jar"}
	case "multidex.cpp":
		return []string{"cmake"}
	}
	return nil
}

// Discovery records real companion files, not PATH promises. Scripts such as
// npm-cli.js are invoked by the selected interpreter, not a command shell.
func discoverCompanions(ctx context.Context, provider, executable string, host Target) (map[string]ToolExecutable, error) {
	result := map[string]ToolExecutable{}
	directory := filepath.Dir(executable)
	if provider == "multidex.php" && host.OS == "windows" {
		for _, name := range []string{"openssl", "zip"} {
			file := filepath.Join(directory, "ext", "php_"+name+".dll")
			if real, err := canonicalExistingPath(file); err == nil {
				if digest, err := fileHash(ctx, real); err == nil {
					result["php_ext_"+name] = ToolExecutable{Path: real, SHA256: digest}
				}
			}
		}
	}
	prefix := filepath.Dir(directory)
	suffix := ""
	if host.OS == "windows" {
		suffix = ".exe"
	}
	for _, name := range requiredCompanions(provider) {
		var candidates []string
		switch name {
		case "rust_std":
			matches, _ := filepath.Glob(filepath.Join(prefix, "lib", "rustlib", acquireRustTriple(host), "lib", "libstd-*.rlib"))
			candidates = append(candidates, matches...)
		case "npm_cli":
			nodeRoots := []string{directory}
			if filepath.Base(directory) == "bin" {
				nodeRoots = append(nodeRoots, prefix)
				// Homebrew installs node into <brewPrefix>/Cellar/<formula>/<ver>/bin/node
				// and places npm either in <cellarPrefix>/libexec/lib/node_modules/npm or
				// in <brewPrefix>/lib/node_modules/npm during post_install. Only trust
				// <brewPrefix> when <brewPrefix>/bin/<node> actually links to this exact
				// Node executable, so an unlinked Cellar keg never borrows another version's npm.
				cellarFormula := filepath.Dir(prefix)
				cellarDir := filepath.Dir(cellarFormula)
				if filepath.Base(cellarDir) == "Cellar" {
					brewPrefix := filepath.Dir(cellarDir)
					if realExec, err := canonicalToolExecutable(executable); err == nil {
						linkedNode := filepath.Join(brewPrefix, "bin", filepath.Base(executable))
						if linkedReal, err := canonicalToolExecutable(linkedNode); err == nil && filepath.Clean(linkedReal) == filepath.Clean(realExec) {
							nodeRoots = append(nodeRoots, brewPrefix)
						}
					}
				}
			}
			for _, root := range nodeRoots {
				for _, relative := range []string{
					"node_modules/npm/bin/npm-cli.js",
					"lib/node_modules/npm/bin/npm-cli.js",
					"libexec/lib/node_modules/npm/bin/npm-cli.js",
					"libexec/npm/bin/npm-cli.js",
					"share/nodejs/npm/bin/npm-cli.js",
				} {
					candidates = append(candidates, filepath.Join(root, filepath.FromSlash(relative)))
				}
			}
			// npm belongs to this Node installation. A global/PATH npm from a
			// different nvm version must not complete a partial selected SDK.
		case "pip_module":
			for _, root := range []string{directory, prefix} {
				candidates = append(candidates, filepath.Join(root, "Lib", "site-packages", "pip", "__main__.py"))
				for _, pattern := range []string{"lib/python*/site-packages/pip/__main__.py", "lib/python*/dist-packages/pip/__main__.py", "lib/python3/dist-packages/pip/__main__.py"} {
					matches, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
					candidates = append(candidates, matches...)
				}
			}
		case "cmake":
			candidates = append(candidates, filepath.Join(directory, "cmake"+suffix))
			candidates = append(candidates, CandidateExecutables(Provider{ExecutableNames: []string{"cmake"}})...)
		default:
			candidates = append(candidates, filepath.Join(directory, name+suffix))
		}
		for _, candidate := range candidates {
			if !filepath.IsAbs(candidate) {
				continue
			}
			real, err := canonicalToolExecutable(candidate)
			if err != nil {
				continue
			}
			info, err := os.Stat(real)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			digest, err := fileHash(ctx, real)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			result[name] = ToolExecutable{Path: real, SHA256: digest}
			break
		}
		if _, ok := result[name]; !ok {
			return nil, &Failure{Code: "incomplete_toolchain", Message: "The selected runtime requires its companion " + name + ". Attach or prepare the complete SDK/runtime distribution."}
		}
	}
	if provider == "multidex.cpp" {
		optional := map[string][]string{"ninja": {"ninja"}, "make": {"make", "mingw32-make"}}
		compiler := strings.TrimSuffix(strings.ToLower(filepath.Base(executable)), ".exe")
		switch compiler {
		case "clang++":
			optional["cc"] = []string{"clang"}
		case "g++":
			optional["cc"] = []string{"gcc"}
		case "cl":
			digest, err := fileHash(ctx, executable)
			if err != nil {
				return nil, err
			}
			result["cc"] = ToolExecutable{Path: executable, SHA256: digest}
		}
		for name, commands := range optional {
			candidates := []string{}
			for _, command := range commands {
				candidates = append(candidates, filepath.Join(directory, command+suffix))
			}
			candidates = append(candidates, CandidateExecutables(Provider{ExecutableNames: commands})...)
			for _, candidate := range candidates {
				if !filepath.IsAbs(candidate) {
					continue
				}
				real, err := canonicalToolExecutable(candidate)
				if err != nil {
					continue
				}
				digest, err := fileHash(ctx, real)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				result[name] = ToolExecutable{Path: real, SHA256: digest}
				break
			}
		}
	}
	profileTools, err := discoverProfileTooling(ctx, executable)
	if err != nil {
		return nil, err
	}
	for name, tool := range profileTools {
		result[name] = tool
	}
	if provider == "multidex.php" && result["composer_phar"].Path == "" {
		candidates := []string{filepath.Join(directory, "composer.phar")}
		candidates = append(candidates, CandidateExecutables(Provider{ExecutableNames: []string{"composer.phar", "composer"}})...)
		for _, candidate := range candidates {
			real, err := canonicalToolExecutable(candidate)
			if err != nil {
				continue
			}
			// A shell wrapper or PHP script importing external Composer libraries
			// is not a self-contained pinned PHAR distribution.
			file, err := os.Open(real)
			if err != nil {
				continue
			}
			header := make([]byte, 64<<10)
			n, _ := file.Read(header)
			file.Close()
			if !strings.Contains(string(header[:n]), "__HALT_COMPILER()") {
				continue
			}
			digest, err := fileHash(ctx, real)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			result["composer_phar"] = ToolExecutable{Path: real, SHA256: digest}
			break
		}
	}
	if provider == "multidex.dotnet" {
		frameworks, err := discoverDotnetRuntimes(ctx, executable)
		if err != nil {
			return nil, err
		}
		for name, tool := range frameworks {
			result[name] = tool
		}
	}
	return result, nil
}
