// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type containerRecipe struct {
	Dockerfile string
	Bases      map[string]string
}

// sensitiveBuildPath reports credential or environment files that should not ship in packages.
func sensitiveBuildPath(name string) bool {
	lower := strings.ToLower(name)
	for _, part := range strings.Split(lower, "/") {
		if part == ".ssh" || part == ".aws" || part == ".docker" || part == ".npmrc" || part == ".pypirc" || part == ".netrc" || part == ".git-credentials" || part == "credentials.json" || part == "id_rsa" || part == "id_ed25519" || strings.HasPrefix(part, ".env") {
			return true
		}
	}
	for _, extension := range []string{".key", ".pem", ".p12", ".pfx"} {
		if strings.HasSuffix(lower, extension) {
			return true
		}
	}
	return false
}

func containerContextPath(name string) error {
	if err := validPath(name); err != nil {
		return err
	}
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		if part == ".git" || strings.HasPrefix(part, "_mdx_") || strings.HasPrefix(part, ".multidex-") && part != ".multidex-project.json" {
			return fmt.Errorf("file is not allowed in a container build context: %s", name)
		}
	}
	if sensitiveBuildPath(name) {
		return fmt.Errorf("file is not allowed in a container build context: %s", name)
	}
	return nil
}

func dockerJSON(instruction string, args ...string) string {
	raw, _ := json.Marshal(args)
	return instruction + " " + string(raw) + "\n"
}

func prepareContainerRecipe(ctx context.Context, a Artifact, e PlanExecution, root string) (containerRecipe, error) {
	result := containerRecipe{Bases: map[string]string{}}
	write := func(name string, data []byte) error {
		return writeFile(ctx, filepath.Join(root, filepath.FromSlash(name)), data, true)
	}
	provider := strings.TrimPrefix(e.Spec.ProviderID, "multidex.")
	entry := e.Spec.Entrypoint
	if entry == "" || entry == "." {
		if fallback := map[string]string{"web": "index.html", "node": "server.js", "python": "server.py", "php": "router.php", "jvm": "Main.java"}[provider]; fallback != "" {
			entry = fallback
		}
	}
	if entry != "." {
		if err := validPath(entry); err != nil {
			return result, err
		}
	}
	for _, file := range a.Files {
		if !interpretedRuntimeSource(file.Path) {
			continue
		}
		if err := containerContextPath(file.Path); err != nil {
			return result, err
		}
		raw, err := readInterpretedSource(ctx, a, file.Path)
		if err != nil {
			return result, err
		}
		if err = write("src/"+file.Path, raw); err != nil {
			return result, err
		}
		if containerRuntimeAsset(provider, file.Path) {
			if err = write("assets/"+file.Path, raw); err != nil {
				return result, err
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0700); err != nil {
		return result, err
	}
	if provider == "web" || provider == "node" || provider == "python" || provider == "php" || provider == "jvm" {
		if _, ok := fileByPath(a, entry); !ok {
			return result, fmt.Errorf("selected entrypoint is absent from captured source: %s", entry)
		}
	}
	if provider == "node" || provider == "python" || provider == "php" {
		check := e
		check.Environment.Version = "24.0.0" // syntax/lock contract; no host SDK is executed
		if problem := interpretedPreflight(ctx, a, check, entry); problem != nil {
			return result, fmt.Errorf("%s: %s", problem.Code, problem.Message)
		}
	}
	if provider == "node" {
		// The embedded parser only reads copied captured files. npm and node
		// execution below happen in Docker, never on an arbitrary host PATH.
		// Authored names never begin with _mdx_ (containerContextPath).
		const publish = "_mdx_publish"
		copy := a
		copy.TreeDir = filepath.Join(root, "src")
		for _, file := range a.Files {
			if interpretedRuntimeSource(file.Path) {
				raw, err := readInterpretedSource(ctx, a, file.Path)
				if err != nil {
					return result, err
				}
				if err = write("src/"+publish+"/"+file.Path, raw); err != nil {
					return result, err
				}
			}
		}
		compiled, _, err := compilePlannedNodeSource(ctx, copy, e, entry, publish, func(string, ...string) (string, error) { return "", nil }, false)
		if err != nil {
			return result, err
		}
		entry = strings.TrimPrefix(compiled, publish+"/")
		// Use the publish directory as the only Node build input; original TS
		// is not accidentally copied into the final image when source is omitted.
		if err = os.Rename(filepath.Join(root, "src", publish), filepath.Join(root, "node-source")); err != nil {
			return result, err
		}
		if err = os.RemoveAll(filepath.Join(root, "src")); err != nil {
			return result, err
		}
		if err = os.Rename(filepath.Join(root, "node-source"), filepath.Join(root, "src")); err != nil {
			return result, err
		}
	}
	if provider == "python" {
		if err := write("src/_mdx_bootstrap.py", []byte(pythonBootstrap(entry))); err != nil {
			return result, err
		}
		entry = "_mdx_bootstrap.py"
	}
	if provider == "web" {
		if err := write("src/_mdx_web.py", []byte("root_document="+strconv.Quote(entry)+"\n"+containerStaticHTTP)); err != nil {
			return result, err
		}
		entry = "_mdx_web.py"
	}
	if e.Docker.OS == "windows" {
		return windowsContainerRecipe(ctx, a, e, entry, root, result)
	}
	return linuxContainerRecipe(ctx, a, e, entry, root, result)
}

func containerRuntimeAsset(provider, name string) bool {
	if !interpretedRuntimeSource(name) {
		return false
	}
	base := strings.ToLower(path.Base(name))
	ext := strings.ToLower(path.Ext(name))
	if isDependencyLock(name) || base == "dockerfile" || base == ".dockerignore" || base == "docker-compose.yml" || base == "docker-compose.yaml" || base == "go.mod" || base == "cargo.toml" || base == "cmakelists.txt" || base == "global.json" || base == "directory.build.props" || base == "directory.build.targets" || base == "nuget.config" {
		return false
	}
	switch provider {
	case "go":
		return ext != ".go"
	case "dotnet":
		return ext != ".cs" && ext != ".csproj" && ext != ".sln" && ext != ".resx"
	case "jvm":
		return ext != ".java" && ext != ".kt" && ext != ".kts"
	case "rust":
		return ext != ".rs"
	case "cpp":
		return ext != ".c" && ext != ".cc" && ext != ".cpp" && ext != ".cxx" && ext != ".h" && ext != ".hpp" && ext != ".cmake"
	}
	return false // interpreted final image copies its necessary src tree instead
}

// containerProgram cannot meet a file of the project, which is copied beside it.
const containerProgram = "_mdx_app"

func linuxContainerRecipe(ctx context.Context, a Artifact, e PlanExecution, entry, root string, r containerRecipe) (containerRecipe, error) {
	p := strings.TrimPrefix(e.Spec.ProviderID, "multidex.")
	base := map[string]string{"web": "python:3.14-slim-bookworm", "node": "node:24-bookworm-slim", "python": "python:3.14-slim-bookworm", "php": "php:8.5-cli-bookworm", "go": "golang:1.26-bookworm", "jvm": "eclipse-temurin:25-jdk-noble", "rust": "rust:1-bookworm", "cpp": "gcc:15-bookworm"}[p]
	if p == "dotnet" {
		base = "mcr.microsoft.com/dotnet/sdk:10.0"
	}
	if base == "" {
		return r, fmt.Errorf("unsupported container provider")
	}
	r.Bases["SDK"] = base
	var build strings.Builder
	build.WriteString("FROM {{SDK}} AS build\nWORKDIR /src\nCOPY [\"src/\",\"/src/\"]\n")
	cmd := []string{}
	publish := "/src"
	runtime, certificates := base, false
	switch p {
	case "web":
		cmd = []string{"python", "-I", entry}
	case "node":
		if _, ok := fileByPath(a, "package-lock.json"); ok {
			build.WriteString(dockerJSON("RUN", "npm", "ci", "--ignore-scripts", "--bin-links=false", "--omit=dev", "--no-audit", "--no-fund", "--userconfig=/dev/null"))
		}
		build.WriteString(dockerJSON("RUN", "node", "--check", entry))
		cmd = []string{"node", entry}
	case "python":
		if _, ok := fileByPath(a, "requirements.lock"); ok {
			build.WriteString(dockerJSON("RUN", "python", "-I", "-m", "pip", "--isolated", "install", "--require-hashes", "--only-binary=:all:", "--no-compile", "--target", "_vendor", "-r", "requirements.lock"))
		}
		build.WriteString(dockerJSON("RUN", "python", "-I", "-c", "import pathlib,py_compile; [py_compile.compile(str(p),cfile='/tmp/mdx-check.pyc',doraise=True) for p in pathlib.Path('.').rglob('*.py') if p.parts[0]!='_vendor']"))
		cmd = []string{"python", "-I", entry}
	case "php":
		// One layer for all files: an image can have only some 125.
		build.WriteString(dockerJSON("RUN", "sh", "-ec", "find . -type f -name '*.php' -print0 | xargs -0 -n 1 php -n -l"))
		cmd = []string{"php", "-S", "0.0.0.0:3000", "-t", ".", entry}
	case "go":
		build.WriteString("ENV CGO_ENABLED=0 GOTOOLCHAIN=local\n")
		arg := entry
		if entry != "." && !strings.HasPrefix(entry, "./") {
			arg = "./" + entry
		}
		build.WriteString(dockerJSON("RUN", "go", "build", "-mod=mod", "-trimpath", "-o", "/out/"+containerProgram, arg))
		publish = "/out"
		runtime, certificates = "debian:bookworm-slim", true
		cmd = []string{"/app/" + containerProgram}
	case "dotnet":
		project, err := containerDotnetProject(ctx, a, entry)
		if err != nil {
			return r, err
		}
		lockArg := []string{}
		if rid := map[string]string{"amd64": "linux-x64", "arm64": "linux-arm64"}[e.Docker.Arch]; rid != "" {
			if ridLock, ok := dotnetLockFile(a, project, rid); ok {
				lockArg = []string{"-p:NuGetLockFilePath=" + ridLock}
			}
		}
		build.WriteString(dockerJSON("RUN", append([]string{"dotnet", "restore", project, "--locked-mode"}, lockArg...)...))
		build.WriteString(dockerJSON("RUN", append([]string{"dotnet", "publish", project, "--no-restore", "--configuration", "Release", "--no-self-contained", "--output", "/out"}, lockArg...)...))
		script := "set -eu\nset -- /out/*.runtimeconfig.json\n[ \"$#\" -eq 1 ] && [ -f \"$1\" ]\nname=${1%.runtimeconfig.json}\nprintf '#!/bin/sh\\nexec dotnet /app/%s.dll \"$@\"\\n' \"${name##*/}\" > /out/mdx-start\nchmod 755 /out/mdx-start\n"
		if err = writeFile(ctx, filepath.Join(root, "dotnet.sh"), []byte(script), true); err != nil {
			return r, err
		}
		build.WriteString("COPY [\"dotnet.sh\",\"/mdx-build.sh\"]\n" + dockerJSON("RUN", "sh", "/mdx-build.sh"))
		publish = "/out"
		runtime = "mcr.microsoft.com/dotnet/aspnet:10.0"
		cmd = []string{"/app/mdx-start"}
	case "jvm":
		main, files, err := containerJavaMain(ctx, a, entry)
		if err != nil {
			return r, err
		}
		args := append([]string{"javac", "-encoding", "UTF-8", "-proc:none", "-d", "/classes"}, files...)
		build.WriteString(dockerJSON("RUN", args...))
		build.WriteString(dockerJSON("RUN", "jar", "--create", "--file", "/app.jar", "--main-class", main, "-C", "/classes", "."))
		publish = "/app.jar"
		runtime = "eclipse-temurin:25-jre-noble"
		cmd = []string{"java", "-jar", "app.jar"}
	case "rust":
		manifest := entry
		if path.Base(manifest) != "Cargo.toml" {
			manifest = path.Join(manifest, "Cargo.toml")
		}
		if _, ok := fileByPath(a, manifest); !ok {
			return r, fmt.Errorf("Cargo.toml is missing")
		}
		if _, ok := fileByPath(a, path.Join(path.Dir(manifest), "Cargo.lock")); !ok {
			return r, fmt.Errorf("Cargo.lock is required")
		}
		build.WriteString(dockerJSON("RUN", "cargo", "build", "--locked", "--release", "--manifest-path", manifest, "--target-dir", "/build"))
		build.WriteString(dockerJSON("RUN", "sh", "-ec", "mkdir /out; find /build/release -maxdepth 1 -type f -perm /111 > /outputs; test $(wc -l < /outputs) -eq 1; cp \"$(cat /outputs)\" /out/"+containerProgram))
		publish = "/out"
		runtime, certificates = "debian:bookworm-slim", true
		cmd = []string{"/app/" + containerProgram}
	case "cpp":
		if path.Base(entry) == "CMakeLists.txt" {
			entry = path.Dir(entry)
		}
		if _, ok := fileByPath(a, path.Join(entry, "CMakeLists.txt")); !ok {
			return r, fmt.Errorf("CMakeLists.txt is missing")
		}
		build.WriteString(dockerJSON("RUN", "sh", "-ec", "apt-get update && apt-get install -y --no-install-recommends cmake ninja-build && rm -rf /var/lib/apt/lists/*"))
		build.WriteString(dockerJSON("RUN", "cmake", "-S", entry, "-B", "/build", "-G", "Ninja", "-DCMAKE_BUILD_TYPE=Release", "-DCMAKE_INSTALL_PREFIX=/out"))
		build.WriteString(dockerJSON("RUN", "cmake", "--build", "/build", "--parallel", "2"))
		build.WriteString(dockerJSON("RUN", "cmake", "--install", "/build"))
		build.WriteString(dockerJSON("RUN", "sh", "-ec", "find /out -maxdepth 1 -type f -perm /111 > /outputs; test $(wc -l < /outputs) -eq 1; mv \"$(cat /outputs)\" /out/"+containerProgram))
		publish = "/out" // Keep gcc:15-bookworm for its libstdc++ ABI.
		cmd = []string{"/app/" + containerProgram}
	}
	r.Bases["RUNTIME"] = runtime
	build.WriteString("FROM {{RUNTIME}}\nWORKDIR /app\nENV PORT=3000\nEXPOSE 3000\n")
	if publish == "/app.jar" {
		build.WriteString("COPY --from=build [\"/app.jar\",\"/app/app.jar\"]\n")
	} else {
		build.WriteString("COPY --from=build " + jsonArray(publish+"/", "/app/") + "\n")
	}
	if publish != "/src" {
		build.WriteString("COPY [\"assets/\",\"/app/\"]\n")
	}
	if certificates { // the slim image has none, and no HTTPS request works without
		build.WriteString("COPY --from=build [\"/etc/ssl/certs/ca-certificates.crt\",\"/etc/ssl/certs/ca-certificates.crt\"]\n")
	}
	build.WriteString(dockerJSON("CMD", cmd...))
	r.Dockerfile = build.String()
	return r, nil
}

func jsonArray(args ...string) string { raw, _ := json.Marshal(args); return string(raw) }

func containerDotnetProject(ctx context.Context, a Artifact, entry string) (string, error) {
	if !strings.HasSuffix(entry, ".csproj") {
		candidates := []string{}
		for _, f := range a.Files {
			if path.Dir(f.Path) == entry && strings.HasSuffix(f.Path, ".csproj") {
				candidates = append(candidates, f.Path)
			}
		}
		if len(candidates) != 1 {
			return "", fmt.Errorf("select one .csproj entrypoint")
		}
		entry = candidates[0]
	}
	if !hasDotnetLock(a, path.Dir(entry)) {
		return "", fmt.Errorf("packages.lock.json is required")
	}
	raw, err := readInterpretedSource(ctx, a, entry)
	if err != nil {
		return "", err
	}
	// The pinned .NET10 image cannot silently target an arbitrary runtime.
	if !regexp.MustCompile(`<TargetFramework>\s*net10\.0\s*</TargetFramework>`).Match(raw) {
		return "", fmt.Errorf("this container profile requires TargetFramework net10.0")
	}
	return entry, nil
}

func containerJavaMain(ctx context.Context, a Artifact, entry string) (string, []string, error) {
	files := []string{}
	for _, f := range a.Files {
		b := path.Base(f.Path)
		if strings.HasSuffix(f.Path, ".kt") || strings.HasSuffix(f.Path, ".kts") || b == "pom.xml" || b == "build.gradle" || b == "gradlew" {
			return "", nil, fmt.Errorf("plain JDK profile does not compile Kotlin/Maven/Gradle")
		}
		if strings.HasSuffix(f.Path, ".java") {
			files = append(files, f.Path)
		}
	}
	if !strings.HasSuffix(entry, ".java") || len(files) == 0 {
		return "", nil, fmt.Errorf("select a Java main-class source")
	}
	raw, err := readInterpretedSource(ctx, a, entry)
	if err != nil {
		return "", nil, err
	}
	main := strings.TrimSuffix(path.Base(entry), ".java")
	if !javaClass.MatchString(main) {
		return "", nil, fmt.Errorf("invalid Java main class")
	}
	if match := javaPackage.FindSubmatch(javaTrivia.ReplaceAll(raw, []byte(" "))); len(match) > 1 {
		main = string(match[1]) + "." + main
	}
	sort.Strings(files)
	return main, files, nil
}

const containerStaticHTTP = `import http.server,os,json
from urllib.parse import urlsplit
class Handler(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        name=urlsplit(self.path).path
        if name == '/health':
            data=b'{"status":"ok"}'; self.send_response(200); self.send_header('Content-Type','application/json'); self.send_header('Content-Length',str(len(data))); self.end_headers(); self.wfile.write(data); return
        if any(p.startswith('_mdx_') for p in name.split('/')):
            self.send_error(404); return
        if name == '/': self.path='/'+root_document
        return super().do_GET()
    def list_directory(self,path): self.send_error(404); return None
http.server.ThreadingHTTPServer(('0.0.0.0',int(os.environ.get('PORT','3000'))),Handler).serve_forever()
`
