# Application source history

Agent-built applications use one private Git object store and one persistent
working copy per application. This is a host implementation detail: there is no
Git installation, account, configuration or additional action for the user.
The `sources.*`, `apps.build`, `apps.install`, history and edit/use-version tool
contracts retain their existing artifact references and ownership checks.

## Storage

Under the portable security directory:

```text
app-builds/
  sources.git/                    # shared immutable objects and refs/mdx/<artifact>
  worktrees/<app>/                # the single mutable working copy of this app
  artifact-<id>/
    record.json                  # owner, binding, file index, source commit, state
    package.qbox                 # exact signed package, when present
```

Each source/candidate gets an immutable commit; a build from a previous candidate
links its commit to that parent. Separate editing branches retain independent
artifact IDs. Identical file bytes share one compressed blob, including across
applications. Changed files receive new blobs; this version does not implement
delta packing or garbage collection. Compiled outputs remain part of the complete
source snapshot so native build architecture/entrypoint recovery still works.

Source queries read objects directly and validate the existing byte counts and
SHA-256 index. Git object hashes are an additional check, not a substitute.
Commit metadata binds the tree to the artifact owner, application binding,
manifest, file index and ordinary file permissions. BOM, CRLF, Unicode and binary
assets are not normalized. Git attributes, ignore files, user filters and hooks
are never evaluated.

Build checks out the selected commit into the same application directory,
rewriting only files whose bytes or permissions differ. It applies the requested
changes, validates/compiles, then commits the candidate. Rejected or invalid work
restores the base working copy; an invalid candidate still has its own commit and
can be repaired. After interruption, the next checkout checks actual bytes and
repairs the same directory. No-op builds restore the original manifest/version.

The application lock covers checkout, editing, compilation and each packaging
callback. Other applications have independent locks. `WithTree` lends `TreeDir`
only for that callback; callers cannot retain the path for later work. `Seal`
verifies the signed package against immutable source content and publishes under
the application and storage locks. Native Windows compilation retains the prior
temporary short-path fallback when the host path exceeds compiler limits; that
copy is temporary and is not a version archive.

## Migration and durability

`mdx-appbuild/1` records with `tree/<app>` remain readable. Opening one migrates it;
one cancellable startup worker also visits old, unopened artifacts. Opening a
Workspace does not launch another background worker. Shutdown cancels and joins
the startup pass, including waiting to open a locked store.

Migration verifies the old complete file index, writes and verifies Git objects
and the artifact ref, then atomically publishes `mdx-appbuild/2`. Only a confirmed
durable record permits removal of the old tree. A late write/sync error keeps the
old copy for recovery; a later pass finishes cleanup. Corrupt records are retained
and reported without stopping migration of other artifacts. An intact legacy
snapshot can still be read during a temporary persistence failure. Readers that
overlap a successful retry follow the same immutable snapshot into Git.

Locks operate across Workspace instances/processes and are released by the OS
after a crash. Failed, unpublished builds roll back their own Git ref; retries
cannot become stuck behind a stale reference. Cancellation, migration, sealing
and discard cannot rewrite a newer published state with an older record.

Signed `.qbox` and legacy `package.qdex` archives keep their original bytes,
signatures and hashes. Installation, version selection and uninstall keep the
existing package archive behavior. Uninstall does **not** delete this source
history or the application's Git commits. User runtime data is not imported into
Git. The new internal record format requires a compatible Multidex version;
older binaries that only understand v1 cannot read migrated source records.
Beside artifact folders, the build store holds `worktrees/`, `downloads/`,
`container-images/` and `container-builds/`.

## Maintenance boundary

`internal/sourcegit` uses the go-git object codecs and bounded, durable loose-object
I/O. Runtime does not invoke an external Git process or contact a remote.
The repository is managed exclusively by Multidex: external `git gc`, packing,
alternates or configuration changes are unsupported and rejected explicitly.
Do not run manual repository maintenance on a live portable store.

Tests include real developer-side `git fsck`, byte-exact migration, all artifact
states, failure/retry/rollback, concurrent branches, OS lock recovery, source
corruption, retained package identity, native repair and unchanged-file reuse.
