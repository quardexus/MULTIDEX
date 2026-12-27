// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	memoryControlSchema   = "mdx-agent-memory-control/1"
	memoryOperationSchema = "mdx-agent-memory-operation/2"
	memoryScanReaders     = 8
)

var memoryOperationName = regexp.MustCompile(`^memory-[a-f0-9]{32}$`)

type memoryControlRecord struct {
	Schema    string    `json:"schema"`
	Epoch     uint64    `json:"epoch"`
	UpdatedAt time.Time `json:"updated_at"`
}

type memoryOperationRecord struct {
	Schema        string                   `json:"schema"`
	Request       MemoryOperationRequest   `json:"request"`
	RequestSHA256 string                   `json:"request_sha256"`
	Scope         HistoryScope             `json:"scope"`
	Source        *HistoryWindow           `json:"source,omitempty"`
	Context       []HistoryWindow          `json:"context,omitempty"`
	Submission    *memorySubmissionOwner   `json:"submission,omitempty"`
	Selection     []memorySelectionBinding `json:"selection"`
	TreeComplete  bool                     `json:"tree_complete"`
	FirstNoteRef  string                   `json:"first_note_ref,omitempty"`
	Prepared      *memoryPreparedOperation `json:"prepared,omitempty"`
	View          MemoryOperationView      `json:"view"`

	ReflectionKeys []string `json:"reflection_keys,omitempty"`
	// folderRoom lives in memory only, never on disk: how full the folders
	// listed by a folder-by-folder selection are, for its apply stage.
	folderRoom *memoryFolderRoom
}

type memoryRuntimeStore struct {
	root     string
	write    func(string, []byte, int64) error
	remove   func(string) error // test hook; nil uses os.Remove
	purging  sync.Map           // operation IDs proven terminal by a durable session-purge intent
	scanStep func(string)       // tests only, between directory listing and record read
}

func newMemoryRuntimeStore(directory string) (*memoryRuntimeStore, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	return &memoryRuntimeStore{root: filepath.Join(absolute, "smart-memory-runtime-v1"), write: securematerial.AtomicWrite}, nil
}

func (s *memoryRuntimeStore) ensure() error {
	if err := ensureMemoryDirectory(filepath.Dir(s.root), false); err != nil {
		return err
	}
	if err := ensureMemoryDirectory(s.root, true); err != nil {
		return err
	}
	return ensureMemoryDirectory(filepath.Join(s.root, "operations"), true)
}

func (s *memoryRuntimeStore) readJSON(path string, out any) error {
	store := &MemoryStore{mu: &memoryRuntimeStandaloneLock, root: s.root, write: s.write}
	raw, err := store.readMemoryFile(path, maxFileBytes)
	if err != nil {
		return err
	}
	return decodeMemoryJSON(raw, out)
}

func (s *memoryRuntimeStore) writeJSON(path string, value any) error {
	store := &MemoryStore{mu: &memoryRuntimeStandaloneLock, root: s.root, write: s.write}
	_, err := store.writeMemoryJSON(path, value)
	return err
}

var memoryRuntimeStandaloneLock sync.RWMutex

func (s *memoryRuntimeStore) loadControl() (memoryControlRecord, error) {
	var control memoryControlRecord
	err := s.readJSON(filepath.Join(s.root, "control.json"), &control)
	if os.IsNotExist(err) {
		return memoryControlRecord{Schema: memoryControlSchema}, nil
	}
	if err != nil {
		return memoryControlRecord{}, err
	}
	if control.Schema != memoryControlSchema || control.Epoch == 0 || control.UpdatedAt.IsZero() {
		return memoryControlRecord{}, fmt.Errorf("memory control record is invalid")
	}
	return control, nil
}

func (s *memoryRuntimeStore) saveControl(control memoryControlRecord) error {
	if control.Schema != memoryControlSchema || control.Epoch == 0 || control.UpdatedAt.IsZero() {
		return fmt.Errorf("memory control record is invalid")
	}
	if err := s.ensure(); err != nil {
		return err
	}
	return s.writeJSON(filepath.Join(s.root, "control.json"), control)
}

func validMemoryOperationState(state string) bool {
	switch state {
	case "queued", "selecting", "applying", "reflecting", "committing", "completed", "need_more_data", "conflict", "cancelled", "interrupted", "failed":
		return true
	default:
		return false
	}
}

func validateMemoryOperation(record memoryOperationRecord, filenameID string) error {
	view := record.View
	if record.Schema != memoryOperationSchema || view.ID != filenameID || !memoryOperationName.MatchString(view.ID) || !sessionName.MatchString(view.SessionID) ||
		view.ParentTurnID == "" || !legacyIDPattern.MatchString(view.RequestID) || (view.Kind != "record" && view.Kind != "recall") || view.Trigger == "" ||
		!validMemoryOperationState(view.State) || view.Provider == "" || view.EnableEpoch == 0 || view.CreatedAt.IsZero() || !view.Durable ||
		record.Request.RequestID != view.RequestID || record.Request.Kind != view.Kind || record.Request.Trigger != view.Trigger ||
		!memorySHA256.MatchString(record.RequestSHA256) {
		return fmt.Errorf("memory operation record is invalid")
	}
	if view.Mode != "" && view.Mode != memoryToolsMode && view.Mode != memoryAutoToolsMode && view.Mode != toolsMode {
		return fmt.Errorf("memory operation mode differs")
	}
	if view.Mode == toolsMode && view.Trigger != "completed_turn" && view.Trigger != "before_turn" && view.Trigger != memoryOperationSubmission {
		return fmt.Errorf("ordinary memory operation is not host-owned")
	}
	normalized, hash, err := normalizeMemoryOperationRequest(record.Request)
	if err != nil || normalized != record.Request || hash != record.RequestSHA256 {
		return fmt.Errorf("memory operation request differs")
	}
	if err := validateMemorySubmission(record); err != nil {
		return err
	}
	if record.Prepared != nil {
		if err := validateMemoryPreparedOperation(*record.Prepared, view); err != nil {
			return err
		}
	}
	if err := validateMemoryRecordContext(record); err != nil {
		return err
	}
	if record.FirstNoteRef != "" {
		found := false
		for _, candidate := range memoryFirstNoteCandidates(record).Candidates {
			found = found || candidate.Ref == record.FirstNoteRef
		}
		if !found {
			return fmt.Errorf("memory first-note decision differs from its pinned source")
		}
	}
	if len(record.ReflectionKeys) > maxMemorySelectedReads || len(record.ReflectionKeys) > 0 && view.Kind != "record" {
		return fmt.Errorf("memory reflection keys differ")
	}
	seenReflection := map[string]bool{}
	for _, key := range record.ReflectionKeys {
		if !memorySHA256.MatchString(key) || seenReflection[key] {
			return fmt.Errorf("memory reflection key is invalid or duplicated")
		}
		seenReflection[key] = true
	}
	for index, binding := range record.Selection {
		if binding.Handle != fmt.Sprintf("n%d", index+1) || binding.Source.Ref == "" || binding.Source.Path == "" || binding.Source.Revision == 0 ||
			!memorySHA256.MatchString(binding.Source.SHA256) {
			return fmt.Errorf("memory operation selection binding differs")
		}
	}
	if view.Base.Dialog != nil && (view.Base.Dialog.Route.Provider != view.Provider || view.Base.Dialog.Route.Model != view.Model) {
		return fmt.Errorf("memory operation route differs from its durable base")
	}
	if view.Commit != nil {
		if record.Prepared == nil || view.Commit.RequestID != record.Prepared.Commit.RequestID || view.Commit.InputSHA256 != record.Prepared.Commit.InputSHA256 ||
			view.Commit.MutationSHA256 != record.Prepared.MutationSHA256 || !view.Commit.Durable {
			return fmt.Errorf("memory operation commit receipt differs")
		}
	}
	return nil
}

func (s *memoryRuntimeStore) saveOperation(record memoryOperationRecord) error {
	if err := validateMemoryOperation(record, record.View.ID); err != nil {
		return err
	}
	if err := s.ensure(); err != nil {
		return err
	}
	return s.writeJSON(filepath.Join(s.root, "operations", record.View.ID+".json"), record)
}

// deleteOperation removes the record of a forgotten operation. A missing
// record is already gone; anything but a plain file is left alone.
func (s *memoryRuntimeStore) deleteOperation(id string) error {
	if !memoryOperationName.MatchString(id) {
		return fmt.Errorf("memory operation identity is invalid")
	}
	directory := filepath.Join(s.root, "operations")
	for _, current := range []string{filepath.Dir(s.root), s.root, directory} {
		if err := ensureMemoryDirectory(current, false); err != nil {
			return err
		}
	}
	filename := filepath.Join(directory, id+".json")
	info, err := os.Lstat(filename)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) {
		return fmt.Errorf("memory operation record is not a regular file")
	}
	remove := os.Remove
	if s.remove != nil {
		remove = s.remove
	}
	return remove(filename)
}

// damagedOperation is a saved operation whose content this version cannot read.
// session is empty when even its conversation is unknown.
type damagedOperation struct{ id, session string }

// scanOperation returns nothing for a record that is being removed. A file that
// cannot be opened, or is gone without a removal, is an error, not damage.
func (s *memoryRuntimeStore) scanOperation(directory, id string) (*memoryOperationRecord, *damagedOperation, error) {
	if s.scanStep != nil {
		s.scanStep(id)
	}
	path := filepath.Join(directory, id+".json")
	store := &MemoryStore{mu: &memoryRuntimeStandaloneLock, root: s.root, write: s.write}
	raw, err := store.readMemoryFile(path, maxFileBytes)
	if err != nil {
		if _, removing := s.purging.Load(id); removing && os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var record memoryOperationRecord
	if err = decodeMemoryJSON(raw, &record); err == nil {
		// Kind and Trigger are deliberately absent from the public request JSON;
		// the durable view owns those host-only values.
		record.Request.Kind, record.Request.Trigger = record.View.Kind, record.View.Trigger
		err = validateMemoryOperation(record, id)
	}
	if err == nil {
		return &record, nil, nil
	}
	log.Printf("A saved memory operation is left out, %s cannot be read: %v", path, err)
	var named struct {
		View struct {
			SessionID string `json:"session_id"`
		} `json:"view"`
	}
	_ = json.Unmarshal(raw, &named)
	damaged := &damagedOperation{id: id}
	if sessionName.MatchString(named.View.SessionID) {
		damaged.session = named.View.SessionID
	}
	return nil, damaged, nil
}

// scanOperations reads every saved operation. A damaged one costs only itself.
func (s *memoryRuntimeStore) scanOperations() ([]memoryOperationRecord, []damagedOperation, error) {
	directory := filepath.Join(s.root, "operations")
	if err := ensureMemoryDirectory(s.root, false); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if err := ensureMemoryDirectory(directory, false); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, entry := range entries {
		id, isRecord := strings.CutSuffix(entry.Name(), ".json")
		if isRecord && !entry.IsDir() && memoryOperationName.MatchString(id) {
			ids = append(ids, id)
		}
	}
	// Opening a record costs a millisecond or two, and there are thousands.
	read, bad, failed := make([]*memoryOperationRecord, len(ids)), make([]*damagedOperation, len(ids)), make([]error, len(ids))
	var readers sync.WaitGroup
	free := make(chan struct{}, memoryScanReaders)
	for i, id := range ids {
		free <- struct{}{}
		readers.Go(func() {
			defer func() { <-free }()
			read[i], bad[i], failed[i] = s.scanOperation(directory, id)
		})
	}
	readers.Wait()
	var records []memoryOperationRecord
	var damaged []damagedOperation
	for i, record := range read {
		if failed[i] != nil {
			return nil, nil, failed[i]
		}
		if record != nil {
			records = append(records, *record)
		}
		if bad[i] != nil {
			damaged = append(damaged, *bad[i])
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].View.CreatedAt.Equal(records[j].View.CreatedAt) {
			return records[i].View.ID < records[j].View.ID
		}
		return records[i].View.CreatedAt.Before(records[j].View.CreatedAt)
	})
	return records, damaged, nil
}
