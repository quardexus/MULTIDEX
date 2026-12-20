# C / C++ — multidex.cpp/http

A ready projects.plan lists this topic. The base profile needs a complete
native SDK: selected C++ compiler, CMake and Ninja or Make, plus a pinned C
compiler when .c files are present. Platform linker, headers and libraries are
part of that SDK. Attaching a compiler executable alone does not prove a usable
environment. Managed preparation may be unavailable with native_sdk_required;
attach an actual complete environment instead of inventing a successful install.

Minimal template: CMakeLists.txt, main.cpp, frontend assets and icon.svg. Use
add_executable(your-app main.cpp) and
install(TARGETS your-app RUNTIME DESTINATION .). Install needed runtime assets
explicitly, for example install(FILES runtime.txt DESTINATION .). Configure uses
the pinned compiler and build driver, builds Release and packages actual install
outputs. Exactly one runnable installed executable is required; multiple apps,
unsupported cross-builds and alternate build systems need a separate profile.
Symlinked outputs are rejected, not blindly followed outside the package.

The process CWD is the installed publish directory. Supply required native
runtime libraries or use an appropriate static-linking configuration; successful
compilation alone does not prove portability to another host. SDKs themselves
must never be copied into the application. Source omission retains installed
runtime artifacts while removing development source only after explicit choice.

Implement host-assigned PORT, root GET /health, GUI / and business /api routes
(Multidex reverse-proxies /v1/<app-name>/* stripping that prefix without
rewriting bodies or redirects). Keep all frontend asset and API URLs
module-relative (fetch('api/...'), src="app.js" — never leading /api/... or
/app.js). Read build/server for the full reverse-proxy contract, query parsing,
authenticated initialization and persistent data. Declare useful module API
("1.0" or "1.1") methods for agent/intermodule integration. Pass plan_ref and
plan_revision to apps.stage and apps.build and report which exact native target
was built and which checks actually ran.
