// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/agentkit"
)

const nativeHistoryPageBytes = 256 << 10
const nativeHistoryRecordBytes = 64 << 10

type nativeBodyRecord struct {
	Version string `json:"version"`
	File    string `json:"file"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Text    bool   `json:"text"`
}

func validNativeBody(record nativeBodyRecord) bool {
	return record.Version == "1.0" && strings.HasPrefix(record.File, "blob-") && legacyIDPattern.MatchString(record.File) && record.Size >= 0 && editTargetDigest.MatchString(record.SHA256)
}

func (s *Service) nativeHistoryPagePath(id string, page int) string {
	return filepath.Join(s.nativeImportDir(id), fmt.Sprintf("page-%012d.json", page))
}

// Compatibility readers below serve only previously saved local archives.
// New native connections never create these files or call provider readers.
type nativePageCursor struct {
	Session  string `json:"s"`
	Snapshot string `json:"v"`
	Page     int    `json:"p"`
	Item     int    `json:"i"`
}

func encodeNativePageCursor(cursor nativePageCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (s *Service) readyNativeImport(id string) (*conversation, nativeImportRecord, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return nil, nativeImportRecord{}, err
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.meta.Native == nil {
		return nil, nativeImportRecord{}, &Error{Code: "not_found", Detail: "native history not found"}
	}
	if conv.nativeImport == nil || conv.nativeImport.Status.State != "ready" {
		return nil, nativeImportRecord{}, &Error{Code: "capability_unsupported", Detail: "earlier external messages are not imported; use the local conversation history"}
	}
	return conv, *conv.nativeImport, nil
}

// NativeHistory returns the immutable retained archive. The provider itself
// restores its current branch; this archive is never sent back as a prompt.
func (s *Service) NativeHistory(id, view, cursor string, limit int) (NativeHistoryPage, error) {
	_, record, err := s.readyNativeImport(id)
	if err != nil {
		return NativeHistoryPage{}, err
	}
	if view != "" && view != agentkit.NativeHistoryArchive {
		return NativeHistoryPage{}, &Error{Code: "invalid", Detail: "imported history view must be archive"}
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return NativeHistoryPage{}, &Error{Code: "invalid", Detail: "history limit must be between 1 and 200"}
	}
	position := nativePageCursor{Session: id, Snapshot: record.Snapshot.ID}
	if cursor != "" {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(cursor)
		if decodeErr != nil || len(raw) > 4096 || json.Unmarshal(raw, &position) != nil || position.Session != id || position.Snapshot != record.Snapshot.ID || position.Page < 0 || position.Page >= record.Pages || position.Item < 0 {
			return NativeHistoryPage{}, &Error{Code: "invalid", Detail: "invalid native history cursor"}
		}
	}
	out := NativeHistoryPage{Version: "1.0", SessionID: id, Snapshot: record.Snapshot, Items: []agentkit.NativeHistoryItem{}}
	bytes := 0
	for position.Page < record.Pages {
		var page NativeHistoryPage
		if err = readJSON(s.nativeHistoryPagePath(id, position.Page), &page); err != nil || page.SessionID != id || page.Snapshot.ID != record.Snapshot.ID {
			return NativeHistoryPage{}, &Error{Code: "storage", Detail: "imported native history page is unavailable"}
		}
		if position.Item > len(page.Items) {
			return NativeHistoryPage{}, &Error{Code: "invalid", Detail: "invalid native item cursor"}
		}
		for position.Item < len(page.Items) {
			item := page.Items[position.Item]
			raw, _ := json.Marshal(item)
			if len(out.Items) > 0 && (len(out.Items) >= limit || bytes+len(raw) > nativeHistoryPageBytes) {
				out.NextCursor = encodeNativePageCursor(position)
				return out, nil
			}
			out.Items = append(out.Items, item)
			bytes += len(raw)
			position.Item++
		}
		position.Page++
		position.Item = 0
	}
	return out, nil
}

func (s *Service) NativeHistoryText(id, ref string, offset int64, limit int) (agentkit.NativeRecordPage, error) {
	if _, _, err := s.readyNativeImport(id); err != nil {
		return agentkit.NativeRecordPage{}, err
	}
	if !strings.HasPrefix(ref, "body-") || !editTargetDigest.MatchString(strings.TrimPrefix(ref, "body-")) || offset < 0 {
		return agentkit.NativeRecordPage{}, &Error{Code: "invalid", Detail: "invalid native history body reference or offset"}
	}
	if limit == 0 {
		limit = nativeHistoryRecordBytes
	}
	if limit < 4 || limit > nativeHistoryPageBytes {
		return agentkit.NativeRecordPage{}, &Error{Code: "invalid", Detail: "native history text limit must be 4..262144 bytes"}
	}
	dir := filepath.Join(s.nativeImportDir(id), "bodies")
	var record nativeBodyRecord
	if readJSON(filepath.Join(dir, ref+".json"), &record) != nil || !validNativeBody(record) {
		return agentkit.NativeRecordPage{}, &Error{Code: "not_found", Detail: "native history body not found"}
	}
	if offset > record.Size {
		return agentkit.NativeRecordPage{}, &Error{Code: "invalid", Detail: "native history byte offset exceeds record size"}
	}
	file, err := os.Open(filepath.Join(dir, record.File))
	if err != nil {
		return agentkit.NativeRecordPage{}, &Error{Code: "storage", Detail: "native history body unavailable"}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != record.Size {
		return agentkit.NativeRecordPage{}, &Error{Code: "storage", Detail: "native history body has changed"}
	}
	size := min(int64(limit), record.Size-offset)
	data := make([]byte, size)
	if _, err = file.ReadAt(data, offset); err != nil && err != io.EOF {
		return agentkit.NativeRecordPage{}, err
	}
	// Both decoded text and raw JSON are readable. Binary provider records use
	// base64 Data; their bytes never pass through a lossy string conversion.
	textData := record.Text || utf8.Valid(data)
	if record.Text || !textData && size < int64(limit)+utf8.UTFMax && offset+size < record.Size {
		for removed := 0; removed < utf8.UTFMax && len(data) > 0 && !utf8.Valid(data); removed++ {
			data = data[:len(data)-1]
		}
		textData = utf8.Valid(data) && len(data) > 0
		if record.Text && !textData && size > 0 {
			return agentkit.NativeRecordPage{}, &Error{Code: "invalid", Detail: "native text offset is not a UTF-8 boundary"}
		}
		if !textData && !record.Text {
			data = make([]byte, size)
			_, _ = file.ReadAt(data, offset)
		}
	}
	result := agentkit.NativeRecordPage{Unit: "bytes", Offset: offset, NextOffset: offset + int64(len(data)), TotalBytes: record.Size, EOF: offset+int64(len(data)) == record.Size}
	if textData {
		result.Text = string(data)
	} else {
		result.Data = data
	}
	return result, nil
}
