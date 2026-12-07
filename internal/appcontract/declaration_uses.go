// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"fmt"
	"strings"
)

func validateUses(uses []Use) (map[string]bool, error) {
	exactUses := map[string]bool{}
	for i, use := range uses {
		path := fmt.Sprintf("$.uses[%d]", i)
		if !appNameRE.MatchString(use.App) {
			return nil, invalid("bad_name", path+".app", "invalid target application %q", use.App)
		}
		if len(use.Tools) == 0 {
			return nil, invalid("bad_use", path+".tools", "uses.tools must not be empty")
		}
		if strings.TrimSpace(use.Why) == "" || len([]rune(use.Why)) > 300 {
			return nil, invalid("bad_use", path+".why", "uses.why must contain 1..300 characters")
		}
		seen := map[string]bool{}
		for j, name := range use.Tools {
			if name != "*" && !memberNameRE.MatchString(name) {
				return nil, invalid("bad_name", fmt.Sprintf("%s.tools[%d]", path, j), "invalid used tool %q", name)
			}
			if seen[name] {
				return nil, invalid("duplicate_name", fmt.Sprintf("%s.tools[%d]", path, j), "duplicate used tool %q", name)
			}
			seen[name] = true
			if name != "*" {
				exactUses[use.App+"\x00"+name] = true
			}
		}
	}
	return exactUses, nil
}
