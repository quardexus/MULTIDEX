// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

func plannedDotnetRuntimeRequirements(config string, environment stackmanager.Environment) ([]qdex.Requirement, error) {
	type framework struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	var value struct {
		Runtime struct {
			Framework  *framework  `json:"framework"`
			Frameworks []framework `json:"frameworks"`
		} `json:"runtimeOptions"`
	}
	raw, err := readRegular(context.Background(), config, 1<<20)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	frameworks := value.Runtime.Frameworks
	if value.Runtime.Framework != nil {
		frameworks = append(frameworks, *value.Runtime.Framework)
	}
	if len(frameworks) == 0 || len(frameworks) > 2 {
		return nil, fmt.Errorf("framework-dependent publish must declare the required .NET frameworks")
	}
	seen := map[string]bool{}
	result := []qdex.Requirement{}
	for _, f := range frameworks {
		id := map[string]string{"Microsoft.NETCore.App": "dotnet", "Microsoft.AspNetCore.App": "dotnet-aspnet"}[f.Name]
		selected := stackmanager.SelectDotnetRuntime(environment, id, f.Version)
		if id == "" || seen[id] || selected == "" {
			return nil, fmt.Errorf("published framework %s %s is not verified in the pinned .NET environment", f.Name, f.Version)
		}
		seen[id] = true
		result = append(result, qdex.Requirement{ID: id, Version: selected, Required: true})
	}
	if !seen["dotnet"] {
		return nil, fmt.Errorf("framework-dependent publish must declare Microsoft.NETCore.App")
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	// Publish records a minimum patch. Bind the generated launch to the actual
	// verified runtime and disable implicit roll-forward at installation.
	var document map[string]any
	if err = json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	options, _ := document["runtimeOptions"].(map[string]any)
	bind := func(v any) {
		if f, ok := v.(map[string]any); ok {
			for _, req := range result {
				if map[string]string{"Microsoft.NETCore.App": "dotnet", "Microsoft.AspNetCore.App": "dotnet-aspnet"}[fmt.Sprint(f["name"])] == req.ID {
					f["version"] = req.Version
				}
			}
		}
	}
	bind(options["framework"])
	if values, ok := options["frameworks"].([]any); ok {
		for _, f := range values {
			bind(f)
		}
	}
	options["rollForward"] = "Disable"
	updated, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(config, updated, 0600); err != nil {
		return nil, err
	}
	return result, nil
}
