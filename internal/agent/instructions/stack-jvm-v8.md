# Java / Kotlin — plain Java, Maven and Gradle profiles

The base profile compiles plain Java with a complete pinned JDK (javac, java
and jar; Java 9 or later). A ready projects.plan for the
actual supported target lists this topic. Choose multidex.jvm/http for plain Java,
multidex.jvm/maven-http for a Maven application, or multidex.jvm/gradle-http for
a Gradle application (including Kotlin). Prepare the exact profile via
stacks.prepare provider_id multidex.jvm, profile_id <chosen profile>. Maven and
Gradle are pinned complete companions of that JDK, never ambient PATH commands
or project wrappers. Gradle needs JDK17+ and supports one application project.

Minimal template: Main.java containing public static void main(String[] args),
or select another .java entrypoint; ordinary package declarations are supported.
Include other Java source files, index.html, intended frontend assets and
icon.svg. The host compiles captured Java sources with UTF-8 and annotation
processing disabled, then creates one executable jar using the selected main
class. It does not resolve external Maven/Gradle libraries or run build plugins.

Use a JDK HTTP server such as com.sun.net.httpserver.HttpServer, read assigned
PORT via System.getenv, and implement root GET /health, GUI / and business
/api routes. The launch uses the pinned java runtime with structured -jar argv.
CWD for the plain Java profile is the package root: frontend runtime files such as index.html remain
available. Additional classpath/resource packaging requires an explicit profile;
do not assume arbitrary development files are inside the jar.

For Maven/Gradle include .multidex-jvm.json with {"main_class":"Main"} (or the
fully qualified class). Include production assets under src/dist. The host
builds in private scratch and creates a portable app.jar launcher referencing
all verified output lib/*.jar. Runtime CWD is the published distribution,
including src/dist assets. There must be one application jar/distribution.

Maven requires pom.xml and maven.lock.json, schema mdx-download-lock/1:
{"schema":"mdx-download-lock/1","artifacts":[{"path":"group/name/version/name-version.jar","url":"https://repo.maven.apache.org/maven2/group/name/version/name-version.jar","sha256":"<actual archive SHA256>"}]}.
Stage the pom.xml and sources first, then call apps.dependencies with the exact
draft base_ref and ready plan_ref/plan_revision. It resolves actual dependencies
using the pinned Maven and records every downloaded POM/JAR with its real hash
in a NEW draft. Do not construct hundreds of lock entries from memory.
Lock every POM/JAR needed by dependencies AND build plugins, including
maven-dependency-plugin 3.9.0. The host verifies those bytes into a fresh private
repository and runs Maven offline; a missing dependency fails instead of using
a user cache. Kotlin Maven builds require the explicitly versioned Kotlin plugin
and its complete locked dependency closure. Never invent hashes or a partial
lock. Generated target/.mvn/.m2 contents are not submitted as source.

Gradle requires build.gradle or build.gradle.kts, an application plugin/main
class, gradle.lockfile and gradle/verification-metadata.xml with verify-metadata
enabled and SHA256 for every artifact. Trusted-artifacts bypasses and mutable
lock versions are rejected. The host enforces strict dependency locking and
verification, disables automatic JDK downloads, uses its pinned JDK and runs
installDist in an isolated Gradle home. Include exact compatible Kotlin plugin
versions and verification entries for plugins as well as libraries. Kotlin is
compiled in-process. Do not submit .gradle/buildSrc or multi-project builds to
this single-application profile. Lock generation/changes must be intentional;
a build does not silently rewrite missing locks. Use apps.dependencies on the
exact draft and pinned Gradle plan to create genuine locks/verification metadata.
Continue from its new draft_ref. Existing locks are preserved by default; an
intentional update explicitly supplies refresh:true. Project Gradle/Maven logic
executes in owned scratch with developer rights, not a security sandbox.

Maven/Gradle profiles currently build only the selected native OS/architecture;
Docker's JVM recipe remains plain Java. A portable jar is not evidence that its
native dependencies or frontend work on an untested target.

JVM is a destination runtime requirement. Java sources are included by default;
explicit omission removes development .java while keeping the jar and required
frontend assets. Multidex reverse-proxies /v1/<app-name>/* stripping that prefix
without rewriting bodies or redirects, so keep all frontend asset/API URLs
module-relative (fetch('api/...'), src="app.js" — never leading /api/... or
/app.js). Read build/server for the full reverse-proxy/query/init/data contracts
and app-api for declared module API ("1.0" or "1.1") capabilities usable by the
main agent and other modules.
