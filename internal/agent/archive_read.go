// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

func (a *callArchive) openPrefix(p ArchivePrefix, field string) (archiveSource, error) {
	if p.Seq == 0 || p.Bytes <= 0 || !archiveFieldName.MatchString(field) {
		return nil, fmt.Errorf("invalid archive prefix or field")
	}
	if n, ok := p.Fields[field]; !ok || n < 0 {
		return nil, fmt.Errorf("archive field not found")
	}
	file, err := a.open(p.SessionID, p.CallID)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < p.Bytes {
		file.Close()
		return nil, fmt.Errorf("archive prefix is unavailable")
	}
	return file, nil
}

// sealedFields reads text fields of a finished call. It returns nil when the
// record is open, damaged or larger than a recovery may load.
func (a *callArchive) sealedFields(sessionID, callID string, names ...string) map[string]string {
	info, err := a.stat(sessionID, callID)
	if err != nil || info.Size() > 64<<20 {
		return nil
	}
	prefix, err := a.Recover(sessionID, callID)
	if err != nil || !prefix.Sealed || prefix.UnknownTail {
		return nil
	}
	file, err := a.openPrefix(prefix, "input")
	if err != nil {
		return nil
	}
	defer file.Close()
	fields := map[string]*strings.Builder{}
	for _, name := range names {
		fields[name] = &strings.Builder{}
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, prefix.Bytes), archiveRecordBytes)
	for consumed := int64(0); consumed < prefix.Bytes; {
		record, size, err := archiveLine(reader)
		if err != nil {
			return nil
		}
		consumed += size
		if target := fields[record.Field]; record.Kind == "text" && target != nil {
			if target.Len()+len(record.Text) > 32<<20 {
				return nil
			}
			target.WriteString(record.Text)
		}
	}
	texts := make(map[string]string, len(fields))
	for name, text := range fields {
		texts[name] = text.String()
	}
	return texts
}

// wholeField reads a small field of a call, such as its terminal record, in full.
func (a *callArchive) wholeField(p ArchivePrefix, field string) (string, bool) {
	total := p.Fields[field]
	if total > 1<<20 {
		return "", false
	}
	var text strings.Builder
	for offset := int64(0); offset < total; {
		window, err := a.Read(p, field, offset, 4096)
		if err != nil || window.NextOffset <= offset {
			return "", false
		}
		text.WriteString(window.Text)
		offset = window.NextOffset
	}
	return text.String(), true
}

// Read scans bounded records and allocates only the requested window, never the
// complete field. Prefix totals come from the writer or Recover, not UI input.
func (a *callArchive) Read(p ArchivePrefix, field string, offset int64, limit int) (ArchiveWindow, error) {
	out := ArchiveWindow{Field: field, Seq: p.Seq, Bytes: p.Bytes, Offset: offset, NextOffset: offset, Total: p.Fields[field], Sealed: p.Sealed, Source: p.Source, UnknownTail: p.UnknownTail}
	if offset < 0 || offset > out.Total || limit < 0 {
		return out, fmt.Errorf("invalid archive window")
	}
	if limit == 0 {
		limit = 2048
	}
	limit = min(limit, 4096)
	file, err := a.openPrefix(p, field)
	if err != nil {
		return out, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, p.Bytes), archiveRecordBytes)
	chars := make([]rune, 0, limit)
	var seq uint64
	var consumed int64
	for consumed < p.Bytes && len(chars) < limit {
		r, n, err := archiveLine(reader)
		if err != nil {
			return out, err
		}
		consumed += n
		seq++
		if r.Seq != seq || seq > p.Seq || seq == 1 && (r.Kind != "begin" || r.Schema != archiveSchema || r.SessionID != p.SessionID || r.CallID != p.CallID) {
			return out, fmt.Errorf("mismatched archive prefix")
		}
		if r.Kind != "text" || r.Field != field {
			continue
		}
		runes := []rune(r.Text)
		for i, ch := range runes {
			position := r.Offset + int64(i)
			if position >= offset && position < out.Total {
				chars = append(chars, ch)
			}
			if len(chars) == limit {
				break
			}
		}
	}
	if len(chars) == 0 && offset < out.Total {
		return out, fmt.Errorf("archive field prefix is incomplete")
	}
	out.Text = string(chars)
	for {
		out.NextOffset = offset + int64(utf8.RuneCountInString(out.Text))
		raw, _ := json.Marshal(out)
		if len(raw) <= archiveReplyBytes {
			return out, nil
		}
		chars = chars[:len(chars)*3/4]
		out.Text = string(chars)
	}
}

// Cursor tails contain source positions, never caller-supplied evidence text.
// At most 63 runes are retained to match literals across chunk/page boundaries.
type archiveTail struct {
	At    int64  `json:"a"`
	Seq   uint64 `json:"s"`
	Skip  int    `json:"k"`
	Count int    `json:"n"`
}

func (t archiveTail) MarshalJSON() ([]byte, error) {
	return json.Marshal([4]int64{t.At, int64(t.Seq), int64(t.Skip), int64(t.Count)})
}
func (t *archiveTail) UnmarshalJSON(raw []byte) error {
	var values []int64
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	if len(values) != 4 || values[0] < 0 || values[1] <= 0 || values[2] < 0 || values[2] > archiveChunkBytes || values[3] <= 0 || values[3] > 64 {
		return fmt.Errorf("invalid archive cursor suffix")
	}
	*t = archiveTail{values[0], uint64(values[1]), int(values[2]), int(values[3])}
	return nil
}

type archiveCursor struct {
	Session     string        `json:"s"`
	Call        string        `json:"c"`
	Seq         uint64        `json:"v"`
	Bytes       int64         `json:"b"`
	Field       string        `json:"f"`
	Query       string        `json:"q"`
	At          int64         `json:"a"`
	NextSeq     uint64        `json:"n"`
	Skip        int           `json:"k,omitempty"`
	FieldOffset int64         `json:"o"`
	Tail        []archiveTail `json:"t,omitempty"`
}
type archiveRune struct {
	value  rune
	at     int64
	seq    uint64
	index  int
	offset int64
}
type archiveCountReader struct {
	reader io.Reader
	n      int64
}

func (r *archiveCountReader) Read(b []byte) (int, error) {
	n, err := r.reader.Read(b)
	r.n += int64(n)
	return n, err
}

func readArchiveAt(file io.ReaderAt, at, bound int64) (archiveRecord, int64, error) {
	if at < 0 || at >= bound {
		return archiveRecord{}, 0, fmt.Errorf("invalid archive cursor position")
	}
	counted := &archiveCountReader{reader: io.NewSectionReader(file, at, min(int64(archiveRecordBytes), bound-at))}
	// Small buffering bounds the overhead of validating many one-rune chunks.
	r, _, err := archiveLine(bufio.NewReaderSize(counted, 256))
	return r, counted.n, err
}

func (c archiveCursor) encoded() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}
func cursorTail(chars []archiveRune) []archiveTail {
	out := []archiveTail{}
	for _, ch := range chars {
		if len(out) > 0 && out[len(out)-1].At == ch.at && out[len(out)-1].Skip+out[len(out)-1].Count == ch.index {
			out[len(out)-1].Count++
			continue
		}
		out = append(out, archiveTail{ch.at, ch.seq, ch.index, 1})
	}
	return out
}

// Search uses literal Unicode matching within one field. The cursor pins the
// byte prefix and query. Each call reads at most scanBytes, including validation
// of a cross-page suffix; no provider, tool or writable archive is opened.
func (a *callArchive) Search(p ArchivePrefix, field, query, cursor string, limit, scanBytes int) (ArchiveSearch, error) {
	out := ArchiveSearch{Matches: []ArchiveMatch{}, Seq: p.Seq, Bytes: p.Bytes}
	needle := []rune(query)
	if !utf8.ValidString(query) || len(needle) == 0 || len(needle) > 64 || limit < 0 || scanBytes < 0 {
		return out, fmt.Errorf("invalid archive search")
	}
	if limit == 0 {
		limit = 10
	}
	limit = min(limit, 20)
	if scanBytes == 0 {
		scanBytes = 256 << 10
	}
	scanBytes = max(2*archiveRecordBytes, min(scanBytes, 1<<20))
	c := archiveCursor{Session: p.SessionID, Call: p.CallID, Seq: p.Seq, Bytes: p.Bytes, Field: field, Query: query, NextSeq: 1}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(raw) > archiveReplyBytes || json.Unmarshal(raw, &c) != nil {
			return out, fmt.Errorf("invalid archive search cursor")
		}
		if c.Session != p.SessionID || c.Call != p.CallID || c.Seq != p.Seq || c.Bytes != p.Bytes || c.Field != field || c.Query != query {
			return out, fmt.Errorf("archive search cursor differs from pinned scope")
		}
	}
	if c.At < 0 || c.At > p.Bytes || c.NextSeq == 0 || c.NextSeq > p.Seq+1 || c.Skip < 0 || c.FieldOffset < 0 || c.FieldOffset > p.Fields[field] || len(c.Tail) >= len(needle) {
		return out, fmt.Errorf("invalid archive search cursor range")
	}
	file, err := a.openPrefix(p, field)
	if err != nil {
		return out, err
	}
	defer file.Close()
	// Check identity even when resuming at a later physical position.
	header, read, err := readArchiveAt(file, 0, p.Bytes)
	out.ScannedBytes += read
	if err != nil || header.Seq != 1 || header.Kind != "begin" || header.Schema != archiveSchema || header.SessionID != p.SessionID || header.CallID != p.CallID {
		return out, fmt.Errorf("mismatched archive header")
	}
	carry := make([]archiveRune, 0, len(needle))
	totalTail := 0
	for _, part := range c.Tail {
		if part.Count <= 0 || part.Skip < 0 {
			return out, fmt.Errorf("invalid archive cursor suffix")
		}
		totalTail += part.Count
	}
	if totalTail >= len(needle) || int64(totalTail) > c.FieldOffset {
		return out, fmt.Errorf("invalid archive cursor suffix size")
	}
	nextOffset := c.FieldOffset - int64(totalTail)
	for _, part := range c.Tail {
		r, n, err := readArchiveAt(file, part.At, p.Bytes)
		out.ScannedBytes += n
		chars := []rune(r.Text)
		if err != nil || r.Seq != part.Seq || r.Kind != "text" || r.Field != field || part.Skip > len(chars) || part.Count > len(chars)-part.Skip || r.Offset+int64(part.Skip) != nextOffset || part.At > c.At || part.At == c.At && part.Skip+part.Count > c.Skip {
			return out, fmt.Errorf("archive cursor suffix differs from stored text")
		}
		for i := part.Skip; i < part.Skip+part.Count; i++ {
			carry = append(carry, archiveRune{chars[i], part.At, r.Seq, i, nextOffset})
			nextOffset++
		}
	}
	if out.ScannedBytes >= int64(scanBytes) {
		return out, fmt.Errorf("archive cursor verification exceeds scan budget")
	}
	counted := &archiveCountReader{reader: io.NewSectionReader(file, c.At, min(p.Bytes-c.At, int64(scanBytes)-out.ScannedBytes))}
	reader := bufio.NewReaderSize(counted, 4096)
	finish := func() (ArchiveSearch, error) {
		out.ScannedBytes += counted.n
		out.Complete = c.At == p.Bytes && c.Skip == 0
		if !out.Complete {
			c.Tail = cursorTail(carry)
			out.NextCursor = c.encoded()
		}
		raw, _ := json.Marshal(out)
		if len(raw) > archiveReplyBytes {
			return out, fmt.Errorf("archive search response exceeds budget")
		}
		return out, nil
	}
	for c.At < p.Bytes {
		r, n, err := archiveLine(reader)
		if err != nil {
			if err == io.EOF && c.At+n < p.Bytes {
				return finish()
			} // budget ended inside next record
			if err == io.EOF && n == 0 {
				return finish()
			}
			return out, fmt.Errorf("read pinned archive search: %w", err)
		}
		if r.Seq != c.NextSeq || r.Seq > p.Seq {
			return out, fmt.Errorf("archive search cursor sequence differs")
		}
		if r.Kind == "text" && r.Field == field {
			chars := []rune(r.Text)
			if c.Skip > len(chars) || r.Offset+int64(c.Skip) != c.FieldOffset {
				return out, fmt.Errorf("archive search field offset differs")
			}
			for i := c.Skip; i < len(chars); i++ {
				beforeCarry := carry
				beforeOffset, beforeSkip := c.FieldOffset, c.Skip
				beforeMatches := len(out.Matches)
				carry = append(carry, archiveRune{chars[i], c.At, r.Seq, i, c.FieldOffset})
				c.FieldOffset++
				c.Skip = i + 1
				if len(carry) == len(needle) {
					matched := true
					for j, ch := range needle {
						if carry[j].value != ch {
							matched = false
							break
						}
					}
					if matched {
						out.Matches = append(out.Matches, ArchiveMatch{carry[0].offset, c.FieldOffset, query})
					}
					carry = carry[1:]
				}
				if len(out.Matches) > beforeMatches {
					trial := out
					copyCursor := c
					copyCursor.Tail = cursorTail(carry)
					trial.NextCursor = copyCursor.encoded()
					raw, _ := json.Marshal(trial)
					if len(raw) > archiveReplyBytes {
						carry = beforeCarry
						c.FieldOffset, c.Skip = beforeOffset, beforeSkip
						out.Matches = out.Matches[:beforeMatches]
						return finish()
					}
				}
				if len(out.Matches) >= limit {
					return finish()
				}
			}
		} else if c.Skip != 0 {
			return out, fmt.Errorf("archive cursor skips a different field")
		}
		c.At += n
		c.NextSeq++
		c.Skip = 0
		// Stop while enough room remains for the bounded source-position cursor.
		c.Tail = cursorTail(carry)
		trial := out
		trial.NextCursor = c.encoded()
		raw, _ := json.Marshal(trial)
		if len(raw) > archiveReplyBytes-512 {
			return finish()
		}
	}
	if c.NextSeq != p.Seq+1 || c.FieldOffset != p.Fields[field] {
		return out, fmt.Errorf("archive prefix total differs")
	}
	return finish()
}
