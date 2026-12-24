// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qdex

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// CheckZipDirectory bounds what archive/zip will parse of a package. The reader
// of Go takes the counts of the end record as a hint only: it reads headers from
// the start of the directory until one is wrong. So the directory must lie
// exactly where the file says and end where the end records begin.
func CheckZipDirectory(file io.ReaderAt, size int64, maxEntries, maxBytes uint64) error {
	if size < 22 {
		return fmt.Errorf("ZIP end-of-directory record is missing")
	}
	tailSize := min(size, 22+65535)
	tail := make([]byte, tailSize)
	if _, err := file.ReadAt(tail, size-tailSize); err != nil && err != io.EOF {
		return fmt.Errorf("read ZIP directory footer: %w", err)
	}
	marker := []byte{'P', 'K', 0x05, 0x06}
	// A footer needs all 22 bytes. The same marker in the final comment
	// bytes is ordinary ZIP data and cannot start an end-of-directory record.
	index := bytes.LastIndex(tail[:len(tail)-22+len(marker)], marker)
	if index < 0 || len(tail)-index < 22 {
		return fmt.Errorf("ZIP end-of-directory record is missing")
	}
	eocd := tail[index:]
	if len(eocd) != 22+int(binary.LittleEndian.Uint16(eocd[20:22])) {
		return fmt.Errorf("ZIP end-of-directory comment length is invalid")
	}
	total := binary.LittleEndian.Uint16(eocd[10:12])
	directoryBytes, directoryOffset := binary.LittleEndian.Uint32(eocd[12:16]), binary.LittleEndian.Uint32(eocd[16:20])
	if binary.LittleEndian.Uint16(eocd[4:6]) != 0 || binary.LittleEndian.Uint16(eocd[6:8]) != 0 || binary.LittleEndian.Uint16(eocd[8:10]) != total {
		return fmt.Errorf("multi-disk ZIP packages are not supported")
	}
	end := uint64(size-tailSize) + uint64(index)
	count, dirBytes, dirOffset := uint64(total), uint64(directoryBytes), uint64(directoryOffset)
	var locator [20]byte
	located := false
	if end >= 20 {
		if _, err := file.ReadAt(locator[:], int64(end)-20); err != nil {
			return err
		}
		located = bytes.Equal(locator[:4], []byte{'P', 'K', 6, 7})
	}
	required := total == 0xffff || directoryBytes == 0xffffffff || directoryOffset == 0xffffffff
	// Go also looks for ZIP64 when the directory has exactly 0xffff bytes.
	if required || located && directoryBytes == 0xffff {
		if !located {
			return fmt.Errorf("ZIP64 locator missing")
		}
		if binary.LittleEndian.Uint32(locator[4:8]) != 0 || binary.LittleEndian.Uint32(locator[16:20]) != 1 {
			return fmt.Errorf("invalid ZIP64 locator")
		}
		offset := binary.LittleEndian.Uint64(locator[8:16])
		if offset > end-20 || end-20-offset != 56 {
			return fmt.Errorf("ZIP64 directory outside package")
		}
		var record [56]byte
		if _, err := file.ReadAt(record[:], int64(offset)); err != nil {
			return err
		}
		if !bytes.Equal(record[:4], []byte{'P', 'K', 6, 6}) || binary.LittleEndian.Uint64(record[4:12]) != 44 || binary.LittleEndian.Uint32(record[16:20]) != 0 || binary.LittleEndian.Uint32(record[20:24]) != 0 {
			return fmt.Errorf("unsupported ZIP64 directory")
		}
		count = binary.LittleEndian.Uint64(record[32:40])
		if binary.LittleEndian.Uint64(record[24:32]) != count {
			return fmt.Errorf("multi-disk ZIP64 unsupported")
		}
		dirBytes, dirOffset, end = binary.LittleEndian.Uint64(record[40:48]), binary.LittleEndian.Uint64(record[48:56]), offset
	}
	if count > maxEntries {
		return fmt.Errorf("archive entry count %d exceeds limit %d", count, maxEntries)
	}
	if dirBytes > maxBytes {
		return fmt.Errorf("ZIP central directory exceeds %d bytes", maxBytes)
	}
	if dirOffset > end || dirBytes > end-dirOffset {
		return fmt.Errorf("ZIP central directory points outside the package")
	}
	if dirBytes != end-dirOffset {
		return fmt.Errorf("ZIP central directory is not where the package says")
	}
	return nil
}
