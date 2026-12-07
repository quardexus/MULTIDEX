// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

// LockedSecrets counts the secrets of one kind that cannot be opened here,
// for the status the "what to restore" window reads.
type LockedSecrets struct {
	Kind string `json:"kind"`
	// Locked counts values whose data key is not available.
	Locked int `json:"locked"`
	// KeyMissing counts the locked values whose key is not on this computer
	// or for this OS user (as opposed to a key store that is locked now).
	KeyMissing int `json:"key_missing"`
	// AnotherComputer counts the values whose key a working key store does
	// not hold (see IsAnotherComputer).
	AnotherComputer int `json:"another_computer"`
	// Damaged counts values or files that are damaged.
	Damaged int `json:"damaged"`
	// WholeFile: the whole file cannot be opened, so the number of values in
	// it is unknown (an old sealed file of another computer).
	WholeFile bool `json:"whole_file,omitempty"`
	// File names the file that holds them.
	File string `json:"file,omitempty"`
}

// Count adds one value that failed with err to the counters.
func (l *LockedSecrets) Count(err error) {
	switch {
	case err == nil:
	case IsLocked(err):
		l.Locked++
		if IsKeyMissing(err) {
			l.KeyMissing++
		}
		if IsAnotherComputer(err) {
			l.AnotherComputer++
		}
	default:
		l.Damaged++
	}
}

// Empty reports that nothing of this kind is locked or damaged.
func (l LockedSecrets) Empty() bool { return l.Locked == 0 && l.Damaged == 0 && !l.WholeFile }
