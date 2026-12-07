// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"errors"

	"golang.org/x/sys/windows"
)

// archiveDeletePending reports the symptom of a form that maintenance is
// removing. Windows keeps a file being deleted while another handle is open
// in the delete-pending state (on volumes without POSIX delete semantics,
// and on NTFS until the deleting handle closes); opening or statting it by
// name then fails with access denied (STATUS_DELETE_PENDING). Maintenance
// removes a form only after the next form is verified, so the caller moves on
// to it; with no later form the original error is reported.
func archiveDeletePending(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_DELETE_PENDING)
}
