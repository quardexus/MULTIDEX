// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"

	"github.com/quardexus/multidex/internal/inference"
)

const workerJobSchema = "mdx-agent-worker-job/1"

// An empty "<job id>.active" file beside a record marks a job that may not be
// terminal on disk, so startup finds unfinished work from file names alone.
// The stamp in the journal root states that this holds for every record:
// builds without markers never wrote it, and a journal is read in full once
// before it is stamped. Those builds ignore both names.
const (
	workerActiveSuffix = ".active"
	workerLedgerStamp  = "ledger.v2"
	workerLedgerSchema = "mdx-agent-worker-ledger/2"
)

var workerJobName = regexp.MustCompile(`^job-[a-f0-9]{32}$`)

type workerRecord struct {
	ChildMode     string        `json:"child_mode,omitempty"`
	ChildSystem   string        `json:"child_system,omitempty"`
	ChildFlow     *FlowPin      `json:"child_flow,omitempty"`
	Schema        string        `json:"schema"`
	PolicyVersion string        `json:"policy_version"`
	SystemVersion string        `json:"system_version"`
	CallerSHA256  string        `json:"caller_sha256,omitempty"`
	Request       WorkerRequest `json:"request"`
	View          WorkerView    `json:"view"`
	// OutputSHA256 is the digest of View.Result.Output, present when that
	// output is complete. The record is the authoritative result when no child
	// session exists (internal_sessions.go); older builds ignore the field.
	OutputSHA256 string `json:"output_sha256,omitempty"`
}

type workerLedgerStampRecord struct {
	Schema string `json:"schema"`
}

// workerJournal is one owner's directory as listed, without opening a record.
type workerJournal struct {
	parentID string
	jobs     []string
	active   []string
	err      error
}

func (s *diskStore) workerRoot() string { return filepath.Join(s.root, "worker-jobs") }

func (s *diskStore) saveWorker(record workerRecord) error { return s.saveWorkerRecord(record, false) }

// saveWorkerRecord commits one job record; callers usually hold workers.mu.
// marked says this process already created the job's marker, so an unfinished
// state needs no marker IO and a terminal one removes it. A marker this
// process did not create is removed by the journal reader instead.
func (s *diskStore) saveWorkerRecord(record workerRecord, marked bool) error {
	if record.Schema != workerJobSchema || !validWorkerPolicy(record) ||
		!workerJobName.MatchString(record.View.ID) || !sessionName.MatchString(record.View.ParentSessionID) {
		return fmt.Errorf("invalid worker job record")
	}
	root := s.workerRoot()
	if !s.workerRootReady.Load() {
		err := os.Mkdir(root, 0700)
		if err == nil {
			// A journal created by this build holds no record without its marker.
			// A lost stamp only costs one full read at the next startup.
			_ = s.stampWorkerLedger()
		}
		if err == nil || os.IsExist(err) {
			s.workerRootReady.Store(true)
		}
	}
	dir := filepath.Join(root, record.View.ParentSessionID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	marker := filepath.Join(dir, record.View.ID+workerActiveSuffix)
	terminal := workerTerminal(record.View.State)
	record.OutputSHA256 = workerOutputDigest(record.View.Result)
	if !terminal && !marked {
		if err := markWorkerActive(marker); err != nil {
			return fmt.Errorf("mark worker job active: %w", err)
		}
	}
	if err := s.commit(filepath.Join(dir, record.View.ID+".json"), record); err != nil {
		return err
	}
	if terminal && marked {
		// A marker left behind only makes this owner load at the next startup,
		// which removes it beside a terminal record.
		_ = os.Remove(marker)
	}
	return nil
}

// The record commit that follows also makes this directory entry durable.
// Creating first means a failed check of an existing marker cannot fail a save.
func markWorkerActive(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		return file.Close()
	}
	if !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("worker job marker is not a regular file")
	}
	return nil
}

func (s *diskStore) clearWorkerActive(parentID, id string) {
	_ = os.Remove(filepath.Join(s.workerRoot(), parentID, id+workerActiveSuffix))
}

func (s *diskStore) workerLedgerStamped() bool {
	var stamp workerLedgerStampRecord
	return readJSON(filepath.Join(s.workerRoot(), workerLedgerStamp), &stamp) == nil && stamp.Schema == workerLedgerSchema
}

func (s *diskStore) stampWorkerLedger() error {
	return s.commit(filepath.Join(s.workerRoot(), workerLedgerStamp), workerLedgerStampRecord{Schema: workerLedgerSchema})
}

// listWorkers reads directory names only. stamped is false when the journal
// may hold an unfinished record without its active marker.
func (s *diskStore) listWorkers() (journals []workerJournal, stamped bool, err error) {
	root := s.workerRoot()
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() {
		return nil, false, fmt.Errorf("worker journal root is not a directory")
	}
	s.workerRootReady.Store(true)
	parents, err := os.ReadDir(root)
	if err != nil {
		return nil, false, err
	}
	for _, parent := range parents {
		if !sessionName.MatchString(parent.Name()) {
			continue
		}
		journal := workerJournal{parentID: parent.Name()}
		if !parent.IsDir() {
			journal.err = fmt.Errorf("worker journal is not a directory")
		}
		journals = append(journals, journal)
	}
	forEachIndex(len(journals), func(index int) {
		journal := &journals[index]
		if journal.err != nil {
			return
		}
		entries, err := os.ReadDir(filepath.Join(root, journal.parentID))
		if err != nil {
			journal.err = err
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			extension := filepath.Ext(name)
			id := name[:len(name)-len(extension)]
			if !workerJobName.MatchString(id) {
				continue
			}
			switch {
			case extension == ".json":
				journal.jobs = append(journal.jobs, id)
			case extension == workerActiveSuffix && entry.Type().IsRegular():
				journal.active = append(journal.active, id)
			}
		}
	})
	return journals, s.workerLedgerStamped(), nil
}

// readWorkers opens the listed records concurrently and returns them in the
// journal's canonical order. Validation stays on the calling goroutine.
// readAll is false when a record could not be read or decoded.
func (s *diskStore) readWorkers(journals []workerJournal) (out []workerRecoveryRecord, readAll bool) {
	for _, journal := range journals {
		for _, id := range journal.jobs {
			out = append(out, workerRecoveryRecord{parentID: journal.parentID, id: id})
		}
	}
	root := s.workerRoot()
	forEachIndex(len(out), func(index int) {
		candidate := &out[index]
		s.workerReads.Add(1)
		candidate.err = readJSON(filepath.Join(root, candidate.parentID, candidate.id+".json"), &candidate.record)
	})
	readAll = true
	for index := range out {
		candidate := &out[index]
		if candidate.err != nil {
			readAll = false
			continue
		}
		if candidate.record.View.ID != candidate.id {
			candidate.err = fmt.Errorf("worker job filename differs from record identity")
		} else {
			candidate.err = validateWorkerRecord(candidate.record, candidate.parentID)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].record.View.CreatedAt.Equal(out[j].record.View.CreatedAt) {
			if out[i].id == out[j].id {
				return out[i].parentID < out[j].parentID
			}
			return out[i].id < out[j].id
		}
		return out[i].record.View.CreatedAt.Before(out[j].record.View.CreatedAt)
	})
	return out, readAll
}

func validateWorkerRecord(record workerRecord, parent string) error {
	view := record.View
	if record.Schema != workerJobSchema || !validWorkerPolicy(record) ||
		view.ParentSessionID != parent || !workerJobName.MatchString(view.ID) || !sessionName.MatchString(view.Child.SessionID) ||
		view.Child.RequestID == "" || view.ParentTurnID == "" || view.RequestID == "" || view.PacketSHA256 == "" || !view.Durable {
		return fmt.Errorf("invalid worker job record %q", view.ID)
	}
	normalized, err := validateWorkerRequest(record.Request)
	if err != nil {
		return fmt.Errorf("invalid worker job packet %q: %w", view.ID, err)
	}
	if !reflect.DeepEqual(normalized, record.Request) || view.RequestID != record.Request.RequestID || view.Provider != record.Request.Provider ||
		view.Model != record.Request.Model || view.Effort != record.Request.Effort || view.ToolScope != record.Request.ToolScope || view.Purpose != record.Request.Purpose || view.Profile != inference.ProfileAgent ||
		view.ParentTurnNumber == 0 || view.ParentRevision == 0 || !legacyIDPattern.MatchString(view.Child.RequestID) {
		return fmt.Errorf("worker job immutable bindings differ for %q", view.ID)
	}
	if record.CallerSHA256 != "" {
		memoryMaterials := 0
		for _, material := range record.Request.Material {
			if material.Memory != nil {
				memoryMaterials++
			}
		}
		callerHash, callerErr := workerCallerPacketHash(record.Request)
		if callerErr != nil || callerHash != record.CallerSHA256 || memoryMaterials != 1 || record.Request.Purpose != "" {
			return fmt.Errorf("worker job caller identity differs for %q", view.ID)
		}
	} else {
		for _, material := range record.Request.Material {
			if material.Memory != nil {
				return fmt.Errorf("worker job memory evidence has no caller identity for %q", view.ID)
			}
		}
	}
	switch view.State {
	case "queued", "running", "stopping", "completed", "incomplete", "failed", "interrupted":
	default:
		return fmt.Errorf("invalid worker job state %q", view.State)
	}
	return nil
}
