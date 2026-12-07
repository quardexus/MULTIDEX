# Python — multidex.python/http

A ready projects.plan lists this topic; pass its plan_ref/plan_revision to
apps.stage and apps.build. The profile
pins Python, validates Python source syntax and supplies an isolated bootstrap
with its private dependency directory. It does not bundle a Python runtime
inside the application or imply arbitrary pip/Conda/Poetry workflows.

Minimal template: server.py as the selected entrypoint, frontend assets and
icon.svg. A standard-library http.server handler can implement a small server.
For runtime dependencies supply requirements.lock with exact == versions and
SHA-256 hashes. The host accepts wheels only; source distributions, local/Git
dependencies, editable installs and dependencies requiring native compilation
need a different verified profile. Preserve import structure and relative
runtime assets. Do not assume a system site-packages environment is available.

Read the assigned PORT from os.environ; expose GET /health at root, GUI / and
business /api routes on that one listener. Parse the request pathname and
allowlist frontend files instead of exposing source, credentials or data via a
directory-wide server. Read build/server for module-relative frontend URLs and
conditional authenticated /_dexus/init. Persistent data goes to
MULTIDEX_APP_DATA_DIR, not the application source tree.

Python is a pinned runtime requirement on destination machines. Pure Python packages (standard library such as sqlite3, or pure-Python wheels without native binaries) automatically target all OS/architecture platforms in one build. If dependencies include native extensions (.pyd/.so/.dll/.dylib or native ELF/PE/Mach-O binaries), build for the host target first and add other OS targets on those hosts from the included sources using preserve_targets. Explicit source omission still retains Python files and wheels required to run. Declare useful module API 1.0 capabilities through app-api/app-tools for the main agent and other modules; a private HTTP /api handler is not automatically discoverable.
