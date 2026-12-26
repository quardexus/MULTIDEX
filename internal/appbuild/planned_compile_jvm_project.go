// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"archive/zip"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var jvmMainClass = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)*$`)
var gradleSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func jvmProjectProfile(profile string) bool {
	return profile == "multidex.jvm/maven-http" || profile == "multidex.jvm/gradle-http"
}

func jvmProjectPreflight(ctx context.Context, a Artifact, e PlanExecution) error {
	tool, build, lock := "maven_launcher", "pom.xml", "maven.lock.json"
	if e.Spec.ProfileID == "multidex.jvm/gradle-http" {
		tool, build, lock = "gradle_launcher", "build.gradle", "gradle.lockfile"
	}
	if _, err := verifyInterpretedCompanion(ctx, e, tool); err != nil {
		return err
	}
	if _, ok := fileByPath(a, build); !ok {
		if build != "build.gradle" {
			return fmt.Errorf("include %s", build)
		}
		if _, ok = fileByPath(a, "build.gradle.kts"); !ok {
			return fmt.Errorf("include build.gradle or build.gradle.kts")
		}
	}
	raw, err := readInterpretedSource(ctx, a, lock)
	if err != nil {
		return err
	}
	if lock == "maven.lock.json" {
		if _, err = decodePlannedDependencyLock(raw); err != nil {
			return err
		}
	} else {
		metadata, metadataErr := readInterpretedSource(ctx, a, "gradle/verification-metadata.xml")
		if metadataErr != nil {
			return fmt.Errorf("include Gradle's strict SHA256 verification-metadata.xml: %w", metadataErr)
		}
		if err = validateGradleLocks(raw, metadata); err != nil {
			return err
		}
	}
	var main struct {
		MainClass string `json:"main_class"`
	}
	raw, err = readInterpretedSource(ctx, a, ".multidex-jvm.json")
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &main); err != nil || !jvmMainClass.MatchString(main.MainClass) {
		return fmt.Errorf(".multidex-jvm.json must name one valid main_class")
	}
	for _, file := range a.Files {
		for _, part := range strings.Split(file.Path, "/") {
			if part == ".gradle" || part == ".mvn" || part == "target" || part == "buildSrc" || part == ".m2" {
				return fmt.Errorf("submit captured sources and locks, not generated/ambient JVM path %s", part)
			}
		}
	}
	return nil
}

func validateGradleLocks(lock, metadata []byte) error {
	if len(lock) == 0 || len(metadata) > 4<<20 {
		return fmt.Errorf("include bounded Gradle dependency locks and verification metadata")
	}
	for _, line := range strings.Split(string(lock), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "empty=") {
			continue
		}
		coordinate, _, ok := strings.Cut(line, "=")
		parts := strings.Split(coordinate, ":")
		if !ok || len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || strings.ContainsAny(parts[2], "+[](),") || strings.Contains(strings.ToUpper(parts[2]), "SNAPSHOT") || strings.HasPrefix(parts[2], "latest.") {
			return fmt.Errorf("Gradle dependency locks must contain exact stable module versions")
		}
	}
	var value struct {
		XMLName xml.Name `xml:"verification-metadata"`
		Config  struct {
			Verify  bool       `xml:"verify-metadata"`
			Trusted []struct{} `xml:"trusted-artifacts>trust"`
		} `xml:"configuration"`
		Components []struct {
			Artifacts []struct {
				Hashes []struct {
					Value string `xml:"value,attr"`
				} `xml:"sha256"`
			} `xml:"artifact"`
		} `xml:"components>component"`
	}
	if err := xml.Unmarshal(metadata, &value); err != nil {
		return fmt.Errorf("invalid Gradle verification metadata: %w", err)
	}
	if !value.Config.Verify || len(value.Config.Trusted) != 0 {
		return fmt.Errorf("Gradle verification must verify metadata and cannot bypass artifacts with trusted-artifacts rules")
	}
	for _, component := range value.Components {
		for _, artifact := range component.Artifacts {
			if len(artifact.Hashes) == 0 {
				return fmt.Errorf("each Gradle artifact must carry a SHA256 checksum")
			}
			for _, hash := range artifact.Hashes {
				if !gradleSHA256.MatchString(hash.Value) {
					return fmt.Errorf("invalid Gradle SHA256 checksum")
				}
			}
		}
	}
	return nil
}

func compilePlannedJVMProject(ctx context.Context, a Artifact, e PlanExecution, target, work, publish string, run nativePlannedRunner) (plannedLaunch, string, error) {
	launch := plannedLaunch{Target: target, Runtime: "multidex.jvm", Entrypoint: plannedBuildPrefix + target + "/publish/app.jar", CWD: plannedBuildPrefix + target + "/publish", RuntimeArgs: []string{"-jar"}}
	source := filepath.Join(work, "source")
	if err := os.MkdirAll(source, 0700); err != nil {
		return launch, "", err
	}
	for _, file := range a.Files {
		if strings.HasPrefix(file.Path, plannedBuildPrefix) || file.Path == "manifest.json" || file.Path == projectRecipePath {
			continue
		}
		raw, err := readInterpretedSource(ctx, a, file.Path)
		if err != nil {
			return launch, "", err
		}
		if err = writeFile(ctx, filepath.Join(source, filepath.FromSlash(file.Path)), raw, true); err != nil {
			return launch, "", err
		}
	}
	build := a
	build.TreeDir = source
	command := func(args ...string) (string, error) {
		return run(ctx, build, e, e.Environment.Tools["java"].Path, args...)
	}
	var main struct {
		MainClass string `json:"main_class"`
	}
	raw, err := os.ReadFile(filepath.Join(source, ".multidex-jvm.json"))
	if err != nil {
		return launch, "", err
	}
	if err = json.Unmarshal(raw, &main); err != nil {
		return launch, "", err
	}
	if err = verifyJVMProfileTools(ctx, e); err != nil {
		return launch, "", err
	}
	var detail string
	if e.Spec.ProfileID == "multidex.jvm/maven-http" {
		raw, err = readInterpretedSource(ctx, a, "maven.lock.json")
		if err != nil {
			return launch, "", err
		}
		lock, err := decodePlannedDependencyLock(raw)
		if err != nil {
			return launch, "", err
		}
		repo := filepath.Join(work, "maven-repository")
		if err = downloadPlannedDependencies(ctx, repo, lock, dependencyStore{root: e.downloads}); err != nil {
			return launch, "", err
		}
		launcher := e.Environment.Tools["maven_launcher"].Path
		home := filepath.Dir(filepath.Dir(launcher))
		settings := filepath.Join(work, "settings.xml")
		if err = os.WriteFile(settings, []byte(`<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0"><offline>true</offline></settings>`), 0600); err != nil {
			return launch, "", err
		}
		args := []string{"-Xmx512m", "-Dmaven.home=" + home, "-Dclassworlds.conf=" + filepath.Join(home, "bin", "m2.conf"), "-Dmaven.multiModuleProjectDirectory=" + source, "-Dmaven.repo.local=" + repo, "-cp", launcher, "org.codehaus.plexus.classworlds.launcher.Launcher", "--batch-mode", "--offline", "--strict-checksums", "--no-transfer-progress", "--settings", settings, "--global-settings", settings, "-DskipTests", "-Dmaven.test.skip=true", "package", "org.apache.maven.plugins:maven-dependency-plugin:3.9.0:copy-dependencies", "-DincludeScope=runtime", "-DoutputDirectory=" + filepath.Join(publish, "lib")}
		detail, err = command(args...)
		if err != nil {
			return launch, detail, err
		}
		entries, err := os.ReadDir(filepath.Join(source, "target"))
		if err != nil {
			return launch, detail, err
		}
		jars := []string{}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".jar") && !strings.HasSuffix(entry.Name(), "-sources.jar") && !strings.HasSuffix(entry.Name(), "-javadoc.jar") && !strings.HasSuffix(entry.Name(), "-tests.jar") {
				jars = append(jars, entry.Name())
			}
		}
		if len(jars) != 1 {
			return launch, detail, fmt.Errorf("Maven must produce one application jar, found %d", len(jars))
		}
		if err = copyJVMRuntimeFile(ctx, filepath.Join(source, "target", jars[0]), filepath.Join(publish, "lib", jars[0])); err != nil {
			return launch, detail, err
		}
		// Optional Maven application assets use the same explicit dist directory
		// as Gradle; no development-only source directory is copied implicitly.
		if info, statErr := os.Stat(filepath.Join(source, "src", "dist")); statErr == nil && info.IsDir() {
			if err = copyJVMRuntimeTree(ctx, filepath.Join(source, "src", "dist"), publish); err != nil {
				return launch, detail, err
			}
		}
	} else {
		launcher := e.Environment.Tools["gradle_launcher"].Path
		home := filepath.Dir(filepath.Dir(launcher))
		init := filepath.Join(work, "multidex.init.gradle")
		quote := func(value string) string {
			return "'" + strings.ReplaceAll(strings.ReplaceAll(filepath.ToSlash(value), "\\", "\\\\"), "'", "\\'") + "'"
		}
		policy := "import org.gradle.api.artifacts.dsl.LockMode\nallprojects { p ->\n p.layout.buildDirectory.set(p.file(" + quote(filepath.Join(work, "gradle-output")) + "))\n p.configurations.configureEach { resolutionStrategy.activateDependencyLocking() }\n p.dependencyLocking.lockMode = LockMode.STRICT\n p.plugins.withId('application') { p.tasks.named('installDist') { destinationDir = p.file(" + quote(publish) + ") } }\n}\ngradle.projectsEvaluated { if (!gradle.rootProject.subprojects.empty || !gradle.includedBuilds.empty) throw new GradleException('This profile supports one application project; multi-project builds need an explicit profile') }\n"
		if err = os.WriteFile(init, []byte(policy), 0600); err != nil {
			return launch, "", err
		}
		args := []string{"-Xmx512m", "-Dorg.gradle.java.home=" + filepath.Dir(filepath.Dir(e.Environment.Executable)), "-Dorg.gradle.java.installations.auto-download=false", "-Dorg.gradle.java.installations.auto-detect=false", "-cp", filepath.Join(home, "lib", "*"), "org.gradle.launcher.GradleMain", "--no-daemon", "--max-workers=2", "--console=plain", "--dependency-verification=strict", "--gradle-user-home", filepath.Join(work, "gradle-home"), "--project-cache-dir", filepath.Join(work, "gradle-cache"), "--init-script", init, "-Pkotlin.compiler.execution.strategy=in-process", "installDist"}
		detail, err = command(args...)
		if err != nil {
			return launch, detail, err
		}
	}
	if err = verifyJVMProfileTools(ctx, e); err != nil {
		return launch, detail, err
	}
	if err = writeJVMClasspathLauncher(ctx, publish, main.MainClass); err != nil {
		return launch, detail, err
	}
	return launch, detail, nil
}

func verifyJVMProfileTools(ctx context.Context, e PlanExecution) error {
	for name := range e.Environment.Tools {
		if name == "java" || name == "jar" || name == "maven_launcher" || name == "gradle_launcher" || strings.HasPrefix(name, "tooling/") {
			if _, err := verifyInterpretedCompanion(ctx, e, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyJVMRuntimeFile(ctx context.Context, source, dest string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 128<<20 {
		return fmt.Errorf("JVM runtime output is not a bounded regular file")
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, &plannedContextReader{ctx: ctx, reader: input})
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

type plannedContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *plannedContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func copyJVMRuntimeTree(ctx context.Context, source, dest string) error {
	return filepath.WalkDir(source, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("JVM runtime assets contain a link")
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		return copyJVMRuntimeFile(ctx, name, filepath.Join(dest, rel))
	})
}

func writeJVMClasspathLauncher(ctx context.Context, publish, main string) error {
	if !jvmMainClass.MatchString(main) {
		return fmt.Errorf("invalid JVM main class")
	}
	entries, err := os.ReadDir(filepath.Join(publish, "lib"))
	if err != nil {
		return err
	}
	classpath := []string{}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jar") {
			return fmt.Errorf("JVM lib directory must contain only regular jar files")
		}
		classpath = append(classpath, (&url.URL{Path: path.Join("lib", entry.Name())}).String())
	}
	if len(classpath) == 0 {
		return fmt.Errorf("JVM profile produced no runtime jars")
	}
	sort.Strings(classpath)
	file, err := os.OpenFile(filepath.Join(publish, "app.jar"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(file)
	entry, err := writer.Create("META-INF/MANIFEST.MF")
	if err != nil {
		writer.Close()
		file.Close()
		return err
	}
	manifest := "Manifest-Version: 1.0\r\n" + jvmManifestLine("Main-Class", main) + jvmManifestLine("Class-Path", strings.Join(classpath, " ")) + "\r\n"
	_, err = io.WriteString(entry, manifest)
	zipErr := writer.Close()
	fileErr := file.Close()
	if err != nil {
		return err
	}
	if zipErr != nil {
		return zipErr
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return fileErr
}

func jvmManifestLine(name, value string) string {
	line := name + ": " + value
	var out strings.Builder
	for len(line) > 70 {
		out.WriteString(line[:70])
		out.WriteString("\r\n ")
		line = line[70:]
	}
	out.WriteString(line)
	out.WriteString("\r\n")
	return out.String()
}
