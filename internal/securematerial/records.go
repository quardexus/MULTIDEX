// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Records that hold no secret (module uninstall markers, SDK receipts) were
// sealed in 0.7 for authenticity only. Sealing never protected them from the
// user's own processes and stopped them from moving with the installation, so
// they become plain JSON. Until the one-time
// migration they keep the sealed 0.7 form, which 0.7 reads after a rollback;
// both forms are always read.

// WriteRecord stores the JSON record plain once this installation's storage
// is migrated, and sealed in the 0.7 format before.
func WriteRecord(path string, plain []byte, maxBytes int64) error {
	if !Upgraded() {
		return WriteLegacy(path, plain, maxBytes)
	}
	if !json.Valid(plain) {
		return fmt.Errorf("record is not valid JSON")
	}
	return AtomicWrite(path, plain, maxBytes)
}

// ReadRecord returns the JSON of a record kept plain or in a sealed envelope.
func ReadRecord(path string, maxBytes int64) ([]byte, error) {
	raw, err := ReadBounded(path, maxBytes)
	if err != nil {
		return nil, err
	}
	if protected, ok := sealedEnvelope(raw); ok {
		return Open(protected)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, corrupt("record is neither plain JSON nor a sealed envelope")
	}
	return raw, nil
}

// IsSealedRecord reports whether the file content is a sealed envelope.
func IsSealedRecord(raw []byte) bool {
	_, ok := sealedEnvelope(raw)
	return ok
}

// sealedEnvelope recognises exactly {"version":1,"protected":"<scheme>:..."}
// with a known scheme; no plain record has that shape.
func sealedEnvelope(raw []byte) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 2 {
		return "", false
	}
	if _, ok := fields["version"]; !ok {
		return "", false
	}
	if _, ok := fields["protected"]; !ok {
		return "", false
	}
	protected, err := decodeEnvelope(raw)
	if err != nil {
		return "", false
	}
	for _, scheme := range []string{keystorePrefix, dpapiPrefix, userFilePrefix} {
		if len(protected) > len(scheme) && protected[:len(scheme)] == scheme {
			return protected, true
		}
	}
	return "", false
}
