// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"
)

const scratchMaxDelay = 1300 * time.Millisecond

// discardScratch removes a folder a build worked in. What another program still
// holds costs disk space until the next cleanup, never the finished build.
func discardScratch(dir string) {
	if err := removeScratch(dir); err != nil {
		log.Printf("A build left its folder %s behind: %v", dir, err)
	}
}

// removeScratch waits a moment for antivirus and other services, which open a
// program that has just ended.
func removeScratch(dir string) error {
	for delay := 20 * time.Millisecond; ; delay *= 2 {
		err := os.RemoveAll(dir)
		if err == nil || delay > scratchMaxDelay {
			return err
		}
		// Go keeps the folders of downloaded modules read-only.
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				_ = os.Chmod(path, 0700)
			}
			return nil
		})
		time.Sleep(delay)
	}
}
