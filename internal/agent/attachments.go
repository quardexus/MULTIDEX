// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/securematerial"
)

const MaxAttachmentBytes int64 = 16 << 20
const MaxTurnAttachments = 8
const MaxTurnAttachmentBytes int64 = 32 << 20
const MaxSessionAttachments = 128
const MaxSessionAttachmentBytes int64 = 512 << 20

var attachmentID = regexp.MustCompile(`^file-[a-f0-9]{32}$`)

type Attachment struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	MediaType    string    `json:"media_type"`
	Bytes        int64     `json:"bytes"`
	SHA256       string    `json:"sha256"`
	TextReadable bool      `json:"text_readable"`
	CreatedAt    time.Time `json:"created_at"`
}

type FileWindow struct {
	Attachment Attachment `json:"attachment"`
	Text       string     `json:"text"`
	Offset     int        `json:"offset"`
	NextOffset int        `json:"next_offset"`
	Total      int        `json:"total"`
}

func validAttachment(value Attachment) bool {
	if !attachmentID.MatchString(value.ID) || strings.TrimSpace(value.Name) == "" || len(value.Name) > 255 || !utf8.ValidString(value.Name) || strings.ContainsAny(value.Name, "/\\") || strings.IndexFunc(value.Name, unicode.IsControl) >= 0 || value.Name == "." || value.Name == ".." || value.Bytes < 0 || value.Bytes > MaxAttachmentBytes || !editTargetDigest.MatchString(value.SHA256) || value.CreatedAt.IsZero() {
		return false
	}
	media, _, err := mime.ParseMediaType(value.MediaType)
	return err == nil && media == value.MediaType && len(media) <= 128
}

func (s *Service) attachmentDirectory(sessionID string) (string, error) {
	conv, err := s.lookup(sessionID)
	if err != nil {
		return "", err
	}
	if conv.legacy != nil {
		return "", &Error{Code: "read_only", Detail: "legacy archives cannot own attachments"}
	}
	if !sessionName.MatchString(sessionID) {
		return "", &Error{Code: "not_found", Detail: "conversation not found"}
	}
	if _, err := attachmentDirectoryPath(s.store.root, false, sessionID); err != nil {
		return "", err
	}
	return filepath.Join(s.store.root, sessionID, "attachments"), nil
}

func (s *Service) AttachFile(ctx context.Context, sessionID, name, mediaType string, reader io.Reader) (Attachment, error) {
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	if s.isClosed() {
		return Attachment{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	directory, err := s.attachmentDirectory(sessionID)
	if err != nil {
		return Attachment{}, err
	}
	if strings.TrimSpace(name) == "" || len(name) > 255 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 || name == "." || name == ".." || reader == nil {
		return Attachment{}, &Error{Code: "invalid", Detail: "attachment requires a bounded plain filename and contents"}
	}
	data, err := io.ReadAll(io.LimitReader(attachmentReader{ctx, reader}, MaxAttachmentBytes+1))
	if err != nil {
		return Attachment{}, err
	}
	if int64(len(data)) > MaxAttachmentBytes {
		return Attachment{}, &Error{Code: "too_large", Detail: "attachment exceeds 16 MiB"}
	}
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	if mediaType == "" {
		mediaType = http.DetectContentType(data)
	}
	mediaType, _, err = mime.ParseMediaType(mediaType)
	if err != nil || len(mediaType) > 128 {
		return Attachment{}, &Error{Code: "invalid", Detail: "invalid attachment media type"}
	}
	// Image bytes, not the browser's MIME assertion, choose an image transport.
	detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	if strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(detected, "image/") {
		mediaType = detected
	}
	id, err := newID()
	if err != nil {
		return Attachment{}, err
	}
	hash := sha256.Sum256(data)
	value := Attachment{ID: "file-" + id, Name: name, MediaType: mediaType, Bytes: int64(len(data)), SHA256: hex.EncodeToString(hash[:]), TextReadable: utf8.Valid(data) && !bytes.ContainsRune(data, 0), CreatedAt: time.Now().UTC()}
	if !validAttachment(value) {
		return Attachment{}, &Error{Code: "invalid", Detail: "invalid attachment metadata"}
	}
	// Upload reads do not block shutdown. Only publication holds the admission fence.
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return Attachment{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	conv, err := s.lookup(sessionID)
	if err != nil {
		return Attachment{}, err
	}
	// Count and publication share a per-session fence: concurrent uploads
	// cannot exceed the quota. Unattached uploads count too and remain intact.
	conv.fileWrites.Lock()
	defer conv.fileWrites.Unlock()
	files, damaged, err := s.listFiles(sessionID)
	if err != nil {
		return Attachment{}, err
	}
	var storedBytes int64
	for _, file := range files {
		storedBytes += file.Bytes
	}
	for _, id := range damaged {
		if info, err := os.Lstat(filepath.Join(directory, id, "data")); err == nil {
			storedBytes += info.Size()
		}
	}
	if len(files)+len(damaged) >= MaxSessionAttachments || storedBytes+value.Bytes > MaxSessionAttachmentBytes {
		return Attachment{}, &Error{Code: "too_large", Detail: "conversation attachment quota exceeded (128 files or 512 MiB); use a new conversation"}
	}
	if _, err := attachmentDirectoryPath(s.store.root, true, sessionID, "attachments"); err != nil {
		return Attachment{}, err
	}
	staging, err := os.MkdirTemp(directory, ".staging-")
	if err != nil {
		return Attachment{}, err
	}
	// staging is created directly inside this verified session directory.
	defer os.RemoveAll(staging)
	if err := s.store.write(filepath.Join(staging, "data"), data, MaxAttachmentBytes); err != nil {
		return Attachment{}, err
	}
	raw, _ := json.Marshal(value)
	if err := s.store.write(filepath.Join(staging, "metadata.json"), raw, 4096); err != nil {
		return Attachment{}, err
	}
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	if err := os.Rename(staging, filepath.Join(directory, value.ID)); err != nil {
		return Attachment{}, err
	}
	if err := securematerial.SyncDirectory(directory); err != nil {
		return Attachment{}, err
	}
	return value, nil
}

func (s *Service) attachment(sessionID, id string) (Attachment, string, error) {
	directory, err := s.attachmentDirectory(sessionID)
	if err != nil {
		return Attachment{}, "", err
	}
	if !attachmentID.MatchString(id) {
		return Attachment{}, "", &Error{Code: "not_found", Detail: "attachment not found"}
	}
	if _, err = attachmentDirectoryPath(s.store.root, false, sessionID, "attachments", id); err != nil {
		if os.IsNotExist(err) {
			err = &Error{Code: "not_found", Detail: "attachment not found"}
		}
		return Attachment{}, "", err
	}
	data, err := readAttachmentBytes(filepath.Join(directory, id, "metadata.json"), 4096)
	if err != nil {
		return Attachment{}, "", &Error{Code: "storage", Detail: "attachment metadata is unavailable"}
	}
	var value Attachment
	if decodeMemoryJSON(data, &value) != nil || !validAttachment(value) || value.ID != id {
		return Attachment{}, "", &Error{Code: "storage", Detail: "attachment metadata is invalid"}
	}
	return value, filepath.Join(directory, id, "data"), nil
}

func (s *Service) OpenFile(sessionID, id string) (Attachment, io.ReadCloser, error) {
	value, path, err := s.attachment(sessionID, id)
	if err != nil {
		return Attachment{}, nil, err
	}
	data, err := readAttachmentBytes(path, MaxAttachmentBytes)
	if err != nil {
		return Attachment{}, nil, err
	}
	hash := sha256.Sum256(data)
	if int64(len(data)) != value.Bytes || hex.EncodeToString(hash[:]) != value.SHA256 || value.TextReadable != (utf8.Valid(data) && !bytes.ContainsRune(data, 0)) {
		return Attachment{}, nil, &Error{Code: "storage", Detail: "attachment bytes do not match immutable metadata"}
	}
	// Return verified immutable bytes, never a live handle a native agent could mutate.
	return value, io.NopCloser(bytes.NewReader(data)), nil
}

func (s *Service) ListFiles(sessionID string) ([]Attachment, error) {
	values, damaged, err := s.listFiles(sessionID)
	if len(damaged) > 0 {
		log.Printf("%d attachments of session %q have no readable record and are left out: %s", len(damaged), sessionID, strings.Join(damaged, ", "))
	}
	return values, err
}

func (s *Service) listFiles(sessionID string) (values []Attachment, damaged []string, err error) {
	directory, err := s.attachmentDirectory(sessionID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := attachmentDirectoryPath(s.store.root, false, sessionID, "attachments"); err != nil {
		if os.IsNotExist(err) {
			return []Attachment{}, nil, nil
		}
		return nil, nil, err
	}
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return []Attachment{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	values = []Attachment{}
	for _, entry := range entries {
		if !attachmentID.MatchString(entry.Name()) {
			continue
		}
		value, _, err := s.attachment(sessionID, entry.Name())
		if err != nil {
			damaged = append(damaged, entry.Name())
			continue
		}
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].CreatedAt.Equal(values[j].CreatedAt) {
			return values[i].ID < values[j].ID
		}
		return values[i].CreatedAt.Before(values[j].CreatedAt)
	})
	return values, damaged, nil
}

func (s *Service) ReadFile(sessionID, id string, offset, limit int) (FileWindow, error) {
	if offset < 0 || limit < 1 || limit > 4096 {
		return FileWindow{}, &Error{Code: "invalid", Detail: "file window requires nonnegative offset and limit 1..4096 Unicode characters"}
	}
	value, file, err := s.OpenFile(sessionID, id)
	if err != nil {
		return FileWindow{}, err
	}
	defer file.Close()
	if !value.TextReadable {
		return FileWindow{}, &Error{Code: "binary_file", Detail: "file is not UTF-8 text; use a supported multimodal provider or download/native file handling"}
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return FileWindow{}, err
	}
	chars := []rune(string(data))
	if offset > len(chars) {
		return FileWindow{}, &Error{Code: "invalid", Detail: "offset exceeds attachment text"}
	}
	end := min(len(chars), offset+limit)
	return FileWindow{Attachment: value, Text: string(chars[offset:end]), Offset: offset, NextOffset: end, Total: len(chars)}, nil
}

func (s *Service) resolveAttachments(sessionID string, ids []string) ([]Attachment, error) {
	if len(ids) > MaxTurnAttachments {
		return nil, &Error{Code: "invalid", Detail: "a turn accepts at most eight attachments"}
	}
	var values []Attachment
	seen := map[string]bool{}
	var total int64
	for _, id := range ids {
		if seen[id] {
			return nil, &Error{Code: "invalid", Detail: "duplicate attachment"}
		}
		seen[id] = true
		value, reader, err := s.OpenFile(sessionID, id)
		if err != nil {
			return nil, err
		}
		reader.Close()
		total += value.Bytes
		if total > MaxTurnAttachmentBytes {
			return nil, &Error{Code: "too_large", Detail: "turn attachments exceed 32 MiB"}
		}
		values = append(values, value)
	}
	return values, nil
}

func (s *Service) readAttachedFile(scope CallScope, id string, offset, limit int) (FileWindow, error) {
	conv, err := s.lookup(scope.SessionID)
	if err != nil {
		return FileWindow{}, err
	}
	s.load(conv)
	conv.mu.Lock()
	found := false
	accepted := -1
	for index, turn := range conv.turns {
		if turn.ID == scope.TurnID {
			accepted = index
			break
		}
	}
	for index := 0; index <= accepted; index++ {
		for _, attachment := range turnAttachments(conv.turns[index]) {
			if attachment.ID == id {
				found = true
			}
		}
	}
	conv.mu.Unlock()
	if !found {
		return FileWindow{}, &Error{Code: "not_found", Detail: "file is not attached to this conversation's accepted context"}
	}
	return s.ReadFile(scope.SessionID, id, offset, limit)
}

func validateTurnAttachments(values []Attachment) error {
	if len(values) > MaxTurnAttachments {
		return fmt.Errorf("too many turn attachments")
	}
	seen := map[string]bool{}
	var total int64
	for _, value := range values {
		if !validAttachment(value) || seen[value.ID] {
			return fmt.Errorf("invalid turn attachment")
		}
		seen[value.ID] = true
		total += value.Bytes
	}
	if total > MaxTurnAttachmentBytes {
		return fmt.Errorf("turn attachments exceed size bound")
	}
	return nil
}

// Tool windows fit completely into an observation; JSON escaping must not
// force recursive results.read calls just to recover the file's next offset.
func boundedFileWindow(window FileWindow) (json.RawMessage, error) {
	for {
		window.NextOffset = window.Offset + utf8.RuneCountInString(window.Text)
		raw, err := json.Marshal(window)
		if err != nil || len(raw) <= resultPreviewBytes {
			return raw, err
		}
		chars := []rune(window.Text)
		window.Text = string(chars[:len(chars)*3/4])
	}
}
