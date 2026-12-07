// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Decode the whole bounded request before starting account work. A decoder on
// LimitReader accepts a valid prefix even if another value or oversized tail
// follows it; those requests must never send mail or spend a login attempt.
func decodeProfileBody(w http.ResponseWriter, r *http.Request, value any, limit int64, allowEmpty bool) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}
	raw = bytes.Trim(raw, " \t\r\n")
	if len(raw) == 0 && allowEmpty {
		return nil
	}
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("profile request must be a JSON object")
	}
	return json.Unmarshal(raw, value)
}
