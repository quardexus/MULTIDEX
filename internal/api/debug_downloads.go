// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const maxDebugDownloads = 16
const maxDebugDownloadBytes = 64 << 10

type debugDownloadReceipt struct {
	ID              string `json:"id"`
	Sequence        uint64 `json:"sequence"`
	Window          string `json:"native_window_id"`
	Module          string `json:"module,omitempty"`
	Origin          string `json:"origin,omitempty"`
	Attribution     string `json:"attribution"`
	StartedAt       string `json:"started_at"`
	UpdatedAt       string `json:"updated_at"`
	State           string `json:"state"`
	InterruptReason int    `json:"interrupt_reason"`
	Received        int64  `json:"received_bytes"`
	Basename        string `json:"basename,omitempty"`
	Size            int64  `json:"size,omitempty"`
	Capture         string `json:"capture_status"`
	SHA256          string `json:"sha256,omitempty"`
	Bytes           []byte `json:"bytes_base64,omitempty"`
}

type debugDownloadStore struct {
	mu                   sync.Mutex
	enabled              bool
	generation, sequence uint64
	control              func(uint64)
	supported            bool
	installResult        int
	observed             bool
	dropped              uint64
	activeReads          int
	records              []debugDownloadReceipt
}

// SetDebugDownloadControl injects native subscription management without making
// the HTTP package depend on CGO. Headless hosts leave this unset.
func (s *Server) SetDebugDownloadControl(control func(uint64)) {
	d := &s.debugDownloads
	d.mu.Lock()
	defer d.mu.Unlock()
	d.control = control
	generation := uint64(0)
	if d.enabled {
		generation = d.generation
	}
	// The injected function only queues UI work; serialize it with enable/off
	// so an older queued disable cannot overtake a newer diagnostic generation.
	if control != nil {
		control(generation)
	}
}

func (d *debugDownloadStore) enable(on bool) {
	d.mu.Lock()
	d.enabled = on
	d.generation++
	d.records = nil
	d.observed = false
	d.supported = false
	d.dropped = 0
	control, generation := d.control, uint64(0)
	if on {
		generation = d.generation
	}
	if control != nil {
		control(generation)
	}
	d.mu.Unlock()
}

// ObserveDebugDownload accepts only values copied from native callbacks. A
// final path stays inside this method and is never accepted from HTTP input.
func (s *Server) ObserveDebugDownload(generation uint64, window string, id uint64, state, reason int, received int64, uri, finalPath string) {
	d := &s.debugDownloads
	d.mu.Lock()
	if !d.enabled || d.generation != generation {
		d.mu.Unlock()
		return
	}
	if state == -1 {
		d.observed = true
		d.installResult = reason
		d.supported = reason >= 0
		d.mu.Unlock()
		return
	}
	if state == -2 {
		d.dropped++
		d.mu.Unlock()
		return
	}
	if id == 0 || len(window) > 32 {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	module, origin := s.nativeDownloadModule(uri)
	value := debugDownloadReceipt{ID: strconv.FormatUint(generation, 10) + "-" + window + "-" + strconv.FormatUint(id, 10), Window: window, Module: module, Origin: origin, Attribution: "unattributed", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano), InterruptReason: reason, Received: received, Capture: "pending"}
	if module != "" {
		value.Attribution = "blob_origin"
	}
	switch state {
	case 0:
		value.State = "in_progress"
	case 1:
		value.State = "interrupted"
	case 2:
		value.State = "completed"
	default:
		return
	}
	if state == 2 {
		value.Basename = clippedDownloadName(finalPath)
		if module == "" {
			value.Capture = "unattributed"
		} else {
			value.Capture = "reading"
		}
	}
	d.mu.Lock()
	if !d.enabled || d.generation != generation {
		d.mu.Unlock()
		return
	}
	for _, previous := range d.records {
		if previous.ID == value.ID {
			value.StartedAt = previous.StartedAt
			if previous.State == "completed" {
				d.mu.Unlock()
				return
			}
			break
		}
	}
	if value.StartedAt == "" {
		value.StartedAt = value.UpdatedAt
	}
	readFile := state == 2 && module != ""
	if readFile && d.activeReads >= maxDebugDownloads {
		readFile = false
		value.Capture = "capture_busy"
		d.dropped++
	}
	if readFile {
		d.activeReads++
	}
	d.putLocked(value)
	d.mu.Unlock()
	if readFile {
		go func() {
			d.finishRead(generation, value.ID, readDebugDownloadFile(finalPath, received))
		}()
	}
}

func (d *debugDownloadStore) finishRead(generation uint64, id string, result debugDownloadReceipt) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.activeReads--
	if !d.enabled || d.generation != generation {
		return
	}
	for _, current := range d.records {
		if current.ID == id {
			current.Capture, current.Size, current.SHA256, current.Bytes = result.Capture, result.Size, result.SHA256, result.Bytes
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			d.putLocked(current)
			return
		}
	}
}

func (d *debugDownloadStore) putLocked(value debugDownloadReceipt) {
	d.sequence++
	value.Sequence = d.sequence
	for i := range d.records {
		if d.records[i].ID == value.ID {
			d.records[i] = value
			return
		}
	}
	if len(d.records) == maxDebugDownloads {
		copy(d.records, d.records[1:])
		d.records[len(d.records)-1] = value
	} else {
		d.records = append(d.records, value)
	}
}

func clippedDownloadName(file string) string {
	if file == "" {
		return ""
	}
	value := filepath.Base(file)
	if len(value) > 255 {
		return string([]rune(value)[:min(len([]rune(value)), 64)])
	}
	return value
}

// Reading uses a finite bound and verifies the opened file before and after.
// A large file gets metadata, never a truncated payload or a misleading hash.
func readDebugDownloadFile(file string, received int64) debugDownloadReceipt {
	result := debugDownloadReceipt{Capture: "read_failed"}
	f, err := os.Open(file)
	if err != nil {
		return result
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return result
	}
	result.Size = before.Size()
	if before.Size() > maxDebugDownloadBytes {
		result.Capture = "too_large"
		return result
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDebugDownloadBytes+1))
	if err != nil {
		return result
	}
	after, err := f.Stat()
	currentPath, pathErr := os.Stat(file)
	if err != nil || pathErr != nil || !os.SameFile(before, currentPath) || int64(len(data)) != before.Size() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || int64(len(data)) != received {
		result.Capture = "changed_or_incomplete"
		return result
	}
	result.Capture = "captured"
	result.Bytes = data
	hash := sha256.Sum256(data)
	result.SHA256 = hex.EncodeToString(hash[:])
	return result
}

func (s *Server) handleDebugDownloads(w http.ResponseWriter, r *http.Request) {
	value, found := s.debugDownloads.snapshot(r.URL.Query().Get("id"))
	if !found {
		jsonErr(w, "download receipt not found (unknown, evicted or capture reset)", http.StatusNotFound)
		return
	}
	// Never hold the native callback's store lock across a potentially slow
	// remote HTTP write. Captured byte slices are immutable after publication.
	jsonOK(w, value)
}

func (d *debugDownloadStore) snapshot(id string) (interface{}, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id != "" {
		for _, value := range d.records {
			if value.ID == id {
				if value.Capture == "captured" {
					// Even a completed empty file has an explicit empty base64 payload.
					return struct {
						debugDownloadReceipt
						Payload []byte `json:"bytes_base64"`
					}{value, append([]byte{}, value.Bytes...)}, true
				} else {
					return value, true
				}
			}
		}
		return nil, false
	}
	metadata := make([]debugDownloadReceipt, 0, len(d.records))
	for _, value := range d.records {
		value.Bytes = nil
		metadata = append(metadata, value)
	}
	return map[string]interface{}{"capture_enabled": d.enabled, "native_supported": d.supported, "native_status_observed": d.observed, "native_install_hresult": fmt.Sprintf("0x%08x", uint32(d.installResult)), "sequence": d.sequence, "dropped": d.dropped, "records": metadata}, true
}
