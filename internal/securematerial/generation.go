// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"sync"
	"sync/atomic"
)

// The storage generation of this process's installation. Before the one-time
// migration every secret is read from
// and written to the 0.7 files in the 0.7 formats, so that a rollback finds
// them; after it, the secrets of a kind (providers, profile, keys) live only
// in its new file (*.v2.json) sealed with the data key, and records without
// secrets are written as plain JSON. The old files stay untouched next to the
// new ones as the rollback cushion.
//
// The generation is kept per kind: when a rollback to 0.7 changed one old
// file, only that kind goes back to its old file until the migration converts
// it again, and the others keep what was saved in their new files.
//
// The migration flips kinds under an exclusive lock; a reader or writer of a
// migrated kind holds the shared lock for one read or one read-modify-write,
// so it never writes an old file the migration has already converted. The
// shared lock is not reentrant: a holder must not call AccessSecretFiles
// again.
var generation struct {
	mu sync.RWMutex
	// completed: the migration completed at least once, so records and
	// one-off sealed values are written in the new forms.
	completed atomic.Bool
	// all: every kind is migrated (tests and SetUpgraded).
	all bool
	// kinds holds the migrated kinds otherwise.
	kinds map[string]bool
}

// Upgraded reports whether this installation completed the migration, so
// new values and records are written in the new forms.
func Upgraded() bool { return generation.completed.Load() }

// KindUpgraded reports whether the secrets of kind live in its new file.
func KindUpgraded(kind string) bool {
	generation.mu.RLock()
	defer generation.mu.RUnlock()
	return kindUpgradedLocked(kind)
}

func kindUpgradedLocked(kind string) bool {
	return generation.all || generation.kinds[kind]
}

// SetUpgraded sets every kind to one generation; tests use it to exercise
// either generation. It returns a function that restores the previous state.
func SetUpgraded(upgraded bool) (restore func()) {
	generation.mu.Lock()
	defer generation.mu.Unlock()
	previousCompleted, previousAll, previousKinds := generation.completed.Load(), generation.all, generation.kinds
	generation.completed.Store(upgraded)
	generation.all, generation.kinds = upgraded, nil
	return func() {
		generation.mu.Lock()
		defer generation.mu.Unlock()
		generation.completed.Store(previousCompleted)
		generation.all, generation.kinds = previousAll, previousKinds
	}
}

// applyGenerationLocked installs the state read from the migration journal.
func applyGenerationLocked(completed bool, kinds map[string]bool) {
	generation.completed.Store(completed)
	generation.all = false
	generation.kinds = kinds
}

// AccessSecretFiles runs fn with the generation of kind held stable.
func AccessSecretFiles(kind string, fn func(upgraded bool) error) error {
	generation.mu.RLock()
	defer generation.mu.RUnlock()
	return fn(kindUpgradedLocked(kind))
}

// exclusiveSecretFiles runs fn with every reader and writer of migrated
// files held off.
func exclusiveSecretFiles(fn func() error) error {
	generation.mu.Lock()
	defer generation.mu.Unlock()
	return fn()
}
