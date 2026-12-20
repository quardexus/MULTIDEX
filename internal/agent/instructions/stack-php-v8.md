# PHP — HTTP and locked Composer profiles

A ready projects.plan lists this topic. The plan chooses multidex.php/http for
a dependency-free router or multidex.php/composer-http for locked registry
libraries. Prepare Composer explicitly with stacks.prepare provider_id
multidex.php and profile_id multidex.php/composer-http; the environment must
contain a recorded composer_phar companion. For an existing PHP installation,
including Linux/macOS system PHP, first stacks.attach its exact executable, then
stacks.prepare with that environment_id and profile_id multidex.php/composer-http.
This prepares Composer in separate owned storage and records a composite
environment; it does not copy, replace or reconfigure system PHP. Select the
returned composite environment_id for the build. Its base PHP and PHAR must both
remain available and verified. A declared PHP language alone is not tooling.

Composer projects include composer.json, genuine composer.lock and, for every
production dependency, composer-dist.lock.json. This extra lock records ZIP
archive hashes absent from normal Composer locks:

```json
{"schema":"mdx-download-lock/1","artifacts":[{"path":"vendor-package.zip","url":"https://registry.example/exact-release.zip","sha256":"<actual 64 lowercase hex digits>"}]}
```

Stage composer.json first, then call apps.dependencies with that exact draft
base_ref and ready plan_ref/plan_revision. The pinned Composer resolves real
versions and the host computes archive SHA256 into composer-dist.lock.json.
Use its NEW draft_ref; never invent a checksum. Existing locks are preserved
unless refresh:true explicitly requests a dependency update. The host downloads/verifies each archive and installs
from its private local copy with --no-dev --no-plugins --no-scripts. It rejects
custom repositories, plugins/installers, dev versions, preexisting vendor and
configuration that overrides host paths or TLS policy. The PHP runtime retains
vendor/autoload.php and production libraries. Framework post-install scripts or
asset build steps are not implied by this profile. Require vendor/autoload.php
from the router when using Composer libraries.

Minimal template: server.php as the router, index.html and explicit frontend
assets, plus icon.svg. The host pins PHP, checks syntax and launches the PHP
listener with the host-assigned PORT; do not create a second manually started
server. Parse parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH), return JSON
for root /health, GUI for /, and business responses only under /api routes.
Explicitly route allowed files; never let the PHP development server expose
the entire package, source scripts, manifests or persistent user data.

Use module-relative URLs in the GUI (fetch('api/...'), src="app.js" — never
leading /api/... or /app.js): Multidex reverse-proxies /v1/<app-name>/*
stripping the prefix without rewriting bodies or redirects. Read build/server
for the full reverse-proxy contract, readiness, query parameters, conditional
authenticated /_dexus/init and MULTIDEX_APP_DATA_DIR. Relative runtime assets
remain available from the managed working directory.

PHP is a destination runtime requirement. Pure PHP packages (both multidex.php/http and pure-PHP Composer libraries) automatically target all OS/architecture platforms in one build; packages containing native binaries remain bound to the build host OS and can add other OS targets on those hosts using preserve_targets. The source inclusion default remains include; explicit omission cannot remove executable PHP code. Expose useful module API ("1.0" or "1.1") methods via declarations and handlers documented in app-api and app-tools. Docker currently uses the dependency-free HTTP recipe; the Composer profile is native delivery only. Framework capabilities remain explicit choices.
