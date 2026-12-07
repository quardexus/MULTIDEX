# Application metadata and live presentation

The manifest `name` is a stable module ID used in API routes, storage, frame
identity and session bindings. `display_name` is an editable label. The shell
preserves that label exactly; an empty label falls back to the formatted module
ID. Renaming does not create another application or change its identity.

## Installed state

`GET /api/v1/status` and the module list describe the active installation.
`display_name`, `description`, `icon`, `category` and `platforms` come from the
committed manifest cached in the application registry. `version`, `type`,
`frontend` and the runtime route describe that installation too. Empty optional
fields clear previous values. `latest_version` alone describes the newest
archived package; activating an older release must not borrow its metadata.

`package_digest` identifies the active signed package when an activation receipt
is available. It detects replacement under the same version. Ordinary status
reads use the protected receipt rather than re-reading and hashing the package.
Registry/type/frame-token projection belongs to the serialized install
transaction. Superseded install results remain historical receipts and cannot
publish an old live projection after another install or uninstall.

The browser shares successful status-read ordering across shell views, direct
opens and lifecycle polling. A late response cannot undo a newer accepted read.
Module groups are independent layout data: a slow or failed group read does not
block tab metadata or leave old names in the Library. SSE provides prompt
notification; an authoritative status refresh repairs missed events on reconnect.

Live labels cover Library/Dashboard cards, module rows, open tab labels and
tooltips, iframe accessibility titles, and API, versions, configuration and logs
dialog titles. A label change preserves iframe identity, tab order, scroll,
focus and user input. Actual package/runtime replacement still reloads the
document through the existing frame lifecycle. Icon cache requests also follow
the version/digest so an older in-flight response cannot restore obsolete bytes.

An open configuration form updates only package-owned readonly fields. Unsaved
arguments, environment, secrets and group choices remain drafts. Saving a form
opened before an update cannot roll managed `version` or `frontend` backward.

## Archives and remote catalogs

Sharing and the Store describe the package being offered. Every product summary
comes from the selected archive version and channel, including empty fields;
adding an old version after a new one cannot relabel the new release. A Sharing
row without an exportable archive falls back to the active installation. Group
counts follow the rows actually shown, preserving custom group assignments.

Remote catalog metadata remains the fetched remote snapshot. Its installed
badge, installed version and available action track local changes without
replacing cards, losing filters or repeatedly fetching the remote catalog.
Deleting an archive refreshes an open version list and Sharing across windows.

Build receipts, source edit targets and historical operation cards intentionally
retain their original version metadata. A debug document title is the actual
application DOM title, not the manifest label. The SDK application identity
remains the stable module ID.

## QBOX2 compatibility, runtimes and source availability

Current planned builds support Web, JS/TS Node, Go, Python, PHP, .NET,
Java/JVM, Rust and C/C++ through the shared environment manager. These are
stack families, not inferred support for every framework or target. Delivery
is separately native Windows/macOS/Linux or Docker Linux/Windows, with exact
CPU architecture. The host records the explicitly selected execution target;
switching it is a package/runtime transaction, not a presentation-label edit.
Native state directories and Docker's OriginID-bound named volume are separate
stores. Switching native ↔ Docker does not automatically migrate arbitrary
user data between them. Any data migration needs an explicit application-aware
procedure; unchanged package identity or UI labels are not a migration receipt.

Store `format_version`, `compatibility`, `requirements`, `admission` and
`source` summaries belong to the exact selected archive and channel. The
native exporter derives QBOX2 summaries only after validating its package and
artifact bytes; the PHP mirror binds its descriptor to the actual archive
digest. Missing legacy architecture/source metadata remains unknown rather
than being invented from an OS label, extension, runtime name or API badge.

The local `host_compatibility` projection is usable only when its
`package_sha256` equals the selected release's digest and its exact `target`
is present. It distinguishes compatible, preparation_required, incompatible
and unknown. `runtime_requirements` describes destination prerequisites and
their current state; a build-only SDK is not automatically a runtime
dependency. Runtime tests remain separate from successful preparation/build.
Docker needs fresh evidence from the selected local daemon; the shell's OS
does not prove its daemon's target or availability.
Schema, recipes and mock tests do not prove native Windows-container execution;
that claim requires an actual Windows daemon/CPU result. No such acceptance
result is established by these metadata documents.

Sources are included by default for new planned QBOX2 packages. Explicitly
omitted sources retain their recorded reason; unavailable legacy source stays
unknown. Runtime scripts and frontend bytes can remain even in an omitted
distribution and are not proof that the complete editable project is present.
Icons/API declarations and source availability do not grant execution rights.
See [package format](dex-packaging.md), [application API](APP_API.md), and
[environment operations](DEVELOPMENT_ENVIRONMENTS.md).
