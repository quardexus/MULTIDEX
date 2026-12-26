// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"path"
	"strings"
)

var utf8BOM = []byte("\xef\xbb\xbf")

// relaxedJSON turns the JSON of configuration files into plain JSON: without a
// byte order mark, comments and commas before a closing bracket.
func relaxedJSON(raw []byte) []byte {
	raw = bytes.TrimPrefix(raw, utf8BOM)
	out := make([]byte, 0, len(raw))
	comma := -1 // a comma that nothing but space followed yet
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			end := i + 1
			for end < len(raw) && raw[end] != '"' {
				if raw[end] == '\\' {
					end++
				}
				end++
			}
			end = min(end+1, len(raw))
			out, comma, i = append(out, raw[i:end]...), -1, end-1
		case bytes.HasPrefix(raw[i:], []byte("//")):
			for i+1 < len(raw) && raw[i+1] != '\n' {
				i++
			}
		case bytes.HasPrefix(raw[i:], []byte("/*")):
			end := bytes.Index(raw[i+2:], []byte("*/"))
			if end < 0 {
				return append(out, raw[i:]...) // stays invalid
			}
			i += end + 3
		default:
			if (c == '}' || c == ']') && comma >= 0 {
				out[comma] = ' '
			}
			if c == ',' {
				comma = len(out)
			} else if !bytes.ContainsRune([]byte(" \t\r\n"), rune(c)) {
				comma = -1
			}
			out = append(out, c)
		}
	}
	return out
}

// toolConfiguration recognises files that compilers and editors read with
// comments and that no app serves.
func toolConfiguration(name string) bool {
	base := strings.ToLower(path.Base(name))
	if strings.HasPrefix(base, "tsconfig") || strings.HasPrefix(base, "jsconfig") || strings.HasPrefix(base, "appsettings") {
		return true
	}
	switch base {
	case "launchsettings.json", "babel.config.json", "devcontainer.json", "api-extractor.json", "turbo.json", "biome.json", "deno.json":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.Contains(name, "/.")
}
