// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
)

// Independent blocks preserve bounded random access to the original JSONL byte
// offsets. The index and footer live in the same atomically published file.
const archiveCompressedSuffix = ".mdxz"
const archiveBlockBytes = 256 << 10
const archiveMaxBlocks = 65536
const archiveIndexEntryBytes = 48
const archiveContainerHeaderBytes = 16
const archiveContainerFooterBytes = 96

var archiveContainerMagic = [8]byte{'M', 'D', 'X', 'A', 'R', 'C', 'Z', '1'}
var archiveContainerFooter = [8]byte{'M', 'D', 'X', 'A', 'R', 'C', 'I', '1'}

type archiveBlock struct {
	at      int64
	stored  uint32
	logical uint32
	digest  [32]byte
}

type archiveSource interface {
	io.Reader
	io.ReaderAt
	io.Closer
	Stat() (os.FileInfo, error)
}

type archiveLogicalInfo struct {
	os.FileInfo
	size int64
}

func (i archiveLogicalInfo) Size() int64 { return i.size }

type compressedArchive struct {
	mu       sync.Mutex
	file     *os.File
	info     os.FileInfo
	size     int64
	digest   [32]byte
	blocks   []archiveBlock
	position int64
	cacheAt  int
	cache    []byte
	closed   bool
}

func openCompressedArchive(file *os.File) (*compressedArchive, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < archiveContainerHeaderBytes+archiveContainerFooterBytes {
		return nil, fmt.Errorf("invalid compressed archive file")
	}
	header := make([]byte, archiveContainerHeaderBytes)
	foot := make([]byte, archiveContainerFooterBytes)
	if _, err := file.ReadAt(header, 0); err != nil {
		return nil, err
	}
	if _, err := file.ReadAt(foot, info.Size()-int64(len(foot))); err != nil {
		return nil, err
	}
	if !bytes.Equal(header[:8], archiveContainerMagic[:]) || binary.LittleEndian.Uint32(header[8:12]) != archiveBlockBytes ||
		binary.LittleEndian.Uint32(header[12:]) != 0 || !bytes.Equal(foot[:8], archiveContainerFooter[:]) {
		return nil, fmt.Errorf("unsupported compressed archive format")
	}
	indexAt := binary.LittleEndian.Uint64(foot[8:16])
	count := binary.LittleEndian.Uint32(foot[16:20])
	logical := binary.LittleEndian.Uint64(foot[24:32])
	if count == 0 || count > archiveMaxBlocks || binary.LittleEndian.Uint32(foot[20:24]) != archiveBlockBytes ||
		logical <= uint64(count-1)*archiveBlockBytes || logical > uint64(count)*archiveBlockBytes ||
		indexAt < archiveContainerHeaderBytes || indexAt > uint64(info.Size()) ||
		indexAt+uint64(count)*archiveIndexEntryBytes+archiveContainerFooterBytes != uint64(info.Size()) {
		return nil, fmt.Errorf("invalid compressed archive index bounds")
	}
	index := make([]byte, int(count)*archiveIndexEntryBytes)
	if _, err := file.ReadAt(index, int64(indexAt)); err != nil {
		return nil, err
	}
	indexDigest := sha256.Sum256(index)
	if !bytes.Equal(indexDigest[:], foot[64:96]) {
		return nil, fmt.Errorf("compressed archive index checksum differs")
	}
	out := &compressedArchive{file: file, info: info, size: int64(logical), cacheAt: -1, blocks: make([]archiveBlock, count)}
	copy(out.digest[:], foot[32:64])
	next := uint64(archiveContainerHeaderBytes)
	for i := range out.blocks {
		entry := index[i*archiveIndexEntryBytes : (i+1)*archiveIndexEntryBytes]
		at, stored, size := binary.LittleEndian.Uint64(entry[:8]), binary.LittleEndian.Uint32(entry[8:12]), binary.LittleEndian.Uint32(entry[12:16])
		want := uint32(archiveBlockBytes)
		if i == len(out.blocks)-1 {
			want = uint32(logical - uint64(i)*archiveBlockBytes)
		}
		if at != next || stored == 0 || stored > archiveBlockBytes+(64<<10) || size != want || at+uint64(stored) > indexAt {
			return nil, fmt.Errorf("invalid compressed archive block bounds")
		}
		out.blocks[i] = archiveBlock{at: int64(at), stored: stored, logical: size}
		copy(out.blocks[i].digest[:], entry[16:48])
		next += uint64(stored)
	}
	if next != indexAt {
		return nil, fmt.Errorf("compressed archive blocks do not meet index")
	}
	return out, nil
}

func (a *compressedArchive) block(index int) ([]byte, error) {
	if a.cacheAt == index {
		return a.cache, nil
	}
	entry := a.blocks[index]
	raw := make([]byte, entry.stored)
	if _, err := a.file.ReadAt(raw, entry.at); err != nil {
		return nil, err
	}
	source := bytes.NewReader(raw)
	reader, err := gzip.NewReader(source)
	if err != nil {
		return nil, err
	}
	reader.Multistream(false)
	data, err := io.ReadAll(io.LimitReader(reader, int64(entry.logical)+1))
	closeErr := reader.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil || len(data) != int(entry.logical) || source.Len() != 0 || sha256.Sum256(data) != entry.digest {
		return nil, fmt.Errorf("compressed archive block checksum or size differs")
	}
	a.cacheAt, a.cache = index, data
	return data, nil
}

func (a *compressedArchive) readAt(data []byte, at int64) (int, error) {
	if a.closed {
		return 0, os.ErrClosed
	}
	if at < 0 {
		return 0, fmt.Errorf("negative compressed archive offset")
	}
	if len(data) == 0 {
		return 0, nil
	}
	n := 0
	for len(data) > 0 && at < a.size {
		index := int(at / archiveBlockBytes)
		block, err := a.block(index)
		if err != nil {
			return n, err
		}
		copied := copy(data, block[at%archiveBlockBytes:])
		n, at, data = n+copied, at+int64(copied), data[copied:]
	}
	if len(data) > 0 {
		return n, io.EOF
	}
	return n, nil
}

func (a *compressedArchive) ReadAt(data []byte, at int64) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.readAt(data, at)
}
func (a *compressedArchive) Read(data []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, err := a.readAt(data, a.position)
	a.position += int64(n)
	return n, err
}
func (a *compressedArchive) Stat() (os.FileInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, os.ErrClosed
	}
	return archiveLogicalInfo{a.info, a.size}, nil
}
func (a *compressedArchive) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed, a.cache = true, nil
	return a.file.Close()
}

func writeCompressedArchive(ctx context.Context, target io.Writer, source io.Reader, size int64) ([32]byte, error) {
	var digest [32]byte
	if size <= 0 || size > int64(archiveMaxBlocks)*archiveBlockBytes {
		return digest, fmt.Errorf("archive exceeds compressed index bounds")
	}
	header := make([]byte, archiveContainerHeaderBytes)
	copy(header, archiveContainerMagic[:])
	binary.LittleEndian.PutUint32(header[8:12], archiveBlockBytes)
	if n, err := target.Write(header); err != nil {
		return digest, err
	} else if n != len(header) {
		return digest, io.ErrShortWrite
	}
	count := (size + archiveBlockBytes - 1) / archiveBlockBytes
	index := make([]byte, int(count)*archiveIndexEntryBytes)
	buffer := make([]byte, archiveBlockBytes)
	hash := sha256.New()
	position, remaining := int64(len(header)), size
	for i := int64(0); i < count; i++ {
		if err := ctx.Err(); err != nil {
			return digest, err
		}
		block := buffer[:min(int64(len(buffer)), remaining)]
		if _, err := io.ReadFull(source, block); err != nil {
			return digest, err
		}
		_, _ = hash.Write(block)
		var compressed bytes.Buffer
		writer, _ := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
		if _, err := writer.Write(block); err != nil {
			return digest, err
		}
		if err := writer.Close(); err != nil {
			return digest, err
		}
		entry := index[i*archiveIndexEntryBytes : (i+1)*archiveIndexEntryBytes]
		binary.LittleEndian.PutUint64(entry[:8], uint64(position))
		binary.LittleEndian.PutUint32(entry[8:12], uint32(compressed.Len()))
		binary.LittleEndian.PutUint32(entry[12:16], uint32(len(block)))
		blockDigest := sha256.Sum256(block)
		copy(entry[16:], blockDigest[:])
		n, err := target.Write(compressed.Bytes())
		if err != nil {
			return digest, err
		}
		if n != compressed.Len() {
			return digest, io.ErrShortWrite
		}
		position, remaining = position+int64(n), remaining-int64(len(block))
	}
	copy(digest[:], hash.Sum(nil))
	footer := make([]byte, archiveContainerFooterBytes)
	copy(footer, archiveContainerFooter[:])
	binary.LittleEndian.PutUint64(footer[8:16], uint64(position))
	binary.LittleEndian.PutUint32(footer[16:20], uint32(count))
	binary.LittleEndian.PutUint32(footer[20:24], archiveBlockBytes)
	binary.LittleEndian.PutUint64(footer[24:32], uint64(size))
	copy(footer[32:64], digest[:])
	indexDigest := sha256.Sum256(index)
	copy(footer[64:], indexDigest[:])
	for _, data := range [][]byte{index, footer} {
		n, err := target.Write(data)
		if err != nil {
			return digest, err
		}
		if n != len(data) {
			return digest, io.ErrShortWrite
		}
	}
	return digest, nil
}
