// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var (
	memberNameRE  = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	appNameRE     = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	httpBaseRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9/_-]{0,127}$`)
	errorCodeRE   = regexp.MustCompile(`^[a-z0-9_]{1,48}$`)
	templateRefRE = regexp.MustCompile(`^\$(?:input(?:\.[A-Za-z0-9_-]+)*|steps\.([a-z0-9_]{1,32})\.result(?:\.[A-Za-z0-9_-]+)*)$`)
	reservedApps  = map[string]bool{
		"app": true, "apps": true, "agent": true, "agents": true, "qdex": true, "mdx": true,
		"multidex": true, "peer": true, "ui": true, "bus": true, "self": true,
		"providers": true, "cron": true,
		"modules": true, "info": true, "p2p": true, "dexus": true, "plexus": true,
	}
)

// IsReservedAppName reports whether name is reserved by the host or embedded engine.
func IsReservedAppName(name string) bool {
	return reservedApps[strings.ToLower(strings.TrimSpace(name))]
}

func cloneDeclaration(in *Declaration) (*Declaration, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, invalid("unsupported_schema", "$", "API declaration is not JSON encodable")
	}
	if len(raw) > MaxDeclarationBytes {
		return nil, invalid("schema_too_large", "$", "API declaration exceeds %d bytes", MaxDeclarationBytes)
	}
	var out Declaration
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, invalid("unsupported_schema", "$", "API declaration cannot be decoded: %v", err)
	}
	return &out, nil
}

func validateDeclarationHeader(app string, declaration *Declaration) error {
	if reservedApps[app] {
		return invalid("reserved_name", "$", "application name %q is reserved", app)
	}
	if !appNameRE.MatchString(app) {
		return invalid("bad_name", "$", "invalid application name %q", app)
	}
	if !IsSupportedVersion(declaration.Version) {
		return invalid("unsupported_version", "$.version", "unsupported Multidex standard version %q; supported versions are %q and %q", declaration.Version, StandardVersion, StandardVersion1_1)
	}
	if err := validateConsoleContract(declaration); err != nil {
		return err
	}
	if declaration.Transport != "frame" && declaration.Transport != "http" {
		return invalid("bad_transport", "$.transport", "transport must be frame or http")
	}
	if declaration.Transport == "http" {
		if !httpBaseRE.MatchString(declaration.HTTPBase) || strings.Contains(declaration.HTTPBase, "..") || strings.Contains(declaration.HTTPBase, "//") {
			return invalid("bad_http_base", "$.http_base", "http_base must be a relative lowercase path")
		}
		if declaration.StartOnCall || declaration.Background {
			return invalid("bad_transport", "$", "start_on_call and background are only valid for frame transport")
		}
	} else if declaration.HTTPBase != "" {
		return invalid("bad_http_base", "$.http_base", "http_base is only valid for http transport")
	}
	return nil
}

func validateConsoleContract(declaration *Declaration) error {
	c := declaration.Console
	if c == nil {
		return nil
	}
	if declaration.Version != StandardVersion1_1 {
		return invalid("unsupported_console_version", "$.console", "console contract requires Multidex standard version %s", StandardVersion1_1)
	}
	if !c.Supported {
		if c.Mode != "" || c.Renderer != "" {
			return invalid("bad_console", "$.console", "mode and renderer must be empty when console.supported is false")
		}
		if len(c.Features) > 0 {
			return invalid("bad_console", "$.console.features", "features must be empty when console.supported is false")
		}
		return nil
	}
	if c.Mode == "" {
		c.Mode = "native"
	}
	if c.Mode != "native" {
		return invalid("bad_console", "$.console.mode", "console mode must be %q when supported", "native")
	}
	if c.Renderer == "" {
		c.Renderer = "pseudographic"
	}
	if c.Renderer != "pseudographic" && c.Renderer != "plain" {
		return invalid("bad_console", "$.console.renderer", "console renderer must be pseudographic or plain")
	}
	if c.Endpoint != "" && (!strings.HasPrefix(c.Endpoint, "/") || strings.Contains(c.Endpoint, "..") || strings.Contains(c.Endpoint, "//") || len(c.Endpoint) > 128) {
		return invalid("bad_console", "$.console.endpoint", "console endpoint must be a clean relative root path")
	}
	if len(c.Features) > MaxConsoleFeatures {
		return invalid("bad_console", "$.console.features", "at most %d console features are allowed", MaxConsoleFeatures)
	}
	seen := make(map[string]bool, len(c.Features))
	for i, feat := range c.Features {
		if !memberNameRE.MatchString(feat) {
			return invalid("bad_console", "$.console.features", "invalid console feature token %q at index %d", feat, i)
		}
		if seen[feat] {
			return invalid("bad_console", "$.console.features", "duplicate console feature %q", feat)
		}
		seen[feat] = true
	}
	return nil
}

func validateDeclarationLimits(declaration *Declaration) error {
	if len(declaration.Tools) > MaxTools {
		return invalid("too_many_tools", "$.tools", "at most %d tools are allowed", MaxTools)
	}
	if len(declaration.Skills) > MaxSkills {
		return invalid("too_many_skills", "$.skills", "at most %d skills are allowed", MaxSkills)
	}
	if len(declaration.Events) > MaxEvents {
		return invalid("too_many_events", "$.events", "at most %d events are allowed", MaxEvents)
	}
	if len(declaration.Uses) > MaxUses {
		return invalid("too_many_uses", "$.uses", "at most %d uses entries are allowed", MaxUses)
	}
	return nil
}
