// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

// SourceInspection separates archived project sources from runtime payload.
// Script/frontend files may remain editable in an omitted-source distribution,
// but their presence never reconstructs a missing native project or build plan.
type SourceInspection struct {
	Status                   string `json:"status"`
	DistributionPolicy       string `json:"distribution_policy,omitempty"`
	EditableProjectAvailable bool   `json:"editable_project_available"`
	Reason                   string `json:"reason,omitempty"`
	ManifestPath             string `json:"manifest_path"`
	PortableRecipePath       string `json:"portable_recipe_path,omitempty"`
	BuildSpecAvailable       bool   `json:"build_spec_available"`
	BuildRecipeSHA256        string `json:"build_recipe_sha256,omitempty"`
	SnapshotSHA256           string `json:"snapshot_sha256,omitempty"`
	EditableTextFiles        int    `json:"editable_text_files"`
	PreservedBinaryFiles     int    `json:"preserved_binary_files"`
}

func InspectSources(a Artifact) SourceInspection {
	info := SourceInspection{Status: "unknown", ManifestPath: "manifest.json", BuildSpecAvailable: a.BuildSpec != nil}
	for _, file := range a.Files {
		if file.Path == ".multidex-project.json" {
			info.PortableRecipePath = file.Path
		}
		if file.Text && file.Editable {
			info.EditableTextFiles++
		}
		if !file.Text {
			info.PreservedBinaryFiles++
		}
	}
	if p := a.Manifest.Package; p != nil {
		info.DistributionPolicy = p.Source.Policy
		info.BuildRecipeSHA256 = p.Build.RecipeSHA256
		info.SnapshotSHA256 = p.Source.SnapshotSHA256
		switch p.Source.Policy {
		case "include":
			info.Status = "included"
			info.EditableProjectAvailable = true
		case "omit":
			info.Status = "omitted"
			info.Reason = "Editable project sources were omitted. Remaining runtime files do not provide a complete source project."
		}
	} else {
		info.Reason = "This legacy package does not declare whether its complete editable project is included."
	}
	// A locally authored plan may retain its original sourcegit tree even when
	// the distribution omits it. Imported package declarations do not create one.
	if a.Kind != "source" && a.BuildSpec != nil {
		info.EditableProjectAvailable = true
	}
	return info
}
