// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"

	"github.com/quardexus/multidex/internal/installer"
)

// moduleNameRe validates module names before they touch the filesystem.
var moduleNameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var moduleVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+([-.+][A-Za-z0-9.-]+)?$`)

func (s *Server) readInstalledManifest(name string) (*installer.Manifest, error) {
	return installer.ReadInstalledManifest(filepath.Join(s.installedAppsDir(), name))
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, limit int64, target interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request must contain exactly one JSON object")
		}
		return fmt.Errorf("trailing request data: %w", err)
	}
	return nil
}
