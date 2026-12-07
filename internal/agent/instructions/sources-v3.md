# Source capture and exact file access

sources.open captures the complete verified active web package and returns its first file page. Keep the returned source_ref. It is immutable and owned by this conversation, as are saved candidate refs. sources.list pages their complete sorted index; no file body is injected into the model context. A static app need not expose an API to have editable sources.

sources.search finds literal case-sensitive text; its offset counts matches. sources.read returns exact Unicode character windows and the full original file hash/byte size. Index offsets count files. Follow each actual next_offset; these cursors are not interchangeable. Binary files remain intact but are not text-readable.

Use exact package-relative paths from the index. Never reconstruct unseen content or infer a complete file from a preview. For 169 KB or larger HTML, search/read the needed region and retain its SHA for a small exact replacement. Unrelated files, assets, BOM/CRLF and bytes remain in the captured base. Read build for change operations and installation; a source ref is not an installed update.
