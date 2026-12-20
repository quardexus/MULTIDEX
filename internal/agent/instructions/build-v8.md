# Stage, build and install a Multidex application

A new app reaches this topic after a ready projects.plan whose receipt lists it in next_topics, an edit through edit. A ready plan, which every new app and every package with manifest format_version "2.0" has, owns provider, profile, environment, exact targets and source choice: send its plan_ref and plan_revision together on every apps.stage, apps.dependencies and apps.build call. A stale revision is rejected; read projects.status and resolve its choices instead of replacing the plan. Never write manifest.json or signature.json or guess generated artifact paths: the host writes manifests, launch metadata and signatures. Sources are included unless the user explicitly omits them through projects.configure. An app with a server also follows build/server; module APIs follow app-api.

## Stage, build, install

apps.stage without base_ref or fork_ref starts a new alias from authored files; base_ref accepts an issued source_ref, candidate_ref or draft_ref. A successful stage saves an immutable draft_ref (staged:true,built:false) without compiling, signing or installing. Use that exact draft_ref as the next base_ref; an older base silently drops later changes. Drafts may be incomplete; do not compile each edit. Stage takes the same metadata, version, type, fork and api fields as apps.build and keeps them across drafts. The stage receipt lists changed files (path, bytes, sha256, text, editable), deleted_files and files_truncated when that list is partial: read the complete index and exact regions with sources.list/read/search on the draft_ref and reuse each new hash for later edits.

Finalize the latest draft once, which validates entry and icon files, compiles and signs:
```json
{"type":"tool_call","tool":"apps.build","args":{"app":"actual-app-alias","base_ref":"ACTUAL_DRAFT_REF","plan_ref":"ACTUAL_PLAN_REF","plan_revision":1,"changes":[]}}
```
Only built:true supplies a build_ref; apps.install then activates it in a separate call, keeps the running or stopped state and restarts a running app after replacement. Archive or start warnings do not undo a committed installation. Read manifest.json through sources before replacing an installed API. Opening an archived source never activates it; building from it without a version creates one above the active and archived versions. Staged, built, installed and verified are different facts.

## Precise changes

One change per path, at most 64 per call; all serialized arguments, escaping included, at most 256 KiB, so split larger work into stages. write gives the complete content of a new file or an intended whole replacement; delete gives no text; replace changes regions of an existing file: {"op":"replace","path":"index.html","expected_sha256":"ORIGINAL_FILE_SHA256","edits":[{"search":"unique original text","replacement":"new text"},{"search":"another unique original region","replacement":"replacement text"}]}. Existing files need their observed original expected_sha256; omit it only for a new path. Every search is nonempty, literal and case-sensitive and occurs exactly once in the original file; matched ranges are disjoint, including self-overlap, and replacements apply simultaneously, so one never feeds another search. Empty content or replacement is valid. No operations array, unified diff or other patch protocol. Inherited files stay whole; changes:[] stages a metadata or API edit.

## Errors and repair

invalid_changes with result.applied:false saved no partial edits. Read result.change_error (code file_hash_mismatch, replace_not_found, replace_ambiguous, replace_overlap or invalid_changes; path; zero-based edit_index; match_count; expected_sha256/actual_sha256) and the hint, re-read the named file from the intended base, correct the hash or regions and stage again. Never broaden a replacement blindly, drop the hash or repeat identical rejected arguments; keep the last successful draft_ref. built:false returns diagnostics and a candidate_ref: stage the repair with base_ref:candidate_ref and build the new draft. unchanged:true makes no package. Revision conflicts need fresh sources. An interrupted container build gives an operation_id: reconcile it with apps.build_status before any new build and keep the original receipt. Never replay an uncertain effect; inspect state first.

## Versions and type

Pass a version the user requests exactly ("version":"1.0.0") on apps.stage; apps.build accepts it too, also for repairs and a version-only edit with changes:[]. Three decimal components and an optional suffix (2.0.0-beta.1, 2.0.0+build.7), at most 128 characters; it may be below the latest release but must be unused, otherwise version_conflict (read sources.versions; never substitute another number). Without version a new alias starts at 0.1.0, source edits take the next free patch and drafts or candidates keep theirs; a suffixed release needs an explicit version. It is independent of api[0].version ("1.0" or "1.1"). Optional type sets the package classification app (default), tool or skill and keeps files, launch, API and data; skill does not define api.skills; omit it to keep the classification. Reclassifying an installed app is a stage of its source_ref with "type":"skill" and changes:[], then build and install: a 0.1.12 app becomes 0.1.13 and the old archive keeps its type. A stage may report unchanged:true and still return a draft_ref that needs the final build. Check version and type in the receipts.

## Icon

Every new package authored without fork_ref needs its own icon.svg before the final build: a simple, recognizable symbol of the app, not a placeholder. It is displayed by Multidex; do not duplicate it in the application's own header unless asked. Self-contained SVG with an svg root and xmlns="http://www.w3.org/2000/svg", at most 64 KiB, best a square viewBox readable at 24px. Draw a monochrome symbol using currentColor for visible fill/stroke on a transparent background: no background/backdrop shapes, no gradients, no explicit artwork colors and no remote assets. A malformed or oversized icon returns built:false with invalid_icon and a candidate_ref. Edits and forks inherit the icon unless it is intentionally replaced with its observed hash.

## Copies and dependency locks

To copy a package to a new alias, capture it (or an exact archived version) with sources.open and stage {"app":"new-alias","fork_ref":"issued-source-ref","changes":[]} with only the desired changes. The host copies every file and changes the manifest identity; never re-emit files to copy. Patch only old-alias references that belong to the new package (sources.search). User data, grants and history stay behind; the alias must be unused.

For Composer, Maven and Gradle, stage the declarations, call apps.dependencies on that exact draft_ref with the plan fields and continue from the NEW immutable draft_ref it returns (dependencies_prepared:true, changed_lock_paths; the original draft is unchanged); refresh:true only for an intended update. MCP clients keep the stable request_id and read development__status after pending or a disconnect.

Result review: follow the host Results review policy given with your session instructions. When it calls for checks, use apps.describe/apps.call for capabilities and ui for interface behavior.
