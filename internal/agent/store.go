// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxFileBytes int64 = 64 << 20

// First opens dominate a cold start on a network share; this many concurrent
// readers were measured to cut such a read by an order of magnitude.
const storeReadFanout = 16

const sessionSchema = "mdx-agent-conversation/1"
const turnSchema = "mdx-agent-turn/1"
const toolsSessionSchema = "mdx-agent-conversation/2"
const toolsTurnSchema = "mdx-agent-turn/2"

var sessionName = regexp.MustCompile(`^chat-[a-f0-9]{32}$`)
var turnName = regexp.MustCompile(`^[0-9]{12}\.json$`)
var editTargetApp = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var editTargetVersion = regexp.MustCompile(`^\d+\.\d+\.\d+([-.+][A-Za-z0-9.-]+)?$`)
var editTargetRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
var editTargetDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type sessionMeta struct {
	Native     *nativeImportOrigin `json:"native,omitempty"`
	Owner      *AgentOwner         `json:"owner,omitempty"`
	Instance   *InstanceSpec       `json:"instance,omitempty"`
	Mode       string              `json:"mode,omitempty"`
	Schema     string              `json:"schema"`
	ID         string              `json:"id"`
	System     string              `json:"system"`
	CreatedAt  time.Time           `json:"created_at"`
	Internal   *InternalSession    `json:"internal,omitempty"`
	Flow       *FlowPin            `json:"flow,omitempty"`
	EditTarget *EditTarget         `json:"edit_target,omitempty"`
	// RootVersion is the Multidex root version the conversation started with
	// (0: before root versions were recorded, or no generated root). It is a
	// record only: a flow-pinned conversation always runs under the current
	// root, rendered from its pin (withCurrentRoot).
	RootVersion int `json:"root_version,omitempty"`
}
type savedTurn struct {
	Schema          string           `json:"schema"`
	PromptVersion   string           `json:"prompt_version"`
	QuotaCheckpoint *quotaCheckpoint `json:"quota_checkpoint,omitempty"`
	Turn
}
type diskStore struct {
	root          string
	write         func(string, []byte, int64) error
	remove        func(string) error
	purgeStep     func(string, string) error // tests only, before a rooted removal
	purgeValidate func(string) error         // tests only, before legacy history validation
	warmed        func(string)               // tests only, after a file was read ahead
	// Worker job records opened, so tests can bound what startup reads.
	workerReads atomic.Int64
	// The worker journal root exists, so saves skip creating and stamping it.
	workerRootReady atomic.Bool
	// Internal service sessions kept in memory (internal_sessions.go): nothing
	// under their directories is written. persistServiceSessions decides at
	// creation; nil writes them, as before the debug-port rule.
	memoryOnly             sync.Map
	persistServiceSessions func() bool
	indexMu                sync.Mutex
	// session.json files opened, and those that held internal metadata.
	metaReads         atomic.Int64
	internalMetaReads atomic.Int64
}

// forEachIndex runs work for every index on at most storeReadFanout
// goroutines. Callers store results by index, so ordering is unaffected.
func forEachIndex(count int, work func(int)) { forEachIndexOf(storeReadFanout, count, work) }

func forEachIndexOf(readers, count int, work func(int)) {
	readers = min(readers, count)
	if readers <= 1 {
		for index := 0; index < count; index++ {
			work(index)
		}
		return
	}
	var next atomic.Int64
	var group sync.WaitGroup
	for range readers {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := int(next.Add(1)) - 1; index < count; index = int(next.Add(1)) - 1 {
				work(index)
			}
		}()
	}
	group.Wait()
}

func newDiskStore(directory string) (*diskStore, error) {
	if directory == "" {
		return nil, fmt.Errorf("conversation directory is required")
	}
	root, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return &diskStore{root: root, write: securematerial.AtomicWrite, remove: os.RemoveAll}, nil
}

func newID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// A replacement can report an error after its commit point. Exact readback
// resolves that case; otherwise the caller retains a visible storage failure.
func (s *diskStore) commit(path string, value any) error {
	if s.inMemoryPath(path) {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxFileBytes {
		return fmt.Errorf("conversation record exceeds %d bytes", maxFileBytes)
	}
	if err := s.write(path, raw, maxFileBytes); err != nil {
		actual, readErr := readJSONBytes(path)
		if readErr == nil && bytes.Equal(actual, raw) {
			return nil
		}
		return fmt.Errorf("persist conversation: %w", err)
	}
	return nil
}

func readJSONBytes(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("conversation record is not a regular file")
	}
	return securematerial.ReadBounded(path, maxFileBytes)
}
func readJSON(path string, out any) error {
	raw, err := readJSONBytes(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (s *diskStore) create(system, mode string) (sessionMeta, error) {
	return s.createConfigured(system, mode, nil)
}

func (s *diskStore) createConfigured(system, mode string, flow *FlowPin) (sessionMeta, error) {
	meta, err := s.prepareConfigured(system, mode, flow)
	if err != nil {
		return sessionMeta{}, err
	}
	if err = s.publishPrepared(meta); err != nil {
		return sessionMeta{}, err
	}
	return meta, nil
}

func (s *diskStore) prepareConfigured(system, mode string, flow *FlowPin) (sessionMeta, error) {
	suffix, err := newID()
	if err != nil {
		return sessionMeta{}, err
	}
	meta := sessionMeta{Schema: sessionSchema, Mode: mode, ID: "chat-" + suffix, System: system, CreatedAt: time.Now().UTC()}
	meta.Flow = cloneFlowPin(flow)
	if isToolsMode(mode) {
		meta.Schema = toolsSessionSchema
		meta.RootVersion = rootVersion
	}
	if !validSessionMeta(meta) {
		return sessionMeta{}, fmt.Errorf("invalid configured conversation metadata")
	}
	return meta, nil
}

func (s *diskStore) publishPrepared(meta sessionMeta) (err error) {
	if !sessionName.MatchString(meta.ID) || !validSessionMeta(meta) {
		return fmt.Errorf("invalid prepared conversation metadata")
	}
	dir := filepath.Join(s.root, meta.ID)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if cleanupErr := s.remove(dir); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove failed conversation directory: %w", cleanupErr))
			}
		}
	}()
	// The native binding is ready before the session becomes visible. Both
	// files belong to this exclusively created directory and roll back together.
	if meta.Native != nil {
		if err = s.saveNativeBinding(meta.ID, *importedNativeBinding(meta.Native)); err != nil {
			return err
		}
	}
	if err = s.commit(filepath.Join(dir, "session.json"), meta); err != nil {
		return err
	}
	return nil
}

// dropUnfinished removes the folder of a chat whose creation a crash cut short. It
// has no metadata and nothing of the user's.
func (s *diskStore) dropUnfinished(id string) bool {
	dir := filepath.Join(s.root, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		temporary := strings.HasPrefix(entry.Name(), ".multidex-secret-") && strings.HasSuffix(entry.Name(), ".tmp")
		if entry.Name() != "native" && !temporary {
			return false
		}
	}
	return s.remove(dir) == nil
}

func (s *diskStore) save(id string, turn Turn) error {
	if !sessionName.MatchString(id) || turn.Number == 0 || turn.Number > 999999999999 {
		return fmt.Errorf("invalid conversation record identity")
	}
	if s.inMemory(id) {
		return nil
	}
	schema, prompt := turnSchema, "chat/1"
	if isToolsMode(turn.Mode) {
		schema, prompt = toolsTurnSchema, turn.Mode
	}
	return s.commit(filepath.Join(s.root, id, fmt.Sprintf("%012d.json", turn.Number)), savedTurn{Schema: schema, PromptVersion: prompt, Turn: turn, QuotaCheckpoint: turn.quotaPending})
}

func (s *diskStore) scan() ([]sessionMeta, error) {
	names, err := s.sessionNames()
	if err != nil || len(names) == 0 {
		return nil, err
	}
	return s.readSessionMetas(names), nil
}

// sessionNames lists conversation directories without opening them.
func (s *diskStore) sessionNames() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && sessionName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func (s *diskStore) readSessionMetas(names []string) []sessionMeta {
	if len(names) == 0 {
		return nil
	}
	// Only the reads run concurrently; the directory order and rules are kept.
	out := make([]sessionMeta, len(names))
	failed := make([]bool, len(names))
	forEachIndex(len(names), func(index int) {
		failed[index] = s.readSessionMeta(names[index], &out[index]) != nil
	})
	for index, name := range names {
		// Keep the directory discoverable. The lazy loader reports its error.
		if failed[index] || !validSessionMeta(out[index]) || out[index].ID != name {
			out[index] = sessionMeta{ID: name}
		}
	}
	return out
}

func (s *diskStore) load(id string) ([]Turn, error) {
	if !sessionName.MatchString(id) {
		return nil, fmt.Errorf("invalid session identity")
	}
	var meta sessionMeta
	if err := s.readSessionMeta(id, &meta); err != nil {
		return nil, err
	}
	if meta.ID != id || !validSessionMeta(meta) {
		return nil, fmt.Errorf("unsupported or mismatched conversation metadata")
	}
	entries, err := os.ReadDir(filepath.Join(s.root, id))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if turnName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	records, failed := make([]savedTurn, len(names)), make([]error, len(names))
	forEachIndex(len(names), func(index int) {
		failed[index] = readJSON(filepath.Join(s.root, id, names[index]), &records[index])
	})
	var out []Turn
	seenIDs, seenRequests := map[string]bool{}, map[string]bool{}
	seenQuestions, seenAnswers := map[string]bool{}, map[string]bool{}
	for index, name := range names {
		saved := &records[index]
		if err := failed[index]; err != nil {
			return nil, err
		}
		turn := saved.Turn
		if err := validateStoredTaskInstructions(turn); err != nil {
			return nil, err
		}
		if err := validateFallbackTurn(turn); err != nil {
			return nil, err
		}
		turn.quotaPending = saved.QuotaCheckpoint
		if err := validateTurnAttachments(turn.Attachments); err != nil {
			return nil, err
		}
		if err := validateSteering(turn); err != nil {
			return nil, err
		}
		if err := validateTurnQuestions(turn); err != nil {
			return nil, err
		}
		for _, question := range turn.Questions {
			if question.SessionID != id || seenQuestions[question.QuestionID] || question.RequestID != "" && seenAnswers[question.RequestID] {
				return nil, fmt.Errorf("question belongs to another conversation")
			}
			seenQuestions[question.QuestionID] = true
			if question.RequestID != "" {
				seenAnswers[question.RequestID] = true
			}
		}
		validVersion := saved.Schema == turnSchema && saved.PromptVersion == "chat/1" && turn.Mode == ""
		if isToolsMode(turn.Mode) {
			validVersion = saved.Schema == toolsTurnSchema && saved.PromptVersion == turn.Mode
		}
		if !validVersion || turn.Mode != meta.Mode || !equalFlowPins(turn.Flow, meta.Flow) || turn.Number == 0 ||
			fmt.Sprintf("%012d.json", turn.Number) != name || turn.ID == "" || turn.RequestID == "" ||
			seenIDs[turn.ID] || seenRequests[turn.RequestID] || turn.Revision == 0 {
			return nil, fmt.Errorf("invalid or duplicated turn record %s", name)
		}
		switch turn.State {
		case "running", "completed", "incomplete", "failed", "interrupted":
		default:
			return nil, fmt.Errorf("unsupported turn state %q", turn.State)
		}
		if err := validateToolSteps(turn); err != nil {
			return nil, err
		}
		seenIDs[turn.ID], seenRequests[turn.RequestID] = true, true
		for _, input := range turn.Steering {
			if seenRequests[input.RequestID] {
				return nil, fmt.Errorf("duplicate admitted follow-up request")
			}
			seenRequests[input.RequestID] = true
		}
		out = append(out, turn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	for i := range out {
		if out[i].Number != uint64(i+1) {
			return nil, fmt.Errorf("missing conversation turn before %d", out[i].Number)
		}
	}
	if err := validateQuestionReplies(id, out); err != nil {
		return nil, err
	}
	return out, nil
}

func validSessionMeta(meta sessionMeta) bool {
	if !validNativeOrigin(meta.Native) || meta.Native != nil && (meta.Internal != nil || meta.EditTarget != nil) {
		return false
	}
	if meta.Owner != nil && !validAgentOwner(*meta.Owner) || meta.Instance != nil && (meta.Internal != nil || validateInstanceSpec(*meta.Instance) != nil) {
		return false
	}
	ordinary := meta.Schema == sessionSchema && meta.Mode == ""
	tools := meta.Schema == toolsSessionSchema && isToolsMode(meta.Mode)
	if !ordinary && !tools {
		return false
	}
	// A pinned conversation is validated by its pin. Its saved system text is
	// not: it runs under the current root rendered from the pin.
	if meta.Flow != nil && (systemWorker(meta) || validateFlowPin(*meta.Flow) != nil || meta.Mode != meta.Flow.Profile.Mode) {
		return false
	}
	if meta.EditTarget != nil && (!isDevelopmentMode(meta.Mode) || !validEditTarget(*meta.EditTarget)) {
		return false
	}
	if meta.Internal == nil {
		return true
	}
	if meta.Internal.Kind == "memory_submission" {
		return tools && meta.Mode == memoryAutoToolsMode && meta.System == memorySubmissionSystem && meta.Flow == nil && meta.EditTarget == nil &&
			meta.Owner != nil && memoryOperationName.MatchString(meta.Internal.MemoryOperationID) &&
			sessionName.MatchString(meta.Internal.ParentSessionID) && meta.Internal.ParentSessionID != meta.ID &&
			meta.Internal.ParentTurnID == "" && meta.Internal.ParentStepID == "" && meta.Internal.JobID == "" &&
			meta.Internal.Depth == 0 && legacyIDPattern.MatchString(meta.Internal.RequestID)
	}
	if meta.Internal.MemoryOperationID != "" {
		return false
	}
	kindValid := ordinary && meta.Internal.Kind == "worker" || tools && meta.Internal.Kind == "subagent" && meta.Internal.Depth >= 1 && meta.Internal.Depth <= maxSubagentDepth
	return meta.EditTarget == nil && kindValid && workerJobName.MatchString(meta.Internal.JobID) &&
		sessionName.MatchString(meta.Internal.ParentSessionID) && strings.HasPrefix(meta.Internal.ParentTurnID, "turn-") && legacyIDPattern.MatchString(meta.Internal.RequestID)
}

func validEditTarget(target EditTarget) bool {
	revisionValid := editTargetDigest.MatchString(target.ActiveRevision)
	if target.ArchiveOnly {
		revisionValid = target.ActiveRevision == ""
	}
	return editTargetApp.MatchString(target.App) && len(target.App) <= 128 &&
		target.DisplayName != "" && len(target.DisplayName) <= 512 && strings.TrimSpace(target.DisplayName) == target.DisplayName &&
		editTargetRef.MatchString(target.SourceRef) && len(target.BaseVersion) <= 128 && editTargetVersion.MatchString(target.BaseVersion) &&
		editTargetDigest.MatchString(target.ArchiveSHA256) && revisionValid
}
