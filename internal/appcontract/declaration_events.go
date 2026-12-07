// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"fmt"
	"strings"
)

func validateEvents(events []Event, readTools map[string]bool) error {
	eventNames := map[string]bool{}
	for i := range events {
		event := &events[i]
		path := fmt.Sprintf("$.events[%d]", i)
		if !memberNameRE.MatchString(event.Name) {
			return invalid("bad_name", path+".name", "invalid event name %q", event.Name)
		}
		if eventNames[event.Name] {
			return invalid("duplicate_name", path+".name", "duplicate event %q", event.Name)
		}
		eventNames[event.Name] = true
		if n := len([]rune(strings.TrimSpace(event.Description))); n < 8 || n > 512 {
			return invalid("missing_description", path+".description", "description must contain 8..512 characters")
		}
		if err := ValidateSchema(event.Payload, path+".payload"); err != nil {
			return err
		}
		seen := map[string]bool{}
		for j, affected := range event.Affects {
			if !readTools[affected] {
				return invalid("bad_affects", fmt.Sprintf("%s.affects[%d]", path, j), "affects must name a declared read tool")
			}
			if seen[affected] {
				return invalid("duplicate_name", fmt.Sprintf("%s.affects[%d]", path, j), "duplicate affected tool %q", affected)
			}
			seen[affected] = true
		}
	}
	return nil
}
