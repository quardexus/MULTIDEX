// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qdex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Dependency identifies another installed package by its exact registered name.
// It does not grant an API capability or describe an external OS runtime.
type Dependency struct {
	Name       string `json:"name"`
	Required   bool   `json:"required"`
	MinVersion string `json:"min_version,omitempty"`
}

// Dependencies is a signed, bounded package declaration. Omission is supported
// for existing packages; an explicit declaration must be an array, never null.
type Dependencies []Dependency

const MaxDependencies = 64

var dependencyName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
var dependencyVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

func (d *Dependency) UnmarshalJSON(raw []byte) error {
	var value struct {
		Name       string  `json:"name"`
		Required   *bool   `json:"required"`
		MinVersion *string `json:"min_version,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("invalid package dependency: %w", err)
	}
	if value.Required == nil {
		return fmt.Errorf("package dependency required must be an explicit boolean")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if _, exists := fields["min_version"]; exists && (value.MinVersion == nil || *value.MinVersion == "") {
		return fmt.Errorf("package dependency min_version must be a non-empty SemVer string")
	}
	item := Dependency{Name: value.Name, Required: *value.Required}
	if value.MinVersion != nil {
		item.MinVersion = *value.MinVersion
	}
	if err := ValidateDependencies("", Dependencies{item}); err != nil {
		return err
	}
	*d = item
	return nil
}

func (d *Dependencies) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return fmt.Errorf("package dependencies must be an array")
	}
	var items []Dependency
	if err := json.Unmarshal(raw, &items); err != nil {
		return err
	}
	if err := ValidateDependencies("", items); err != nil {
		return err
	}
	*d = items
	return nil
}

// ValidateDependencies rejects ambiguous declarations instead of normalizing
// names or silently dropping malformed entries. owner is the package name.
func ValidateDependencies(owner string, dependencies []Dependency) error {
	if len(dependencies) > MaxDependencies {
		return fmt.Errorf("package dependencies exceeds limit of %d", MaxDependencies)
	}
	seen := make(map[string]bool, len(dependencies))
	for _, dependency := range dependencies {
		if !dependencyName.MatchString(dependency.Name) {
			return fmt.Errorf("invalid package dependency name %q", dependency.Name)
		}
		if dependency.Name == owner {
			return fmt.Errorf("package %q cannot depend on itself", owner)
		}
		if seen[dependency.Name] {
			return fmt.Errorf("duplicate package dependency %q", dependency.Name)
		}
		seen[dependency.Name] = true
		if dependency.MinVersion != "" && !ValidDependencyVersion(dependency.MinVersion) {
			return fmt.Errorf("package dependency %q min_version must be SemVer", dependency.Name)
		}
	}
	return nil
}

// ValidDependencyVersion accepts strict SemVer, including prerelease/build
// identifiers. Ranges, prefixes, whitespace and numeric leading zeroes fail.
func ValidDependencyVersion(version string) bool {
	if len(version) > 128 {
		return false
	}
	parts := dependencyVersion.FindStringSubmatch(version)
	if parts == nil {
		return false
	}
	for _, part := range strings.Split(parts[4], ".") {
		if numericIdentifier(part) && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

// SatisfiesMinimum compares SemVer precedence, not lexical order. With no
// minimum, any installed version satisfies this part of the declaration.
// Invalid installed versions cannot prove a declared minimum was met.
func SatisfiesMinimum(installed, minimum string) bool {
	if minimum == "" {
		return true
	}
	if !ValidDependencyVersion(installed) || !ValidDependencyVersion(minimum) {
		return false
	}
	a, b := dependencyVersion.FindStringSubmatch(installed), dependencyVersion.FindStringSubmatch(minimum)
	for i := 1; i <= 3; i++ {
		if result := compareNumericIdentifier(a[i], b[i]); result != 0 {
			return result > 0
		}
	}
	if a[4] == b[4] {
		return true
	}
	if a[4] == "" || b[4] == "" {
		return a[4] == ""
	}
	ap, bp := strings.Split(a[4], "."), strings.Split(b[4], ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] == bp[i] {
			continue
		}
		an, bn := numericIdentifier(ap[i]), numericIdentifier(bp[i])
		if an && bn {
			return compareNumericIdentifier(ap[i], bp[i]) > 0
		}
		if an != bn {
			return !an
		}
		return ap[i] > bp[i]
	}
	return len(ap) >= len(bp)
}

func numericIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func compareNumericIdentifier(a, b string) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}
