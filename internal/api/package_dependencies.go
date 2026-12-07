// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
)

// Package dependencies describe installed packages, independently of the
// capability permissions in api.uses and the OS tools in runtime.dependencies.
// A stopped installed dependency satisfies this contract; it is never started
// or downloaded implicitly by a dependency check.
type packageDependencyIssue struct {
	Name             string `json:"name"`
	Required         bool   `json:"required"`
	Reason           string `json:"reason"`
	MinVersion       string `json:"min_version,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
}

type packageDependencyReport struct {
	Name   string                   `json:"name"`
	Issues []packageDependencyIssue `json:"issues"`
}

type packageDependencyError struct{ Report packageDependencyReport }

func (e *packageDependencyError) Error() string {
	names := []string{}
	for _, issue := range e.Report.Issues {
		if issue.Required {
			name := issue.Name
			if issue.MinVersion != "" {
				name += " >= " + issue.MinVersion
			}
			names = append(names, name)
		}
	}
	return fmt.Sprintf("cannot start %s: required package dependencies unavailable: %s", e.Report.Name, strings.Join(names, ", "))
}

type dependencyManifest struct {
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	Dependencies qdex.Dependencies `json:"dependencies"`
}

// Read only the signed dependency fields. Older installed packages may contain
// legacy unrelated fields accepted by their original installer. The dependency
// declaration itself always uses the current strict QBOX decoder.
func (s *Server) readDependencyManifest(name string) (dependencyManifest, error) {
	var manifest dependencyManifest
	directory := filepath.Join(s.installedAppsDir(), name)
	if _, err := os.Lstat(directory); err != nil {
		return manifest, err
	}
	var data []byte
	var err error
	if s.moduleLineages != nil {
		lineage, ok := s.moduleLineages.entry(name)
		if !ok || lineage.Tombstoned || lineage.AuthorKey == "" {
			return manifest, errors.New("package activation receipt unavailable")
		}
		raw, decodeErr := base64.RawURLEncoding.DecodeString(lineage.Revision)
		if decodeErr != nil || len(raw) != sha256.Size {
			return manifest, errors.New("invalid package activation receipt")
		}
		var digest [sha256.Size]byte
		copy(digest[:], raw)
		data, err = installer.ReadVerifiedInstalledFileBoundedForIdentity(directory, "manifest.json", installer.MaxManifestBytes, digest, lineage.AuthorKey)
	} else {
		data, err = installer.ReadVerifiedInstalledFileBounded(directory, "manifest.json", installer.MaxManifestBytes)
	}
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, err
	}
	if manifest.Name != filepath.Base(filepath.Clean(directory)) {
		return manifest, errors.New("package manifest name differs from its installed alias")
	}
	return manifest, qdex.ValidateDependencies(manifest.Name, manifest.Dependencies)
}

func (s *Server) checkPackageDependencies(name string) packageDependencyReport {
	report := packageDependencyReport{Name: name, Issues: []packageDependencyIssue{}}
	manifest, err := s.readDependencyManifest(name)
	if errors.Is(err, os.ErrNotExist) {
		// Approved standalone commands have no QBOX declaration. Their launch
		// approval is checked separately before this function is called.
		return report
	}
	if err != nil {
		report.Issues = append(report.Issues, packageDependencyIssue{Name: name, Required: true, Reason: "invalid_manifest"})
		return report
	}
	for _, dep := range manifest.Dependencies {
		issue := packageDependencyIssue{Name: dep.Name, Required: dep.Required, MinVersion: dep.MinVersion}
		if s.dexus == nil {
			issue.Reason = "missing"
		} else if configured, err := s.dexus.GetModuleConfig(dep.Name); err != nil {
			issue.Reason = "missing"
		} else {
			installed, err := s.readDependencyManifest(dep.Name)
			if errors.Is(err, os.ErrNotExist) {
				issue.Reason = "missing"
			} else if err != nil || configured.Version != installed.Version {
				issue.Reason = "invalid_manifest"
			} else if !qdex.SatisfiesMinimum(installed.Version, dep.MinVersion) {
				issue.Reason = "version_mismatch"
				issue.InstalledVersion = installed.Version
			}
		}
		if issue.Reason != "" {
			report.Issues = append(report.Issues, issue)
		}
	}
	return report
}

func (s *Server) rememberDependencyReport(report packageDependencyReport) {
	s.packageDependenciesMu.Lock()
	previous := s.packageDependencyAlerts[report.Name]
	changed := previous == nil && len(report.Issues) > 0 || previous != nil && !reflect.DeepEqual(*previous, report)
	if len(report.Issues) == 0 {
		delete(s.packageDependencyAlerts, report.Name)
	} else {
		if s.packageDependencyAlerts == nil {
			s.packageDependencyAlerts = make(map[string]*packageDependencyReport)
		}
		s.packageDependencyAlerts[report.Name] = &report
	}
	s.packageDependenciesMu.Unlock()
	if changed && s.bus != nil {
		s.bus.Publish("module_dependencies", report)
	}
}

func (s *Server) validatePackageDependencies(name string) error {
	report := s.checkPackageDependencies(name)
	s.rememberDependencyReport(report)
	for _, issue := range report.Issues {
		if issue.Required {
			return &packageDependencyError{Report: report}
		}
	}
	return nil
}

func (s *Server) validateModuleLaunch(name string) error {
	if err := s.validateManagedModulePayload(name); err != nil {
		return err
	}
	return s.validatePackageDependencies(name)
}

// Replay only attempted launches, including autostart attempts before a shell
// connected. Recheck retained reports so installation/removal/version changes
// resolve them without either launching modules or flooding dormant apps.
func (s *Server) dependencyAlertSnapshot() []packageDependencyReport {
	s.packageDependenciesMu.Lock()
	pending := make(map[string]*packageDependencyReport, len(s.packageDependencyAlerts))
	for name, report := range s.packageDependencyAlerts {
		pending[name] = report
	}
	s.packageDependenciesMu.Unlock()
	out := []packageDependencyReport{}
	for name, previous := range pending {
		current := s.checkPackageDependencies(name)
		if s.dexus != nil {
			if _, err := s.dexus.GetModuleConfig(name); err != nil {
				current.Issues = []packageDependencyIssue{}
			}
		}
		s.packageDependenciesMu.Lock()
		// A concurrent launch is authoritative over this older read snapshot.
		if s.packageDependencyAlerts[name] == previous {
			if len(current.Issues) == 0 {
				delete(s.packageDependencyAlerts, name)
			} else {
				s.packageDependencyAlerts[name] = &current
			}
		}
		if report := s.packageDependencyAlerts[name]; report != nil {
			out = append(out, *report)
		}
		s.packageDependenciesMu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func writePackageDependencyError(w http.ResponseWriter, err error) bool {
	var dependencyError *packageDependencyError
	if !errors.As(err, &dependencyError) {
		return false
	}
	jsonStatus(w, http.StatusConflict, map[string]interface{}{
		"error": dependencyError.Error(), "code": "package_dependencies_missing", "dependency_report": dependencyError.Report,
	})
	return true
}
