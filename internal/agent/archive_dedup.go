// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"
)

// A deduplicated container (call-<id>.jsonl.mdxd) serves the exact JSONL bytes
// of one sealed call. Its body lists literal envelope bytes (each text record's
// JSON outside its text value, plus the begin and seal records) and ranges of
// per-field streams. A field stream is the concatenation of the JSON-escaped
// text values of that field's records, cut into content-defined chunks. Every
// chunk is stored once per chat, gzip-compressed, in append-only pack files
// beside the calls (chunks-<n>.pack). The container pins each chunk by pack,
// record offset, stored and raw length and SHA-256, and the whole logical
// stream by length and SHA-256.
//
// File: 16-byte header (magic, version, flags), gzip body, 96-byte footer
// (magic, body stored and raw length, logical length, logical SHA-256, body
// SHA-256). Pack: 16-byte header, then records of a 48-byte header (magic, raw
// and stored length, SHA-256, CRC-32C of those fields) and gzip data.
const (
	archiveDedupSuffix      = ".mdxd"
	archiveDedupVersion     = 1
	archiveDedupHeaderBytes = 16
	archiveDedupFooterBytes = 96
	archiveDedupBodyBytes   = 32 << 20
	archiveDedupMaxLogical  = 1 << 30
	archiveDedupMaxFields   = 4096
	archiveDedupCacheChunks = 4

	archivePackVersion     = 1
	archivePackHeaderBytes = 16
	archivePackRecordBytes = 48
	archivePackMaxBytes    = 64 << 20
	archivePackMaxNumber   = 999999

	archiveChunkMinBytes    = 2 << 10
	archiveChunkAvgBytes    = 16 << 10
	archiveChunkMaxBytes    = 64 << 10
	archiveChunkStoredBytes = archiveChunkMaxBytes + 1024
)

var archiveDedupMagic = [8]byte{'M', 'D', 'X', 'A', 'R', 'C', 'D', '1'}
var archiveDedupFooterMagic = [8]byte{'M', 'D', 'X', 'A', 'R', 'D', 'I', '1'}
var archivePackMagic = [8]byte{'M', 'D', 'X', 'P', 'A', 'C', 'K', '1'}
var archiveChunkMagic = [4]byte{'M', 'D', 'X', 'K'}
var archiveChecksumTable = crc32.MakeTable(crc32.Castagnoli)

func archivePackName(number uint32) string { return fmt.Sprintf("chunks-%06d.pack", number) }

type archiveChunkRef struct {
	pack   uint32
	at     int64
	stored uint32
	raw    uint32
	sum    [32]byte
}

func (r archiveChunkRef) end() int64 { return r.at + archivePackRecordBytes + int64(r.stored) }

func archiveChunkHeader(raw, stored uint32, sum [32]byte) []byte {
	header := make([]byte, archivePackRecordBytes)
	copy(header, archiveChunkMagic[:])
	binary.LittleEndian.PutUint32(header[4:8], raw)
	binary.LittleEndian.PutUint32(header[8:12], stored)
	copy(header[12:44], sum[:])
	binary.LittleEndian.PutUint32(header[44:], crc32.Checksum(header[:44], archiveChecksumTable))
	return header
}

func parseArchiveChunkHeader(header []byte) (uint32, uint32, [32]byte, bool) {
	var sum [32]byte
	if len(header) != archivePackRecordBytes || !bytes.Equal(header[:4], archiveChunkMagic[:]) ||
		binary.LittleEndian.Uint32(header[44:]) != crc32.Checksum(header[:44], archiveChecksumTable) {
		return 0, 0, sum, false
	}
	raw, stored := binary.LittleEndian.Uint32(header[4:8]), binary.LittleEndian.Uint32(header[8:12])
	copy(sum[:], header[12:44])
	return raw, stored, sum, raw > 0 && raw <= archiveChunkMaxBytes && stored > 0 && stored <= archiveChunkStoredBytes
}

// archiveGunzip accepts exactly one gzip member that inflates to size bytes.
func archiveGunzip(compressed []byte, size int) ([]byte, error) {
	source := bytes.NewReader(compressed)
	reader, err := gzip.NewReader(source)
	if err != nil {
		return nil, err
	}
	reader.Multistream(false)
	data := make([]byte, size+1)
	n, err := io.ReadFull(reader, data)
	closeErr := reader.Close()
	if err != io.ErrUnexpectedEOF || n != size || closeErr != nil || source.Len() != 0 {
		if err == nil || err == io.ErrUnexpectedEOF {
			err = fmt.Errorf("compressed size differs")
		}
		return nil, err
	}
	return data[:n], nil
}

// readArchiveChunk returns a chunk only when its record header, compressed
// framing, length and SHA-256 all match the reference.
func readArchiveChunk(pack io.ReaderAt, ref archiveChunkRef) ([]byte, error) {
	record := make([]byte, archivePackRecordBytes+int(ref.stored))
	if _, err := pack.ReadAt(record, ref.at); err != nil {
		return nil, fmt.Errorf("read archive chunk: %w", err)
	}
	raw, stored, sum, ok := parseArchiveChunkHeader(record[:archivePackRecordBytes])
	if !ok || raw != ref.raw || stored != ref.stored || sum != ref.sum {
		return nil, fmt.Errorf("archive chunk record differs from its reference")
	}
	data, err := archiveGunzip(record[archivePackRecordBytes:], int(raw))
	if err != nil {
		return nil, fmt.Errorf("archive chunk data: %w", err)
	}
	if sha256.Sum256(data) != ref.sum {
		return nil, fmt.Errorf("archive chunk checksum differs")
	}
	return data, nil
}

type archiveDedupField struct {
	name   string
	size   int64
	chunks []archiveChunkRef
	ends   []int64
}

// A segment is literal envelope bytes followed by a range of one field
// stream. The last segment holds only the trailing literal (field -1).
type archiveDedupSegment struct {
	at, literal, literals int64
	field                 int
	stream, length        int64
}

func (s archiveDedupSegment) end() int64 { return s.at + s.literals + s.length }

type archiveDedupLayout struct {
	size     int64
	digest   [32]byte
	fields   []archiveDedupField
	segments []archiveDedupSegment
	literals []byte
	packs    map[uint32]int64 // highest referenced record end per pack
}

type archiveBodyReader struct {
	data []byte
	bad  bool
}

func (r *archiveBodyReader) number(limit uint64) uint64 {
	if r.bad {
		return 0
	}
	value, n := binary.Uvarint(r.data)
	if n <= 0 || value > limit {
		r.bad = true
		return 0
	}
	r.data = r.data[n:]
	return value
}

func (r *archiveBodyReader) take(n uint64) []byte {
	if r.bad || n > uint64(len(r.data)) {
		r.bad = true
		return nil
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out
}

func parseArchiveDedupBody(body []byte, size int64) (*archiveDedupLayout, error) {
	invalid := fmt.Errorf("invalid deduplicated archive layout")
	r := &archiveBodyReader{data: body}
	layout := &archiveDedupLayout{size: size, packs: map[uint32]int64{}}
	count := r.number(archiveDedupMaxFields)
	names := map[string]bool{}
	for range count {
		name := string(r.take(r.number(96)))
		fieldSize := int64(r.number(uint64(size)))
		chunks := r.number(uint64(len(r.data)) / 36)
		if r.bad || !archiveFieldName.MatchString(name) || names[name] {
			return nil, invalid
		}
		names[name] = true
		field := archiveDedupField{name: name, size: fieldSize, chunks: make([]archiveChunkRef, 0, chunks), ends: make([]int64, 0, chunks)}
		var end int64
		for range chunks {
			ref := archiveChunkRef{
				pack:   uint32(r.number(archivePackMaxNumber)),
				at:     int64(r.number(archivePackMaxBytes)),
				stored: uint32(r.number(archiveChunkStoredBytes)),
				raw:    uint32(r.number(archiveChunkMaxBytes)),
			}
			copy(ref.sum[:], r.take(32))
			if r.bad || ref.pack == 0 || ref.at < archivePackHeaderBytes || ref.stored == 0 || ref.raw == 0 {
				return nil, invalid
			}
			end += int64(ref.raw)
			field.chunks, field.ends = append(field.chunks, ref), append(field.ends, end)
			layout.packs[ref.pack] = max(layout.packs[ref.pack], ref.end())
		}
		if end != field.size {
			return nil, invalid
		}
		layout.fields = append(layout.fields, field)
	}
	segments := r.number(uint64(len(r.data)) / 3)
	consumed := make([]int64, len(layout.fields))
	layout.segments = make([]archiveDedupSegment, 0, segments+1)
	var at, literal int64
	for range segments {
		literals := int64(r.number(uint64(size)))
		field := r.number(uint64(len(layout.fields)))
		length := int64(r.number(uint64(size)))
		if r.bad || field >= uint64(len(layout.fields)) || length <= 0 || literals > size-at || length > size-at-literals ||
			consumed[field]+length > layout.fields[field].size {
			return nil, invalid
		}
		layout.segments = append(layout.segments, archiveDedupSegment{at: at, literal: literal, literals: literals, field: int(field), stream: consumed[field], length: length})
		at, literal, consumed[field] = at+literals+length, literal+literals, consumed[field]+length
	}
	trailing := int64(r.number(uint64(size)))
	if r.bad || trailing > size-at {
		return nil, invalid
	}
	layout.segments = append(layout.segments, archiveDedupSegment{at: at, literal: literal, literals: trailing, field: -1})
	at, literal = at+trailing, literal+trailing
	if at != size || int64(len(r.data)) != literal {
		return nil, invalid
	}
	for i := range layout.fields {
		if consumed[i] != layout.fields[i].size {
			return nil, invalid
		}
	}
	layout.literals = r.data
	return layout, nil
}

type archiveDedupCached struct {
	pack uint32
	at   int64
	data []byte
	used uint64
}

// dedupArchive keeps the parsed body and its pack handles. It never caches
// more than archiveDedupCacheChunks chunks, so memory is bounded by the body.
type dedupArchive struct {
	mu       sync.Mutex
	info     os.FileInfo
	layout   *archiveDedupLayout
	packs    map[uint32]*os.File
	cache    [archiveDedupCacheChunks]archiveDedupCached
	clock    uint64
	position int64
	closed   bool
}

// parseDedupArchive validates the container read from file (which the caller
// still owns). Its packs are not open yet.
func parseDedupArchive(file *os.File) (*dedupArchive, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < archiveDedupHeaderBytes+archiveDedupFooterBytes {
		return nil, fmt.Errorf("invalid deduplicated archive file")
	}
	header := make([]byte, archiveDedupHeaderBytes)
	footer := make([]byte, archiveDedupFooterBytes)
	if _, err := file.ReadAt(header, 0); err != nil {
		return nil, err
	}
	if _, err := file.ReadAt(footer, info.Size()-archiveDedupFooterBytes); err != nil {
		return nil, err
	}
	if !bytes.Equal(header[:8], archiveDedupMagic[:]) || binary.LittleEndian.Uint32(header[8:12]) != archiveDedupVersion ||
		binary.LittleEndian.Uint32(header[12:]) != 0 || !bytes.Equal(footer[:8], archiveDedupFooterMagic[:]) {
		return nil, fmt.Errorf("unsupported deduplicated archive format")
	}
	stored := binary.LittleEndian.Uint64(footer[8:16])
	raw := binary.LittleEndian.Uint64(footer[16:24])
	size := binary.LittleEndian.Uint64(footer[24:32])
	if stored == 0 || stored != uint64(info.Size())-archiveDedupHeaderBytes-archiveDedupFooterBytes || raw == 0 ||
		raw > archiveDedupBodyBytes || size == 0 || size > archiveDedupMaxLogical {
		return nil, fmt.Errorf("invalid deduplicated archive bounds")
	}
	compressed := make([]byte, stored)
	if _, err := file.ReadAt(compressed, archiveDedupHeaderBytes); err != nil {
		return nil, err
	}
	body, err := archiveGunzip(compressed, int(raw))
	if err != nil {
		return nil, fmt.Errorf("deduplicated archive body: %w", err)
	}
	if digest := sha256.Sum256(body); !bytes.Equal(digest[:], footer[64:96]) {
		return nil, fmt.Errorf("deduplicated archive body checksum differs")
	}
	layout, err := parseArchiveDedupBody(body, int64(size))
	if err != nil {
		return nil, err
	}
	copy(layout.digest[:], footer[32:64])
	return &dedupArchive{info: info, layout: layout, packs: make(map[uint32]*os.File, len(layout.packs))}, nil
}

// openDedupArchive also opens every pack the container references inside root.
func openDedupArchive(root *os.Root, file *os.File) (*dedupArchive, error) {
	out, err := parseDedupArchive(file)
	if err != nil {
		return nil, err
	}
	for number, end := range out.layout.packs {
		pack, err := openArchiveRegular(root, archivePackName(number))
		if err != nil {
			out.closePacks()
			return nil, fmt.Errorf("open archive chunk pack: %w", err)
		}
		out.packs[number] = pack
		packInfo, err := pack.Stat()
		if err != nil || packInfo.Size() < end {
			out.closePacks()
			return nil, fmt.Errorf("archive chunk pack is shorter than its references")
		}
	}
	return out, nil
}

func (a *dedupArchive) closePacks() error {
	var first error
	for number, pack := range a.packs {
		if err := pack.Close(); err != nil && first == nil {
			first = err
		}
		delete(a.packs, number)
	}
	return first
}

func (a *dedupArchive) chunk(ref archiveChunkRef) ([]byte, error) {
	a.clock++
	victim := 0
	for i := range a.cache {
		entry := &a.cache[i]
		if entry.data != nil && entry.pack == ref.pack && entry.at == ref.at {
			entry.used = a.clock
			return entry.data, nil
		}
		if entry.used < a.cache[victim].used {
			victim = i
		}
	}
	data, err := readArchiveChunk(a.packs[ref.pack], ref)
	if err != nil {
		return nil, err
	}
	a.cache[victim] = archiveDedupCached{pack: ref.pack, at: ref.at, data: data, used: a.clock}
	return data, nil
}

func (a *dedupArchive) readAt(data []byte, at int64) (int, error) {
	if a.closed {
		return 0, os.ErrClosed
	}
	if at < 0 {
		return 0, fmt.Errorf("negative deduplicated archive offset")
	}
	layout := a.layout
	n := 0
	for len(data) > 0 && at < layout.size {
		index := sort.Search(len(layout.segments), func(i int) bool { return layout.segments[i].end() > at })
		segment := layout.segments[index]
		relative := at - segment.at
		var piece []byte
		if relative < segment.literals {
			piece = layout.literals[segment.literal+relative : segment.literal+segment.literals]
		} else {
			field := &layout.fields[segment.field]
			position := segment.stream + relative - segment.literals
			limit := segment.length - (relative - segment.literals)
			chunk := sort.Search(len(field.ends), func(i int) bool { return field.ends[i] > position })
			content, err := a.chunk(field.chunks[chunk])
			if err != nil {
				return n, err
			}
			piece = content[position-(field.ends[chunk]-int64(field.chunks[chunk].raw)):]
			if int64(len(piece)) > limit {
				piece = piece[:limit]
			}
		}
		copied := copy(data, piece)
		n, at, data = n+copied, at+int64(copied), data[copied:]
	}
	if len(data) > 0 {
		return n, io.EOF
	}
	return n, nil
}

func (a *dedupArchive) ReadAt(data []byte, at int64) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.readAt(data, at)
}

func (a *dedupArchive) Read(data []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, err := a.readAt(data, a.position)
	a.position += int64(n)
	return n, err
}

func (a *dedupArchive) Stat() (os.FileInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, os.ErrClosed
	}
	return archiveLogicalInfo{a.info, a.layout.size}, nil
}

func (a *dedupArchive) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	a.cache = [archiveDedupCacheChunks]archiveDedupCached{}
	return a.closePacks()
}
