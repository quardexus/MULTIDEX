// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// DataKeyFileName is the explicit key file of a system without any key store:
// multistor/security/data-key.json, owner-only.
const DataKeyFileName = "data-key.json"

const (
	dataKeyFileFormat   = "multidex-data-key-file-v1"
	maxDataKeyFileBytes = 4 << 10
)

type dataKeyFileDoc struct {
	Format    string `json:"format"`
	Key       string `json:"key"`
	CreatedAt string `json:"created_at,omitempty"`
	Note      string `json:"note,omitempty"`
}

// fileKeyStore is the explicit key file. It holds exactly one key, is
// created only when absent and is never rewritten: a damaged file stays as it
// is and the secrets it sealed stay locked.
type fileKeyStore struct{ path string }

func (f *fileKeyStore) exists() bool {
	info, err := os.Lstat(f.path)
	return err == nil && info.Mode().IsRegular()
}

// load returns the stored key, errDataKeyNotFound when the file does not
// exist and create is false, or creates the file when create is true.
func (f *fileKeyStore) load(create bool, random io.Reader) (values [][]byte, created bool, err error) {
	raw, err := ReadBounded(f.path, maxDataKeyFileBytes)
	if err == nil {
		value, err := decodeDataKeyFile(raw)
		if err != nil {
			return nil, false, err
		}
		return [][]byte{value}, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("read %s: %v", filepath.Base(f.path), err)
	}
	if !create {
		return nil, false, errDataKeyNotFound
	}
	key := make([]byte, dataKeyBytes)
	if _, err := io.ReadFull(random, key); err != nil {
		return nil, false, fmt.Errorf("generate a data key: %v", err)
	}
	doc, err := json.MarshalIndent(dataKeyFileDoc{
		Format:    dataKeyFileFormat,
		Key:       string(encodeStoredKey(key)),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Note:      "Multidex data key of an installation on a system without a key store. Deleting this file makes the saved secrets unreadable.",
	}, "", "  ")
	if err != nil {
		return nil, false, err
	}
	if err := createFileIfAbsent(f.path, append(doc, '\n'), maxDataKeyFileBytes); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, false, fmt.Errorf("create %s: %v", filepath.Base(f.path), err)
		}
		// Another process created it first: continue with its key.
	} else {
		created = true
	}
	raw, err = ReadBounded(f.path, maxDataKeyFileBytes)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %v", filepath.Base(f.path), err)
	}
	value, err := decodeDataKeyFile(raw)
	if err != nil {
		return nil, false, err
	}
	return [][]byte{value}, created, nil
}

func decodeDataKeyFile(raw []byte) ([]byte, error) {
	var doc dataKeyFileDoc
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, corruptf(err, "the key file is damaged")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, corrupt("the key file must contain one JSON object")
	}
	if doc.Format != dataKeyFileFormat {
		return nil, corrupt("the key file has an unknown format")
	}
	if _, ok := decodeStoredKey([]byte(doc.Key)); !ok {
		return nil, corrupt("the key file holds no valid key")
	}
	return []byte(doc.Key), nil
}

// createFileIfAbsent writes data to path only when path does not exist yet,
// durably and owner-only; it reports os.ErrExist otherwise.
func createFileIfAbsent(path string, data []byte, maxBytes int64) error {
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".multidex-key-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameIfAbsent(tmpPath, path); err != nil {
		return err
	}
	return syncParentDirectory(dir)
}

// MoveAside renames path to path.unavailable-<UTC time> (never over an
// existing file) and returns the new name. Material that cannot be opened
// here is kept this way when Multidex has to create a replacement.
func MoveAside(path string) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for attempt := 0; attempt < 100; attempt++ {
		target := path + ".unavailable-" + stamp
		if attempt > 0 {
			target = fmt.Sprintf("%s-%d", target, attempt)
		}
		if err := renameIfAbsent(path, target); err == nil {
			return target, syncParentDirectory(filepath.Dir(path))
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("no free name to keep the unavailable file aside")
}
