// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// DecodePackageManifest is the explicit dual-version reader. Legacy callers of
// ValidateVersion remain v1-only until their installation path adopts this API.
func DecodePackageManifest(raw []byte) (*ManifestDocument, error) {
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return nil, errors.New("manifest size is outside limits")
	}
	if err := uniqueJSON(raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("manifest must be an object")
	}
	var d ManifestDocument
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	if _, ok := fields["format_version"]; ok && d.FormatVersion == "" {
		return nil, errors.New("explicit format_version must be nonempty")
	}
	if d.FormatVersion == "" {
		d.FormatVersion = Version
	}
	if d.FormatVersion != Version && d.FormatVersion != Version2 {
		return nil, fmt.Errorf("unsupported QBOX format %q", d.FormatVersion)
	}
	if !dependencyName.MatchString(d.Name) || strings.TrimSpace(d.Version) == "" {
		return nil, errors.New("manifest identity is missing or invalid")
	}
	if rawCompat, ok := fields["compatibility"]; ok {
		var c Compatibility
		if err := decodeClosed(rawCompat, &c); err != nil {
			return nil, fmt.Errorf("compatibility: %w", err)
		}
		var declared map[string]json.RawMessage
		_ = json.Unmarshal(rawCompat, &declared)
		if _, ok := declared["targets"]; ok && len(c.Targets) == 0 {
			return nil, errors.New("explicit compatibility targets must be nonempty")
		}
		if _, ok := declared["required_features"]; ok && len(c.RequiredFeatures) == 0 {
			return nil, errors.New("explicit required_features must be nonempty")
		}
		if _, ok := declared["min_host_version"]; ok && c.MinHostVersion == "" {
			return nil, errors.New("explicit min_host_version must be nonempty")
		}
		if err := validateCompatibility(&c, d.FormatVersion == Version2); err != nil {
			return nil, err
		}
		d.Compatibility = &c
	}
	if d.FormatVersion == Version2 {
		if !ValidDependencyVersion(d.Version) {
			return nil, errors.New("QBOX2 application version must be strict SemVer")
		}
		if len(d.Executable) > 0 || d.Command != "" {
			return nil, errors.New("QBOX2 launch must not have a parallel legacy executable/command")
		}
		if d.Compatibility == nil {
			return nil, errors.New("QBOX2 compatibility is required")
		}
		if _, present := fields["platforms"]; present {
			if len(d.Platforms) == 0 {
				return nil, errors.New("QBOX2 platforms must be nonempty when declared")
			}
			if err := tokenList(d.Platforms, 3, func(s string) bool { return s == "windows" || s == "linux" || s == "darwin" }); err != nil {
				return nil, err
			}
			for _, target := range d.Compatibility.Targets {
				if !containsString(d.Platforms, TargetOS(target)) {
					return nil, errors.New("platforms contradict exact compatibility targets")
				}
			}
		}
		var p PackageV2
		if err := decodeClosed(fields["package"], &p); err != nil {
			return nil, fmt.Errorf("package: %w", err)
		}
		if err := ValidatePackageV2(&p, d.Compatibility); err != nil {
			return nil, err
		}
		if d.Index != "" {
			if !SafePackagePath(d.Index) {
				return nil, errors.New("invalid frontend index")
			}
			found := false
			for _, a := range p.Artifacts {
				if a.Path == d.Index && a.Role == "frontend" {
					found = true
				}
			}
			if !found {
				return nil, errors.New("frontend index must be a declared frontend artifact")
			}
		}
		for _, component := range p.Components {
			if component.Role == "frontend" && d.Index == "" {
				return nil, errors.New("frontend component requires an index artifact")
			}
		}
		if rawDependencies, ok := fields["dependencies"]; ok {
			var deps Dependencies
			if err := json.Unmarshal(rawDependencies, &deps); err != nil {
				return nil, err
			}
			if err := ValidateDependencies(d.Name, deps); err != nil {
				return nil, err
			}
		}
		d.Package = &p
	} else if _, present := fields["package"]; present {
		return nil, errors.New("package block requires format_version 2.0")
	}
	d.Raw = append(json.RawMessage(nil), raw...)
	return &d, nil
}

// EncodeManifestV2 creates bytes for a NEW build; it never mutates base or an
// installed archive. The caller must increment its application version and
// validate explicit user authority for an omit source policy before calling.
func EncodeManifestV2(base json.RawMessage, p PackageV2, c Compatibility) ([]byte, error) {
	if len(base) == 0 || len(base) > MaxManifestBytes {
		return nil, errors.New("invalid base manifest size")
	}
	if err := uniqueJSON(base); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil || fields == nil {
		return nil, errors.New("base manifest must be an object")
	}
	if p.Source.Policy == "" {
		p.Source.Policy = "include"
	}
	if err := ValidatePackageV2(&p, &c); err != nil {
		return nil, err
	}
	fields["format_version"] = json.RawMessage(`"2.0"`)
	fields["package"], _ = json.Marshal(p)
	fields["compatibility"], _ = json.Marshal(c)
	delete(fields, "command")
	delete(fields, "executable")
	raw, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, err := DecodePackageManifest(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func decodeClosed(raw []byte, target any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("object is required")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	return requireFields(raw, reflect.TypeOf(target).Elem())
}

// Go zero values cannot distinguish omitted booleans, arrays and numbers. Check
// required wire fields in addition to typed decoding, including nested objects.
func requireFields(raw []byte, typ reflect.Type) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("explicit null is not allowed")
	}
	if typ == reflect.TypeOf(json.RawMessage{}) {
		return nil
	}
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return errors.New("object required")
		}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")
			if tag[0] == "-" {
				continue
			}
			value, present := obj[tag[0]]
			if !present {
				if len(tag) == 1 {
					return fmt.Errorf("missing required field %s", tag[0])
				}
				continue
			}
			if err := requireFields(value, f.Type); err != nil {
				return fmt.Errorf("%s: %w", tag[0], err)
			}
		}
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil || items == nil {
			return errors.New("array required")
		}
		for _, item := range items {
			if err := requireFields(item, typ.Elem()); err != nil {
				return err
			}
		}
	case reflect.Map:
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return errors.New("object required")
		}
		for _, item := range obj {
			if err := requireFields(item, typ.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}

func uniqueJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var read func(int) error
	read = func(depth int) error {
		if depth > 128 {
			return errors.New("JSON nesting exceeds limit")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate JSON key")
				}
				seen[name] = true
				if err := read(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := read(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("invalid JSON delimiter")
		}
		_, err = d.Token()
		return err
	}
	if err := read(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}
