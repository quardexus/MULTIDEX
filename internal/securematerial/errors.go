// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"errors"
	"os"
)

// Every reader of protected material tells three cases apart: the file is
// missing, the file is there but a value is locked
// (its data key or the key store is not available here), and the file is
// damaged. Only a missing file may be replaced with fresh material; a locked
// or damaged one is never overwritten. None of the errors below wraps
// os.ErrNotExist, so a locked or damaged file never reads as a missing one.

var (
	// ErrLocked: the value is sealed with a data key this process cannot use
	// now. LockedError says whether the key is absent from this computer or
	// user, or whether the key store is only unavailable for the moment.
	ErrLocked = errors.New("the protected value is locked")
	// ErrCorrupt: the file or the value is damaged or was altered.
	ErrCorrupt = errors.New("the protected material is damaged")
)

// LockedError is the error for a value whose data key is not available.
type LockedError struct {
	// KeyMissing: the key store (or the explicit key file) answered and does
	// not hold the key, or the value was sealed by DPAPI for another Windows
	// user or computer. This is how a copied installation, another computer
	// or another OS user looks. Without it the store is only unavailable now
	// (locked, not responding) and the value may open later.
	KeyMissing bool
	// StoreAnswered: a working key store (or DPAPI) answered that it does not
	// hold the key. Without it the key is missing only because this process
	// has no key store at all (a headless session of a computer whose desktop
	// session has one), which is no proof of another computer.
	StoreAnswered bool
	Reason        string
}

func (e *LockedError) Error() string {
	if e.Reason == "" {
		return ErrLocked.Error()
	}
	return ErrLocked.Error() + ": " + e.Reason
}

// Is lets errors.Is match ErrLocked and the finer sentinels the key-store
// tests use.
func (e *LockedError) Is(target error) bool {
	switch target {
	case ErrLocked:
		return true
	case errDataKeyMissing:
		return e.KeyMissing
	case errKeyStoreUnavailable:
		return !e.KeyMissing
	}
	return false
}

func lockedKeyMissing(reason string) error {
	return &LockedError{KeyMissing: true, StoreAnswered: true, Reason: reason}
}

func lockedKeyMissingWithoutStore(reason string) error {
	return &LockedError{KeyMissing: true, Reason: reason}
}

func lockedUnavailable(reason string) error {
	return &LockedError{Reason: reason}
}

// IsLocked reports a value whose data key is not available here.
func IsLocked(err error) bool { return errors.Is(err, ErrLocked) }

// IsKeyMissing reports a value locked because its key is not on this
// computer or for this OS user, while the key store itself answered.
func IsKeyMissing(err error) bool {
	var locked *LockedError
	return errors.As(err, &locked) && locked.KeyMissing
}

// IsAnotherComputer reports a value whose key a working key store (or DPAPI)
// does not hold: the installation was copied from another computer or OS
// user, or the key was deleted. Only then may Multidex replace material it
// cannot open, such as the node key.
func IsAnotherComputer(err error) bool {
	var locked *LockedError
	return errors.As(err, &locked) && locked.KeyMissing && locked.StoreAnswered
}

// IsCorrupt reports damaged material.
func IsCorrupt(err error) bool { return errors.Is(err, ErrCorrupt) }

// IsMissing reports the only case in which a caller may create fresh
// material: the file does not exist.
func IsMissing(err error) bool {
	return err != nil && errors.Is(err, os.ErrNotExist) && !IsLocked(err) && !IsCorrupt(err)
}

// corruptError marks a decode or format failure as damage while keeping the
// original text for logs.
type corruptError struct{ text string }

func (e *corruptError) Error() string { return e.text }

func (e *corruptError) Is(target error) bool { return target == ErrCorrupt }

func corrupt(text string) error { return &corruptError{text: text} }

func corruptf(err error, text string) error {
	if err == nil {
		return corrupt(text)
	}
	return &corruptError{text: text + ": " + err.Error()}
}
