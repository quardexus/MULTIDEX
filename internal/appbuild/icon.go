// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// The shell caches SVG icons up to this size. Reject unusable build output
// before signing instead of installing an icon the shell cannot display.
const maxSVGIconBytes = 64 << 10

func validateCandidateIcon(ctx context.Context, a Artifact) *Diagnostic {
	if !strings.EqualFold(filepath.Ext(a.Manifest.Icon), ".svg") {
		return nil // Built-in names and existing non-SVG assets retain their contract.
	}
	file, exists := fileByPath(a, a.Manifest.Icon)
	if !exists {
		return nil // The required-file check already reports this case.
	}
	invalid := func(message string) *Diagnostic {
		return &Diagnostic{Code: "invalid_icon", Path: file.Path, Message: message}
	}
	if file.Bytes > maxSVGIconBytes {
		return invalid("SVG icon exceeds 64 KiB; provide a smaller self-contained icon.")
	}
	raw, err := readRegular(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(file.Path)), maxSVGIconBytes)
	if err != nil {
		return invalid("Cannot read SVG icon: " + err.Error())
	}
	if int64(len(raw)) != file.Bytes || digestBytes(raw) != file.SHA256 {
		return invalid("SVG icon changed after the candidate was indexed.")
	}
	if err = validateSVGIcon(raw); err != nil {
		return invalid("Provide a valid SVG icon: " + err.Error())
	}
	return nil
}

// This is a format check, not an SVG sanitizer or a judgement of its artwork.
// Width/height-only SVGs are valid; viewBox is recommended, not mandatory.
func validateSVGIcon(raw []byte) error {
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	depth, roots := 0, 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if roots != 1 || depth != 0 {
				return fmt.Errorf("one complete svg root element is required")
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots != 1 || token.Name.Local != "svg" || token.Name.Space != "http://www.w3.org/2000/svg" {
					return fmt.Errorf("one svg root element with xmlns=\"http://www.w3.org/2000/svg\" is required")
				}
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(token)) != 0 {
				return fmt.Errorf("text outside the svg root element is not allowed")
			}
		}
	}
}
