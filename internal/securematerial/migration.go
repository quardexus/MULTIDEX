// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// The one-time migration of a release. It
// runs only after the new version proved itself (its update was accepted, or
// its first window reported in), under the exclusive generation lock:
//
//  1. the journal is written with state "running";
//  2. each kind's old file is read and its new file (*.v2.json) written next
//     to it, then read back and compared; the old file is never changed;
//  3. the journal is written with state "completed" and the kinds switch to
//     their new files.
//
// A crash before step 3 leaves the journal "running": the next start uses the
// old files and the migration runs again from the start (it overwrites the
// unfinished new files). The journal records a hash of every old file as it
// was converted; when a rollback to 0.7 later changed one, that kind goes
// back to its old file until the migration converts it again.
//
// The journal has a copy beside it. A journal that cannot be read must never
// pass for a migration that did not happen: that would write the old files
// over everything saved since.

// MigrationJournalName is the journal in the installation's security
// directory.
const MigrationJournalName = "secret-storage-migration.json"

const (
	migrationJournalFormat = "multidex-secret-migration-v1"
	maxMigrationJournal    = 256 << 10
	// maxMigratedFileBytes bounds one old file read by the migration.
	maxMigratedFileBytes = 8 << 20
)

// A backup, a synchronisation or an antivirus program may hold a file for a moment.
var (
	settleAttempts = 20
	settlePause    = 100 * time.Millisecond
)

func readSettled(path string, maxBytes int64) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		raw, err := ReadBounded(path, maxBytes)
		if err == nil || errors.Is(err, os.ErrNotExist) || attempt >= settleAttempts {
			return raw, err
		}
		time.Sleep(settlePause)
	}
}

// MigrationOutcome is what the migration did with one old file.
type MigrationOutcome string

const (
	// OutcomeConverted: the new file was written from the old one and
	// verified.
	OutcomeConverted MigrationOutcome = "converted"
	// OutcomeAbsent: there was no old file.
	OutcomeAbsent MigrationOutcome = "absent"
	// OutcomeKept: the old file cannot be opened here (locked or damaged); it
	// stays untouched and no new file was written from it.
	OutcomeKept MigrationOutcome = "kept"
)

// MigrationStep converts one kind.
type MigrationStep struct {
	Kind    string
	OldPath string
	// Convert receives the old file's bytes, writes the new file and reads it
	// back to verify it. It must not change the old file. An error stops the
	// migration; it runs again at the next start.
	Convert func(oldRaw []byte) (MigrationOutcome, error)
}

// MigrationFile is the journal record of one converted kind.
type MigrationFile struct {
	Kind string `json:"kind"`
	// Old is the old file, relative to the journal's directory.
	Old string `json:"old"`
	// OldSHA256 is the hash of the old file as it was converted; empty when
	// it did not exist.
	OldSHA256 string           `json:"old_sha256,omitempty"`
	Outcome   MigrationOutcome `json:"outcome"`
}

type migrationJournal struct {
	Format      string          `json:"format"`
	State       string          `json:"state"`
	StartedAt   string          `json:"started_at,omitempty"`
	CompletedAt string          `json:"completed_at,omitempty"`
	Files       []MigrationFile `json:"files"`
}

// MigrationState is what the journal says at startup.
type MigrationState struct {
	// State is "pending" (never ran), "running" (the last attempt did not
	// finish), "completed" or "rerun" (completed, but a rollback changed an
	// old file since, so that kind waits for the migration again).
	State       string          `json:"state"`
	CompletedAt string          `json:"completed_at,omitempty"`
	Files       []MigrationFile `json:"files,omitempty"`
	// Upgraded lists the kinds whose secrets live in their new files.
	Upgraded []string `json:"upgraded,omitempty"`
	// Changed lists the kinds whose old file changed after it was converted.
	Changed []string `json:"changed,omitempty"`
	// Problem says why neither the journal nor its copy could be read. A
	// damaged journal starts again, an unreadable one waits.
	Problem string `json:"problem,omitempty"`
}

// InspectMigration reads the journal; it changes nothing.
func InspectMigration(journalPath string) MigrationState {
	journal, err := readMigrationJournal(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return MigrationState{State: "pending"}
	}
	if err != nil {
		return MigrationState{State: "pending", Problem: oneLine(err.Error())}
	}
	state := MigrationState{State: journal.State, CompletedAt: journal.CompletedAt, Files: journal.Files}
	dir := filepath.Dir(journalPath)
	for _, file := range journal.Files {
		if migrationFileChanged(dir, file) {
			state.Changed = append(state.Changed, file.Kind)
			continue
		}
		state.Upgraded = append(state.Upgraded, file.Kind)
	}
	if state.State == "completed" && len(state.Changed) > 0 {
		state.State = "rerun"
	}
	return state
}

// ApplyMigrationState installs the generation the journal describes; the
// host calls it at startup before any store reads a secret file.
func ApplyMigrationState(state MigrationState) {
	kinds := make(map[string]bool, len(state.Upgraded))
	for _, kind := range state.Upgraded {
		kinds[kind] = true
	}
	generation.mu.Lock()
	defer generation.mu.Unlock()
	// Records and one-off values take the new forms once any kind migrated.
	applyGenerationLocked(state.State == "completed" || state.State == "rerun" || len(kinds) > 0, kinds)
}

// migrationFileChanged: the old file exists and differs from the one that
// was converted. An old file that disappeared changed nothing that matters.
func migrationFileChanged(dir string, file MigrationFile) bool {
	path := filepath.Join(dir, filepath.FromSlash(file.Old))
	raw, err := readSettled(path, maxMigratedFileBytes)
	if err != nil {
		return false // unreadable is not changed
	}
	return sha256Hex(raw) != file.OldSHA256
}

// Migration converts this installation's secrets.
type Migration struct {
	journalPath string
	steps       []MigrationStep
	now         func() time.Time
	// hook runs after each step for crash tests; an error stops the
	// migration as a crash would.
	hook func(step string) error
}

// NewMigration prepares the migration of steps with its journal at
// journalPath.
func NewMigration(journalPath string, steps []MigrationStep) *Migration {
	return &Migration{journalPath: journalPath, steps: steps, now: time.Now}
}

// Run converts every kind that is not migrated yet and switches them to
// their new files. It is safe to call again: kinds already migrated are left
// alone.
func (m *Migration) Run() (MigrationState, error) {
	err := exclusiveSecretFiles(func() error { return m.runLocked() })
	return InspectMigration(m.journalPath), err
}

func (m *Migration) runLocked() error {
	var pending []MigrationStep
	for _, step := range m.steps {
		if !kindUpgradedLocked(step.Kind) {
			pending = append(pending, step)
		}
	}
	previous, err := readMigrationJournal(m.journalPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !IsCorrupt(err) {
		return fmt.Errorf("read the migration journal: %w", err)
	}
	if len(pending) == 0 && previous.State == "completed" {
		generation.completed.Store(true)
		if !migrationJournalWhole(m.journalPath) {
			return writeMigrationJournal(m.journalPath, previous)
		}
		return nil
	}
	dir := filepath.Dir(m.journalPath)
	kept := make([]MigrationFile, 0, len(previous.Files))
	for _, file := range previous.Files {
		if kindUpgradedLocked(file.Kind) {
			kept = append(kept, file)
		}
	}
	journal := migrationJournal{
		Format: migrationJournalFormat, State: "running",
		StartedAt: m.now().UTC().Format(time.RFC3339), Files: kept,
	}
	if err := writeMigrationJournal(m.journalPath, journal); err != nil {
		return fmt.Errorf("write the migration journal: %w", err)
	}
	if err := m.step("started"); err != nil {
		return err
	}
	converted := make(map[string]bool, len(pending))
	for _, step := range pending {
		// A finished new file holds what was saved since: it is kept aside. An
		// unfinished one of an interrupted attempt is only overwritten.
		record, err := convertStep(dir, step, previous.State != "running")
		if err != nil {
			return fmt.Errorf("migrate %s: %w", step.Kind, err)
		}
		journal.Files = replaceMigrationFile(journal.Files, record)
		converted[step.Kind] = true
		if err := m.step("converted:" + step.Kind); err != nil {
			return err
		}
	}
	journal.State = "completed"
	journal.CompletedAt = m.now().UTC().Format(time.RFC3339)
	if err := writeMigrationJournal(m.journalPath, journal); err != nil {
		return fmt.Errorf("complete the migration journal: %w", err)
	}
	if err := m.step("completed"); err != nil {
		return err
	}
	if generation.kinds == nil {
		generation.kinds = make(map[string]bool, len(converted))
	}
	for kind := range converted {
		generation.kinds[kind] = true
	}
	generation.completed.Store(true)
	return nil
}

func (m *Migration) step(name string) error {
	if m.hook == nil {
		return nil
	}
	return m.hook(name)
}

func convertStep(dir string, step MigrationStep, keepNew bool) (MigrationFile, error) {
	relative, err := filepath.Rel(dir, step.OldPath)
	if err != nil {
		return MigrationFile{}, err
	}
	record := MigrationFile{Kind: step.Kind, Old: filepath.ToSlash(relative)}
	raw, err := ReadBounded(step.OldPath, maxMigratedFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		record.Outcome = OutcomeAbsent
		return record, nil
	}
	if err != nil {
		return MigrationFile{}, fmt.Errorf("read the old file: %w", err)
	}
	record.OldSHA256 = sha256Hex(raw)
	if keepNew {
		if _, err := MoveAside(NewFilePath(step.OldPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return MigrationFile{}, fmt.Errorf("keep the present new file aside: %w", err)
		}
	}
	outcome, err := step.Convert(raw)
	if err != nil {
		return MigrationFile{}, err
	}
	if outcome != OutcomeConverted && outcome != OutcomeKept {
		return MigrationFile{}, fmt.Errorf("unexpected outcome %q", outcome)
	}
	// The old file must be exactly what was converted.
	after, err := ReadBounded(step.OldPath, maxMigratedFileBytes)
	if err != nil || sha256Hex(after) != record.OldSHA256 {
		return MigrationFile{}, errors.New("the old file changed during its conversion")
	}
	record.Outcome = outcome
	return record, nil
}

func replaceMigrationFile(files []MigrationFile, record MigrationFile) []MigrationFile {
	out := files[:0:0]
	for _, file := range files {
		if file.Kind != record.Kind {
			out = append(out, file)
		}
	}
	out = append(out, record)
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

func migrationJournalCopy(path string) string { return path + ".copy" }

// readMigrationJournal reads the journal, or its copy when the journal itself
// is missing, damaged or unreadable.
func readMigrationJournal(path string) (migrationJournal, error) {
	journal, err := readMigrationJournalFile(path)
	if err == nil {
		return journal, nil
	}
	if copied, copyErr := readMigrationJournalFile(migrationJournalCopy(path)); copyErr == nil {
		return copied, nil
	}
	return migrationJournal{}, err
}

func migrationJournalWhole(path string) bool {
	journal, err := readMigrationJournalFile(path)
	copied, copyErr := readMigrationJournalFile(migrationJournalCopy(path))
	return err == nil && copyErr == nil && reflect.DeepEqual(journal, copied)
}

func readMigrationJournalFile(path string) (migrationJournal, error) {
	raw, err := readSettled(path, maxMigrationJournal)
	if err != nil {
		return migrationJournal{}, err
	}
	var journal migrationJournal
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&journal); err != nil {
		return migrationJournal{}, corruptf(err, "the migration journal is damaged")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return migrationJournal{}, corrupt("the migration journal must contain one JSON object")
	}
	if journal.Format != migrationJournalFormat || (journal.State != "running" && journal.State != "completed") {
		return migrationJournal{}, corrupt("the migration journal has an unknown format")
	}
	for _, file := range journal.Files {
		if file.Kind == "" || file.Old == "" || strings.HasPrefix(file.Old, "/") || strings.HasPrefix(file.Old, "\\") ||
			filepath.IsAbs(filepath.FromSlash(file.Old)) || filepath.VolumeName(filepath.FromSlash(file.Old)) != "" {
			return migrationJournal{}, corrupt("the migration journal has an invalid file record")
		}
	}
	return journal, nil
}

func writeMigrationJournal(path string, journal migrationJournal) error {
	if journal.Files == nil {
		journal.Files = []MigrationFile{}
	}
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := AtomicWrite(path, raw, maxMigrationJournal); err != nil {
		return err
	}
	return AtomicWrite(migrationJournalCopy(path), raw, maxMigrationJournal)
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// NewFilePath names the new-generation file next to an old one:
// agent-providers.json → agent-providers.v2.json,
// author-key.protected.json → author-key.v2.json.
func NewFilePath(oldPath string) string {
	dir, base := filepath.Split(oldPath)
	for _, suffix := range []string{".protected.json", ".json"} {
		if len(base) > len(suffix) && base[len(base)-len(suffix):] == suffix {
			return filepath.Join(dir, base[:len(base)-len(suffix)]+".v2.json")
		}
	}
	return filepath.Join(dir, base+".v2.json")
}
