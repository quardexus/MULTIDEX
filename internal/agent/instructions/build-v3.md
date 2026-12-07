# Build and conditionally install a static web app

This slice supports HTML, browser-ready JavaScript and CSS, preserving an existing web package and its API metadata. It does not add native compilation or author new manifest API declarations. The host owns manifests, versions, signatures and filesystem paths. Read sources for immutable file access and ui for runtime verification.

apps.build without base_ref creates a new alias, never implicitly overwrites one. With base_ref it edits the issued source or candidate. Use one change per path, at most 64. Every existing-file operation requires its observed expected_sha256; an omitted hash means the file must not exist. write supplies content only; replace supplies unique nonempty search and an explicit replacement; delete supplies no text. Empty content/replacement is valid. An empty changes array can accompany an intentional metadata edit. All canonical serialized arguments together must fit 256 KiB including escaping; inherited large files remain complete.

Illustrative create (choose the user's actual app name):
```json
{"type":"tool_call","tool":"apps.build","args":{"app":"counter-example","changes":[{"op":"write","path":"index.html","content":"<!doctype html><button onclick='this.textContent=Number(this.textContent)+1'>0</button>"}]}}
```

Illustrative edit: replace placeholders with the exact issued ref, hash and observed unique text.
```json
{"type":"tool_call","tool":"apps.build","args":{"app":"counter-example","base_ref":"SOURCE_REF","changes":[{"op":"replace","path":"index.html","expected_sha256":"FILE_SHA256","search":"+1","replacement":"+2"}]}}
```

A successful receipt may report built:false with diagnostics and a saved candidate_ref. Correct that candidate explicitly when appropriate. unchanged:true creates no new version or package. built:true supplies build_ref but does not mean installed; apps.install is separate. A revision conflict requires reopening sources and consciously reapplying the edit. Archive/start warnings do not undo a committed installation. Never automatically repeat an uncertain operation. Distinguish prepared, installed and behavior verified.
