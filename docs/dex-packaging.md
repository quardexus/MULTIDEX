# QBOX Packaging Notes

New planned application builds in 0.8.0 use `.qbox` and declare
`"format_version": "2.0"` inside their signed `manifest.json`. QBOX1 remains
supported for existing packages and explicit legacy recipe/tool paths. The ZIP
container and Ed25519 signature rules remain in use; the format declaration,
exact targets, artifact hashes and source policy are covered by the signature.

The shared project plan pins a supported provider/profile, actual environment,
backend choice, native/container OS+CPU targets and source policy. Supply its
ready `plan_ref` and exact `plan_revision` to stage/build; the host generates
the QBOX2 package block and launch argv rather than accepting a guessed
manifest or shell command. See [application building](agent-building.md),
[environment operations](DEVELOPMENT_ENVIRONMENTS.md) and the
[canonical QBOX format](../internal/qdex/QBOX_FORMAT.md).

Source inclusion is the default for new planned packages. Explicit user choice
is required to omit editable sources; executable/image archives are not
editable project source. Runtime JS/Python/frontend files still ship when
required, so omission does not imply secret code. Old archives missing sources
remain valid and are labelled unavailable/unknown, not reconstructed from
binaries. Exact runtime requirements differ from build SDK requirements.

Changing an installed package's execution target does not migrate arbitrary
application data between native storage directories and an OriginID-bound
Docker named volume. Those stores remain separate until an explicit,
application-aware migration is performed. Supported target declarations and
mock tests also do not establish a real Windows-container acceptance result;
that needs a Windows Docker daemon and exact CPU evidence.

## Server runtime HTTP contract

A QBOX with an HTTP backend uses the same integration contract regardless of
implementation language. For native targets Multidex starts the declared
process in its package working directory and assigns `PORT`. Containers use
the signed image command and container port, with loopback host ingress.
Serve the frontend at `/`, canonical
`GET /health` at the backend root, and application-specific HTTP methods under
`/api/...`. Keep static assets at their document paths. `/health` must be a fast,
side-effect-free readiness read; return 2xx when ready and 503 while initializing.
The GUI retains `/api/version` and `/api/health` compatibility probes as well.

The host exposes the module at `/v1/<name>/` and removes that prefix before
forwarding. Frontend API and asset URLs must preserve this module base, using
relative URLs rather than `window.location.origin` or a fixed localhost port.
Server routing must accept the host's document query parameters. Proxied HTML
receives the injected theme/language SDK just as a static web package does.
Configured Dexus parameters use the separate, authenticated `/_dexus/init`
control channel; this conditional delivery is not the GUI readiness probe.
See the shared [build and HTTP authoring contract](../internal/agent/instructions/build-v8.md)
for its lifecycle and secure examples, and [APP_API](APP_API.md) for API transport
and permission details. Native static web-only packages have no backend
listener or health/init endpoint to implement; the Docker Web profile provides
its own host-generated HTTP image. QBOX2 signed HTTP launch readiness uses
`/health`; older GUI compatibility probes do not replace that declaration.

This runtime behavior does not add a manifest field or change QBOX
`format_version`, application `version`, or `api[0].version` semantics below.

## Package dependencies

The signed top-level `dependencies` array declares other installed QBOX
packages. Both required and optional integrations are dependencies:

```json
{
  "dependencies": [
    {"name": "example-service", "required": true, "min_version": "1.0.0"},
    {"name": "notifications-addon", "required": false}
  ]
}
```

`name` is the exact registered package/API address, not a display name or
`based_on` lineage. `required` is an explicit boolean. `min_version` is an
optional strict SemVer lower bound, with normal prerelease precedence and
build metadata ignored. Without a minimum, any installed version qualifies.
Unknown/unparseable installed versions cannot satisfy an explicit minimum.
There are at most 64 distinct dependencies; invalid names, self-dependencies,
duplicates, unknown entry fields and malformed versions fail packaging and
installation. An absent array keeps existing packages compatible; an explicit
`null` is invalid. This declaration is covered by the package signature.

Before starting a package, Multidex checks the installed dependencies. A
missing required package or unmet required minimum blocks launch and emits
the existing error alert. A missing/incompatible optional package permits
launch and emits the existing warning alert. An installed stopped dependency
is not missing; normal API readiness handles starting a module when called.
No dependency is downloaded or installed implicitly. Installation of the
dependent package itself is allowed before its dependencies, so operators can
prepare packages in any order and resolve launch blockers afterwards.

Package dependencies are separate from QBOX2 `package.requirements`
(build/runtime/native/external prerequisites), legacy `runtime.dependencies`
(OS tools such as FFmpeg) and `api[0].uses` (capability permissions). Virtual host services
such as `providers` are not installed QBOX packages. Declaring a package
dependency grants no API permission; declare the appropriate `uses` as well.
Changing dependencies changes signed package bytes and requires a new package
version. Launch rechecks the current installation, so installing the missing
package or updating it removes the blocker on the next start.

The current agent `apps.build` contract (`tools/8`) requires an authored
`icon.svg` write when creating a new package without `base_ref`. Missing or
blank content is a definite `invalid_args` failure before a build intent or
candidate is created; no generic star is substituted. Existing edits inherit
their icon, and frozen `tools/3`–`tools/7` creation keeps its original fallback.
Author new or replacement SVG icons as monochrome `currentColor` symbols on a
transparent background, without background/backdrop shapes, gradients or explicit
artwork colors. This authoring rule preserves inherited icon bytes on ordinary edits.
The shell also presents existing colored icons in the current theme color,
preserving their luminance details and transparent edges. Simple symbols retain
their alpha silhouette; complex artwork keeps a minimum visible silhouette so
black SVG content does not disappear, including the first uncached paint.
Older browsers without the needed CSS mask composition use a grayscale image
fallback. Original signed SVGs and cached source bytes remain unchanged in all cases.
The managed builder checks SVG icon files for a single, well-formed `svg` root
in the `http://www.w3.org/2000/svg` namespace and a 64 KiB size limit, matching
the shell icon cache. A square `viewBox` is
recommended; SVGs using only `width` and `height` remain valid. Invalid SVG
returns a repairable `invalid_icon` candidate diagnostic before signing.
This is a format check, not an artwork-quality check or an SVG sanitizer.

The three version fields have separate meanings:

| Field | Meaning | Current example |
| --- | --- | --- |
| `format_version` | Multidex package format | `"2.0"` planned; `"1.0"` legacy |
| `version` | Release of this application | `"0.3.19"` |
| `api[0].version` | Multidex capability contract standard | `"1.0"` |

The selected writer adds its format only to the staging manifest before signing;
the legacy writer remains QBOX1 and the planned writer emits QBOX2.
An explicit unsupported, empty or null format is rejected. The installer and
catalog enforce the same rule. Existing `.qdex` files remain a hidden input
alias for installation and history; a missing format declaration in an old
signed archive keeps its original validation rules. The `.dex` extension is
no longer accepted, indexed, mirrored or served.

New files, catalog entries, downloads and export dialogs use `.qbox`. A signed
`.qdex` can be renamed byte-for-byte: its SHA-256, manifest, format version and
signature remain unchanged. Update the filename in its `.sha256` sidecar.
Legacy `.qdex` URLs resolve to the same bytes without exposing that suffix in
the current catalog. Internal signing domains and identity headers are stable
protocol identifiers; they are not package filenames and must not be rewritten.

History selects an exact `(version, channel)` archive. Explicit activation
may restore an older capability set; ordinary package updates still enforce
API compatibility. The active row is identified by the installed package's
SHA-256, not only its version number. Activation preserves the current saved
launch settings and compatible declared runtime state; it does not restore
historical user data. If the target would discard an existing declared state
file, activation fails and leaves the current package and data in place.
Explicit history activation can also repair damaged executable or frontend
payload while retaining compatible declared state. This requires the previous
publisher and exact signature revision from the host's protected activation
receipt and a still-valid signed manifest; copying state also requires the same
publisher on the target package. Ordinary installs require the complete old signed payload
to verify before copying state. Neither path relaxes state path, payload
collision, file size, or stable-snapshot checks.
An accepted process start is separate from backend HTTP readiness; a launch
that has not completed is reported as `restart_pending`, and a failed launch
as `restart_error`, without replaying or rolling back possible runtime effects.

Publish a new application release when rebuilding changed code or manifests. Do not replace
the bytes of an already distributed version, even when the functionality is
unchanged. A byte-identical extension rename needs no version bump. Update paired
source/packaging manifests and any compiled version constant together for a
rebuild. Public catalog hosting must support `.qbox` and its hidden `.qdex` input
alias before new archives are mirrored. The publisher excludes `.dex`; retain
retired files only outside served and mirrored directories.

## Signing, immutability, and mutable state

Signed packages use an Ed25519 author key (managed via `scripts/module-sign.go`
or the in-app publisher identity). Never store private signing keys inside a
source repository or executable directory.

A published package version is immutable: when changing code or manifests,
always bump `version` in `manifest.json` rather than replacing bytes under an
existing version number.

Mutable files survive an upgrade only when the new package's signed manifest
lists their exact relative paths in `runtime.state_files`. This contract accepts
regular data files only: no directories, globs, symlinks, scripts, executables,
or DLLs. Multidex copies the declared files only from a valid package signed by
the same author, rejects collisions with the new payload, and leaves the old
installation untouched if a bounded, stable snapshot cannot be made. An uninstall
that keeps the data keeps these files too and returns them when a package of the
same publisher is installed again.
