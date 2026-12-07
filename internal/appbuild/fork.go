// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"encoding/json"

	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/installer"
)

// ForkManifest preserves the package recipe and rewrites only structural self
// references. Source code is copied verbatim; caller changes handle authored
// titles or hardcoded aliases without unsafe global text replacements.
func ForkManifest(source installer.Manifest, app string) (installer.Manifest, error) {
	raw, err := json.Marshal(source)
	if err != nil {
		return installer.Manifest{}, err
	}
	var m installer.Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	m.Name, m.DisplayName, m.Version, m.BasedOn = app, app, "0.1.0", ""
	if m.API != nil {
		for i := range m.API.Uses {
			if m.API.Uses[i].App == source.Name {
				m.API.Uses[i].App = app
			}
		}
		for i := range m.API.Skills {
			for j := range m.API.Skills[i].Steps {
				if m.API.Skills[i].Steps[j].App == source.Name {
					m.API.Skills[i].Steps[j].App = app
				}
			}
		}
		m.API, _, err = appcontract.ValidateContracts(app, m.API)
	}
	return m, err
}
