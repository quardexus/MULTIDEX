// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package strictjson reads JSON of another program that must mean one thing only.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// How deep a value may be nested.
const (
	checkDepth  = 128
	decodeDepth = 64
)

// Check refuses JSON in which a key repeats: readers disagree about the value
// that counts then. Keys that differ only in case are two keys.
func Check(raw []byte) error {
	return check(raw, checkDepth, func(key string) string { return key })
}

// CheckFold refuses JSON in which a key repeats even when differing only in case.
func CheckFold(raw []byte) error {
	return check(raw, checkDepth, strings.ToLower)
}

// Decode reads exactly one value into dst. It refuses unknown fields and keys
// that repeat, also in another case: encoding/json would let the last one win.
func Decode(raw []byte, dst any) error {
	if err := check(raw, decodeDepth, strings.ToLower); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func check(raw []byte, depth int, name func(key string) string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := unique(decoder, name, depth); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one JSON value")
	}
	return nil
}

func unique(decoder *json.Decoder, name func(key string) string, left int) error {
	if left < 0 {
		return errors.New("the JSON is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	open, compound := token.(json.Delim)
	if !compound {
		return nil
	}
	keys := map[string]bool{}
	for decoder.More() {
		if open == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			known := name(key.(string)) // the decoder allows no other key
			if keys[known] {
				return fmt.Errorf("the key %q repeats", key)
			}
			keys[known] = true
		}
		if err := unique(decoder, name, left-1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}
