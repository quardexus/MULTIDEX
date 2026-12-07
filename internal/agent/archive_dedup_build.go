// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"unicode/utf8"
)

// The gear table and masks decide chunk boundaries. They must stay fixed:
// changing them never affects correctness, only whether new chunks match the
// chunks that earlier passes already stored.
var archiveGear = func() (table [256]uint64) {
	state := uint64(0x4d44585f43444331) // SplitMix64 from a fixed seed
	for i := range table {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		table[i] = z ^ z>>31
	}
	return table
}()

// FastCDC normalized chunking: a stricter mask before the average size and a
// looser one after it keep chunk sizes close to the average. The top bits of
// the gear hash depend only on the last 64 bytes, so boundaries resynchronize
// shortly after an insertion or deletion.
const archiveChunkMaskStrict = uint64(0xffff000000000000) // top 16 bits
const archiveChunkMaskLoose = uint64(0xfff0000000000000)  // top 12 bits

// The first chunk of every stream is cut smaller. Archive inputs start with
// per-turn identifiers and wire bodies with a per-call token budget (byte
// 158 in recorded calls), so a small first chunk confines that change to a
// few KiB; the boundary after it is content-defined in the unchanged bytes.
const (
	archiveFirstChunkMinBytes   = 512
	archiveFirstChunkAvgBytes   = 2 << 10
	archiveFirstChunkMaxBytes   = 16 << 10
	archiveFirstChunkMaskStrict = uint64(0xfff8000000000000) // top 13 bits
	archiveFirstChunkMaskLoose  = uint64(0xff80000000000000) // top 9 bits
)

type archiveChunker struct {
	buf     []byte
	hash    uint64
	started bool // the first chunk of the stream was emitted
}

func (c *archiveChunker) feed(data []byte, emit func([]byte) error) error {
	if c.buf == nil {
		c.buf = make([]byte, 0, archiveChunkMaxBytes)
	}
	for len(data) > 0 {
		least, average, most := archiveChunkMinBytes, archiveChunkAvgBytes, archiveChunkMaxBytes
		strict, loose := archiveChunkMaskStrict, archiveChunkMaskLoose
		if !c.started {
			least, average, most = archiveFirstChunkMinBytes, archiveFirstChunkAvgBytes, archiveFirstChunkMaxBytes
			strict, loose = archiveFirstChunkMaskStrict, archiveFirstChunkMaskLoose
		}
		if len(c.buf) < least {
			take := min(least-len(c.buf), len(data))
			c.buf, data = append(c.buf, data[:take]...), data[take:]
			continue
		}
		hash, size, cut := c.hash, len(c.buf), -1
		for i, b := range data {
			hash = hash<<1 + archiveGear[b]
			size++
			mask := loose
			if size < average {
				mask = strict
			}
			if hash&mask == 0 || size >= most {
				cut = i + 1
				break
			}
		}
		if cut < 0 {
			c.hash, c.buf = hash, append(c.buf, data...)
			return nil
		}
		c.buf, data = append(c.buf, data[:cut]...), data[cut:]
		if err := emit(c.buf); err != nil {
			return err
		}
		c.buf, c.hash, c.started = c.buf[:0], 0, true
	}
	return nil
}

func (c *archiveChunker) flush(emit func([]byte) error) error {
	if len(c.buf) == 0 {
		return nil
	}
	err := emit(c.buf)
	c.buf, c.hash, c.started = c.buf[:0], 0, true
	return err
}

type archiveIndexedChunk struct {
	ref      archiveChunkRef
	verified bool
}

const archiveIndexMaxChunks = 1 << 20

// archivePackStore is the maintenance goroutine's view of one chat's packs.
// The index is rebuilt from the self-describing pack records whenever a pass
// needs it, so no separate index file can disagree with the packs. Records
// are only ever appended; a pack with a torn or damaged tail is never
// appended to again, and its unreferenced bytes are harmless.
type archivePackStore struct {
	root     *os.Root
	limit    int64
	index    map[[32]byte]*archiveIndexedChunk
	readers  map[uint32]*os.File
	writer   *os.File
	pack     uint32
	size     int64
	synced   int64
	next     uint32
	unsynced bool
	created  bool
	appended int64
	zip      *gzip.Writer
	record   bytes.Buffer
}

func scanArchivePack(file *os.File, number uint32, index map[[32]byte]*archiveIndexedChunk) (int64, bool) {
	info, err := file.Stat()
	if err != nil {
		return 0, false
	}
	size := info.Size()
	header := make([]byte, archivePackHeaderBytes)
	if size < archivePackHeaderBytes {
		return 0, false
	}
	if _, err := file.ReadAt(header, 0); err != nil || !bytes.Equal(header[:8], archivePackMagic[:]) ||
		binary.LittleEndian.Uint32(header[8:12]) != archivePackVersion || binary.LittleEndian.Uint32(header[12:]) != 0 {
		return 0, false
	}
	at := int64(archivePackHeaderBytes)
	record := make([]byte, archivePackRecordBytes)
	for at < size {
		if size-at < archivePackRecordBytes {
			return at, false
		}
		if _, err := file.ReadAt(record, at); err != nil {
			return at, false
		}
		raw, stored, sum, ok := parseArchiveChunkHeader(record)
		if !ok || at+archivePackRecordBytes+int64(stored) > size {
			return at, false
		}
		if _, seen := index[sum]; !seen && len(index) < archiveIndexMaxChunks {
			index[sum] = &archiveIndexedChunk{ref: archiveChunkRef{pack: number, at: at, stored: stored, raw: raw, sum: sum}}
		}
		at += archivePackRecordBytes + int64(stored)
	}
	return at, true
}

func openArchivePackStore(ctx context.Context, root *os.Root, packs []uint32, limit int64) (*archivePackStore, error) {
	if limit <= archivePackHeaderBytes+archivePackRecordBytes+archiveChunkStoredBytes || limit > archivePackMaxBytes {
		limit = archivePackMaxBytes
	}
	s := &archivePackStore{root: root, limit: limit, index: map[[32]byte]*archiveIndexedChunk{}, readers: map[uint32]*os.File{}, next: 1}
	packs = append([]uint32(nil), packs...)
	sort.Slice(packs, func(i, j int) bool { return packs[i] < packs[j] })
	var appendTo uint32
	var appendAt int64
	for i, number := range packs {
		if err := ctx.Err(); err != nil {
			s.close()
			return nil, err
		}
		s.next = max(s.next, number+1)
		file, err := openArchiveRegular(root, archivePackName(number))
		if err != nil {
			continue // Its chunks are not reused; containers that need it fail closed.
		}
		s.readers[number] = file
		end, clean := scanArchivePack(file, number, s.index)
		if i == len(packs)-1 && clean && end+archivePackRecordBytes+archiveChunkStoredBytes <= limit {
			appendTo, appendAt = number, end
		}
	}
	if appendTo != 0 {
		writer, err := root.OpenFile(archivePackName(appendTo), os.O_WRONLY, 0)
		if err == nil {
			info, statErr := writer.Stat()
			readerInfo, readerErr := s.readers[appendTo].Stat()
			if statErr == nil && readerErr == nil && os.SameFile(info, readerInfo) && info.Size() == appendAt {
				s.writer, s.pack, s.size, s.synced = writer, appendTo, appendAt, appendAt
			} else {
				writer.Close()
			}
		}
	}
	return s, nil
}

// abandonWriter stops appending to the current pack after a failed write or
// sync. Records that cannot be made durable are dropped from the index, so no
// later container of this pass references them.
func (s *archivePackStore) abandonWriter() {
	if s.writer == nil {
		return
	}
	if s.unsynced && s.writer.Sync() == nil {
		s.synced, s.unsynced = s.size, false
	}
	if s.unsynced {
		for sum, entry := range s.index {
			if entry.ref.pack == s.pack && entry.ref.end() > s.synced {
				delete(s.index, sum)
			}
		}
	}
	s.writer.Close()
	s.writer, s.unsynced = nil, false
}

func (s *archivePackStore) rotate() error {
	if s.writer != nil {
		if err := s.sync(); err != nil {
			return err
		}
		s.writer.Close()
		s.writer = nil
	}
	if s.next > archivePackMaxNumber {
		return fmt.Errorf("archive chunk pack numbers are exhausted")
	}
	number := s.next
	s.next++
	name := archivePackName(number)
	file, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	header := make([]byte, archivePackHeaderBytes)
	copy(header, archivePackMagic[:])
	binary.LittleEndian.PutUint32(header[8:12], archivePackVersion)
	if n, err := file.WriteAt(header, 0); err != nil || n != len(header) {
		file.Close()
		return errors.Join(fmt.Errorf("write archive chunk pack header"), err)
	}
	reader, err := openArchiveRegular(s.root, name)
	if err != nil {
		file.Close()
		return err
	}
	s.readers[number] = reader
	s.writer, s.pack, s.size, s.synced = file, number, archivePackHeaderBytes, 0
	s.unsynced, s.created = true, true
	s.appended += archivePackHeaderBytes
	return nil
}

// put returns a reference to chunk, appending it only when no verified copy
// is already stored in this chat. A stored copy is checked once per pass
// before its first reuse, so a damaged record is never referenced again.
func (s *archivePackStore) put(chunk []byte) (archiveChunkRef, error) {
	sum := sha256.Sum256(chunk)
	if entry := s.index[sum]; entry != nil && entry.ref.raw == uint32(len(chunk)) {
		if entry.verified {
			return entry.ref, nil
		}
		if reader := s.readers[entry.ref.pack]; reader != nil {
			if _, err := readArchiveChunk(reader, entry.ref); err == nil {
				entry.verified = true
				return entry.ref, nil
			}
		}
	}
	s.record.Reset()
	s.record.Write(make([]byte, archivePackRecordBytes))
	if s.zip == nil {
		s.zip, _ = gzip.NewWriterLevel(&s.record, gzip.DefaultCompression)
	} else {
		s.zip.Reset(&s.record)
	}
	if _, err := s.zip.Write(chunk); err != nil {
		return archiveChunkRef{}, err
	}
	if err := s.zip.Close(); err != nil {
		return archiveChunkRef{}, err
	}
	record := s.record.Bytes()
	stored := len(record) - archivePackRecordBytes
	if stored > archiveChunkStoredBytes {
		return archiveChunkRef{}, fmt.Errorf("archive chunk does not fit its record bound")
	}
	copy(record, archiveChunkHeader(uint32(len(chunk)), uint32(stored), sum))
	if s.writer == nil || s.size+int64(len(record)) > s.limit {
		if err := s.rotate(); err != nil {
			return archiveChunkRef{}, err
		}
	}
	n, err := s.writer.WriteAt(record, s.size)
	if err == nil && n != len(record) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.abandonWriter() // Never append after a possibly torn record.
		return archiveChunkRef{}, err
	}
	ref := archiveChunkRef{pack: s.pack, at: s.size, stored: uint32(stored), raw: uint32(len(chunk)), sum: sum}
	s.size += int64(len(record))
	s.appended += int64(len(record))
	s.unsynced = true
	if len(s.index) < archiveIndexMaxChunks || s.index[sum] != nil {
		s.index[sum] = &archiveIndexedChunk{ref: ref, verified: true}
	}
	return ref, nil
}

// sync makes every appended record and newly created pack durable before a
// container that references them is written.
func (s *archivePackStore) sync() error {
	if s.unsynced && s.writer != nil {
		if err := s.writer.Sync(); err != nil {
			s.abandonWriter()
			return err
		}
		s.synced, s.unsynced = s.size, false
	}
	if s.created {
		if err := syncArchiveDirectory(s.root); err != nil {
			return err
		}
		s.created = false
	}
	return nil
}

// close ends the pass. Unsynced records at this point are referenced by no
// container and stay as harmless orphan bytes.
func (s *archivePackStore) close() {
	if s.writer != nil {
		s.writer.Close()
		s.writer = nil
	}
	for number, reader := range s.readers {
		reader.Close()
		delete(s.readers, number)
	}
}

var errArchiveNotDecomposable = errors.New("archive record does not decompose into envelope and escaped text")
var errArchiveDedupBound = errors.New("archive exceeds the deduplicated container bounds")

// archiveUnconvertible is a definitive judgement about a call's current bytes:
// examining the same unchanged file again cannot produce a different result.
type archiveUnconvertible struct{ reason string }

func (e archiveUnconvertible) Error() string { return "call archive kept as is: " + e.reason }

type archiveDedupFieldBuild struct {
	name    string
	size    int64
	chunks  []archiveChunkRef
	chunker archiveChunker
	emit    func([]byte) error
}

// archiveDedupBuilder turns one call's validated records into a container
// body. Only per-field chunk buffers and the envelope bytes are kept in
// memory, and both are bounded.
type archiveDedupBuilder struct {
	store    *archivePackStore
	fields   []*archiveDedupFieldBuild
	byName   map[string]int
	segments []byte
	count    uint64
	literals bytes.Buffer
	pending  int64
	logical  int64
	refs     int
}

func newArchiveDedupBuilder(store *archivePackStore) *archiveDedupBuilder {
	return &archiveDedupBuilder{store: store, byName: map[string]int{}}
}

func (b *archiveDedupBuilder) bounded() error {
	if b.literals.Len()+len(b.segments)+b.refs*(32+4*binary.MaxVarintLen32)+len(b.fields)*128 > archiveDedupBodyBytes || b.logical > archiveDedupMaxLogical {
		return errArchiveDedupBound
	}
	return nil
}

func (b *archiveDedupBuilder) literal(data []byte) error {
	b.literals.Write(data)
	b.pending += int64(len(data))
	b.logical += int64(len(data))
	return b.bounded()
}

func (b *archiveDedupBuilder) text(name string, escaped []byte) error {
	index, ok := b.byName[name]
	if !ok {
		if len(b.fields) >= archiveDedupMaxFields {
			return errArchiveDedupBound
		}
		field := &archiveDedupFieldBuild{name: name}
		field.emit = func(chunk []byte) error {
			ref, err := b.store.put(chunk)
			if err == nil {
				field.chunks = append(field.chunks, ref)
				b.refs++
			}
			return err
		}
		index = len(b.fields)
		b.fields = append(b.fields, field)
		b.byName[name] = index
	}
	field := b.fields[index]
	b.segments = binary.AppendUvarint(b.segments, uint64(b.pending))
	b.segments = binary.AppendUvarint(b.segments, uint64(index))
	b.segments = binary.AppendUvarint(b.segments, uint64(len(escaped)))
	b.count++
	b.pending = 0
	b.logical += int64(len(escaped))
	field.size += int64(len(escaped))
	if err := field.chunker.feed(escaped, field.emit); err != nil {
		return err
	}
	return b.bounded()
}

// decompose splits one validated record line. A text line must be exactly
// what json.Marshal produced for its record: then the line is the canonical
// envelope, the encoder's escaping of record.Text, and `"}` plus newline.
func (b *archiveDedupBuilder) decompose(line []byte, record archiveRecord) error {
	if record.Kind != "text" || record.Text == "" {
		return b.literal(line)
	}
	if record.Schema != "" || record.SessionID != "" || record.CallID != "" || len(line) < 4 || line[len(line)-1] != '\n' {
		return errArchiveNotDecomposable
	}
	canonical, err := json.Marshal(record)
	if err != nil || len(canonical) != len(line)-1 || !bytes.Equal(canonical, line[:len(line)-1]) {
		return errArchiveNotDecomposable
	}
	head, err := json.Marshal(archiveRecord{Seq: record.Seq, Kind: record.Kind, Field: record.Field, Offset: record.Offset})
	if err != nil {
		return errArchiveNotDecomposable
	}
	const opening, closing = `,"text":"`, "\"}\n"
	prefix := len(head) - 1 + len(opening)
	if prefix+len(closing) >= len(line) || !bytes.Equal(line[:len(head)-1], head[:len(head)-1]) ||
		string(line[len(head)-1:prefix]) != opening || string(line[len(line)-len(closing):]) != closing {
		return errArchiveNotDecomposable
	}
	if err := b.literal(line[:prefix]); err != nil {
		return err
	}
	if err := b.text(record.Field, line[prefix:len(line)-len(closing)]); err != nil {
		return err
	}
	return b.literal(line[len(line)-len(closing):])
}

// finish stores the last chunk of every field and returns the container body.
func (b *archiveDedupBuilder) finish() ([]byte, error) {
	for _, field := range b.fields {
		if err := field.chunker.flush(field.emit); err != nil {
			return nil, err
		}
	}
	if err := b.bounded(); err != nil {
		return nil, err
	}
	body := make([]byte, 0, b.literals.Len()+len(b.segments)+b.refs*48+len(b.fields)*128+32)
	body = binary.AppendUvarint(body, uint64(len(b.fields)))
	for _, field := range b.fields {
		body = binary.AppendUvarint(body, uint64(len(field.name)))
		body = append(body, field.name...)
		body = binary.AppendUvarint(body, uint64(field.size))
		body = binary.AppendUvarint(body, uint64(len(field.chunks)))
		for _, ref := range field.chunks {
			body = binary.AppendUvarint(body, uint64(ref.pack))
			body = binary.AppendUvarint(body, uint64(ref.at))
			body = binary.AppendUvarint(body, uint64(ref.stored))
			body = binary.AppendUvarint(body, uint64(ref.raw))
			body = append(body, ref.sum[:]...)
		}
	}
	body = binary.AppendUvarint(body, b.count)
	body = append(body, b.segments...)
	body = binary.AppendUvarint(body, uint64(b.pending))
	body = append(body, b.literals.Bytes()...)
	return body, nil
}

// encodeArchiveDedupContainer returns the complete container file bytes.
func encodeArchiveDedupContainer(body []byte, size int64, digest [32]byte) ([]byte, error) {
	var compressed bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&compressed, gzip.DefaultCompression)
	if _, err := writer.Write(body); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	out := make([]byte, archiveDedupHeaderBytes, archiveDedupHeaderBytes+compressed.Len()+archiveDedupFooterBytes)
	copy(out, archiveDedupMagic[:])
	binary.LittleEndian.PutUint32(out[8:12], archiveDedupVersion)
	out = append(out, compressed.Bytes()...)
	footer := make([]byte, archiveDedupFooterBytes)
	copy(footer, archiveDedupFooterMagic[:])
	binary.LittleEndian.PutUint64(footer[8:16], uint64(compressed.Len()))
	binary.LittleEndian.PutUint64(footer[16:24], uint64(len(body)))
	binary.LittleEndian.PutUint64(footer[24:32], uint64(size))
	copy(footer[32:64], digest[:])
	bodyDigest := sha256.Sum256(body)
	copy(footer[64:], bodyDigest[:])
	return append(out, footer...), nil
}

var errArchiveLineBound = errors.New("archive record exceeds bound")

func archiveRawLine(reader *bufio.Reader, raw []byte) ([]byte, error) {
	for {
		part, err := reader.ReadSlice('\n')
		raw = append(raw, part...)
		if len(raw) > archiveRecordBytes {
			return raw, errArchiveLineBound
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return raw, err
	}
}

// scanArchiveForDedup validates a call exactly as recovery does, feeds every
// record to the builder and returns the SHA-256 of all bytes it read.
func scanArchiveForDedup(ctx context.Context, session, call string, source io.Reader, size int64, b *archiveDedupBuilder) ([32]byte, error) {
	var digest [32]byte
	p := ArchivePrefix{SessionID: session, CallID: call, Fields: map[string]int64{}, Source: "recovered"}
	hash := sha256.New()
	reader := bufio.NewReaderSize(attachmentReader{ctx: ctx, reader: source}, archiveRecordBytes)
	line := make([]byte, 0, archiveChunkBytes+256)
	for {
		raw, err := archiveRawLine(reader, line[:0])
		if err == io.EOF && len(raw) == 0 {
			break
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return digest, ctxErr
			}
			if err == io.EOF || err == errArchiveLineBound {
				return digest, archiveUnconvertible{"unknown tail"}
			}
			return digest, err
		}
		line = raw
		_, _ = hash.Write(raw)
		var record archiveRecord
		if !utf8.Valid(raw) || json.Unmarshal(raw, &record) != nil {
			return digest, archiveUnconvertible{"invalid record"}
		}
		if err := archiveAdvance(&p, record, int64(len(raw))); err != nil {
			return digest, archiveUnconvertible{err.Error()}
		}
		if err := b.decompose(raw, record); err != nil {
			return digest, err
		}
	}
	if !p.Sealed || p.UnknownTail || p.Bytes != size {
		return digest, archiveUnconvertible{"not sealed"}
	}
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}
