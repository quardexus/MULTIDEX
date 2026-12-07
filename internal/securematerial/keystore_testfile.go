// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// testFileKeyStore stands in for the OS key store in test runs (see
// TestKeyStoreEnv). Its file is shared by the processes of one test
// installation like a key store is shared by the processes of one OS user;
// another file is another computer. It is never used without the variable.

const (
	testKeyStoreFormat   = "multidex-test-key-store-v1"
	maxTestKeyStoreBytes = 64 << 10
)

type testKeyStoreDoc struct {
	Format string   `json:"format"`
	Keys   []string `json:"keys"`
}

type testFileKeyStore struct{ path string }

func (s *testFileKeyStore) describe() string { return "test key store " + s.path }

func (s *testFileKeyStore) load(context.Context) ([][]byte, error) {
	raw, err := ReadBounded(s.path, maxTestKeyStoreBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errDataKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	var doc testKeyStoreDoc
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the test key store is damaged: %v", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) || doc.Format != testKeyStoreFormat {
		return nil, errors.New("the test key store has an unknown format")
	}
	if len(doc.Keys) == 0 {
		return nil, errDataKeyNotFound
	}
	values := make([][]byte, 0, len(doc.Keys))
	for _, key := range doc.Keys {
		values = append(values, []byte(key))
	}
	return values, nil
}

func (s *testFileKeyStore) create(_ context.Context, value []byte) error {
	raw, err := json.MarshalIndent(testKeyStoreDoc{Format: testKeyStoreFormat, Keys: []string{string(value)}}, "", "  ")
	if err != nil {
		return err
	}
	if err := createFileIfAbsent(s.path, append(raw, '\n'), maxTestKeyStoreBytes); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("the test key store already exists")
		}
		return err
	}
	return nil
}
