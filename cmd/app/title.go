// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"strings"
	"unicode"
)

// moduleDisplayTitle preserves the legacy strings.Title output for existing
// module slugs without relying on the deprecated standard-library helper.
func moduleDisplayTitle(slug string) string {
	text := strings.ReplaceAll(slug, "-", " ")
	previous := rune(' ')
	return strings.Map(func(current rune) rune {
		if legacyTitleSeparator(previous) {
			current = unicode.ToTitle(current)
		}
		previous = current
		return current
	}, text)
}

func legacyTitleSeparator(r rune) bool {
	if r <= unicode.MaxASCII {
		return !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	}
	return unicode.IsSpace(r)
}
