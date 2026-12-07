// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// A secret file of the new generation is open outside and sealed inside:
// the public half of a key pair, its fingerprint
// and the kind are readable on any computer; only the private material is
// sealed with the data key. Another computer therefore still sees which key
// is locked.

const secretFileFormat = "multidex-secret-v2"

// SecretFileInfo is the open part of a secret file.
type SecretFileInfo struct {
	Kind        string `json:"kind"`
	PublicKey   string `json:"public_key,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

type secretFileDoc struct {
	Format string `json:"format"`
	SecretFileInfo
	Secret string `json:"secret"`
}

// WriteSecretFile seals plain with the data key and stores it with info.
func WriteSecretFile(path string, info SecretFileInfo, plain []byte, maxBytes int64) error {
	if strings.TrimSpace(info.Kind) == "" {
		return errors.New("secret file kind is required")
	}
	sealed, err := SealValue(plain)
	if err != nil {
		return err
	}
	return writeSecretFileValue(path, info, sealed, maxBytes)
}

func writeSecretFileValue(path string, info SecretFileInfo, sealed string, maxBytes int64) error {
	raw, err := json.MarshalIndent(secretFileDoc{Format: secretFileFormat, SecretFileInfo: info, Secret: sealed}, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWrite(path, append(raw, '\n'), maxBytes)
}

// ReadSecretFile returns the opened secret and the open part. A locked value
// still returns its info together with the error.
func ReadSecretFile(path, kind string, maxBytes int64) ([]byte, SecretFileInfo, error) {
	doc, err := readSecretFileDoc(path, kind, maxBytes)
	if err != nil {
		return nil, SecretFileInfo{}, err
	}
	plain, err := Open(doc.Secret)
	if err != nil {
		return nil, doc.SecretFileInfo, err
	}
	return plain, doc.SecretFileInfo, nil
}

// ReadSecretFileInfo returns the open part without opening the secret.
func ReadSecretFileInfo(path, kind string, maxBytes int64) (SecretFileInfo, error) {
	doc, err := readSecretFileDoc(path, kind, maxBytes)
	return doc.SecretFileInfo, err
}

func readSecretFileDoc(path, kind string, maxBytes int64) (secretFileDoc, error) {
	raw, err := ReadBounded(path, maxBytes)
	if err != nil {
		return secretFileDoc{}, err
	}
	var doc secretFileDoc
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return secretFileDoc{}, corruptf(err, "secret file is damaged")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return secretFileDoc{}, corrupt("secret file must contain one JSON object")
	}
	if doc.Format != secretFileFormat || doc.Secret == "" {
		return secretFileDoc{}, corrupt("secret file has an unknown format")
	}
	if doc.Kind != kind {
		return secretFileDoc{}, corrupt(fmt.Sprintf("secret file holds %q, not %q", doc.Kind, kind))
	}
	return doc, nil
}
