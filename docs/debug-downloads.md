# Native download diagnostics

The optional Multidex diagnostic listener exposes read-only receipts for
downloads observed by the desktop WebView2 host. Capture is off when the debug
port is off. This is an operator/debug surface, not an installed application
API, a directory listing, or a general file reader. Existing managed-instance
target headers and listener binding rules apply unchanged.

`GET /api/v1/debug/downloads` returns `capture_enabled`, `native_supported`,
`native_status_observed`, `native_install_hresult`, a monotonic `sequence`,
`dropped`, and at most 16 `records`. Records contain metadata only. Headless
hosts have no native observer; an older WebView2 runtime may report unsupported.

`GET /api/v1/debug/downloads?id=<receipt-id>` returns one retained receipt, including
`bytes_base64` and the complete `sha256` only when `capture_status` is
`captured`. Even a captured empty file has an explicit empty base64 string.
Unknown, evicted and reset IDs return HTTP 404. IDs are opaque; they are never
interpreted as filesystem paths. No caller-supplied path is read.

Receipt metadata includes `id`, `sequence`, `native_window_id`, timestamps,
`state`, `interrupt_reason`, `received_bytes`, basename, attribution and capture
status. A known installed-module Blob origin also supplies `module` and
`origin`. The native window ID is scoped to its process/window lifetime; it is
not the browser shell's SSE `window_id` or proof of a particular UI action.
Download URIs, query strings, fragments and absolute file paths are not returned.

The native observer reads the operation's final path only after its state is
`completed`. Capture opens that actual file, checks regular-file identity,
size and modification time before/after the bounded read, and hashes the
complete bytes. `reading` is pending, not a byte receipt. Files larger than
64 KiB report `too_large` with metadata and no partial payload/hash. Missing or
unreadable files report `read_failed`; a size/identity change or disagreement
with native received bytes reports `changed_or_incomplete`. `capture_busy`
reports an exhausted bound without changing the download.

The list never includes file bodies: 16 payloads would exceed the main MCP
result limit. Request one ID at a time through the debug client.
A single 64 KiB file expands to about 87.4 KiB in base64, below the
128 KiB main result bound together with the bounded metadata.

Attribution is deliberately narrow. `blob:http://<installed-module-origin>/…`
is checked against the existing registry, installed lineage and actual port.
Ordinary Notes without a capability API are included. Foreign, opaque `data:`
and other resource URIs stay `unattributed` and have no file-body capture. The
download URI is not a general proof of its initiating frame; the current tab
and last click are never used to invent attribution.

`in_progress` and `interrupted` are observations, not completed-file receipts.
An interrupted operation can resume, including automatically; observation
continues until completion, capture disable or window destruction. At most 16
native operations and 16 file reads can be outstanding. At capacity, additional
observation is dropped and counted; downloads themselves are not cancelled.
Closing the debug listener clears the ring and retires in-flight capture work.
Native subscriptions are removed on the UI thread and during window teardown.

For export QA, record a list snapshot, submit one independently identified UI
action, then look for a new completed receipt with the expected module/origin.
Fetch that ID and validate the actual JSON/CSV bytes. A click result, permission
event, download start or `completed` with failed byte capture is insufficient.
Several simultaneous same-origin downloads may remain ambiguous: this endpoint
does not promise strict asynchronous action-ID correlation. Capture does not
change download paths, dialogs, permissions, persistent settings or generated
application code, and does not reconstruct exports made before capture began.
