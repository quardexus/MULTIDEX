// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import (
	"os"
	"time"
)

// removeTreeMaxDelay bounds the retries of removeTree, about 2.5 s in total.
var removeTreeMaxDelay = 1280 * time.Millisecond

// removeTree removes name under root. On Windows, services such as telemetry
// and antivirus open the executable of a program that has just exited for a
// moment, so a removal refused while it is open is tried again briefly.
func removeTree(root *os.Root, name string) error {
	for delay := 20 * time.Millisecond; ; delay *= 2 {
		err := root.RemoveAll(name)
		if err == nil || !removalMayClear(err) || delay > removeTreeMaxDelay {
			return err
		}
		time.Sleep(delay)
	}
}
