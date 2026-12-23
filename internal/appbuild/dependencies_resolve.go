// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/stackmanager"
)

// This unexported context capability is used only by explicit preparation;
// ordinary Composer compilation keeps network disabled and checks its lock.
type dependencyResolutionNetworkKey struct{}

func prepareProfileDependencies(ctx context.Context, a Artifact, e PlanExecution, locked bool, run interpretedRunner) error {
	var err error
	if e.Spec.ProfileID == "multidex.php/composer-http" {
		err = prepareComposerDependencies(ctx, a, e, locked, run)
	} else {
		err = prepareJVMDependencies(ctx, a, e, locked, run)
	}
	if err != nil {
		return err
	}
	locks := map[string]bool{}
	for _, name := range dependencyLockNames(e.Spec.ProfileID) {
		locks[name] = true
	}
	// A build script must not silently alter the inputs its generated locks bind.
	for _, file := range a.Files {
		if locks[file.Path] {
			continue
		}
		if _, err = readInterpretedSource(ctx, a, file.Path); err != nil {
			return fmt.Errorf("dependency tool changed authored input: %w", err)
		}
	}
	return nil
}

func indexDependencyLocks(ctx context.Context, a *Artifact, names []string) error {
	for _, name := range names {
		raw, err := readRegular(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(name)), 4<<20)
		if err != nil {
			return err
		}
		file := File{Path: name, Bytes: int64(len(raw)), SHA256: digestBytes(raw), Text: true, Editable: true}
		found := false
		for i := range a.Files {
			if a.Files[i].Path == name {
				a.Files[i] = file
				found = true
				break
			}
		}
		if !found {
			a.Files = append(a.Files, file)
		}
	}
	sort.Slice(a.Files, func(i, j int) bool { return a.Files[i].Path < a.Files[j].Path })
	return nil
}

func prepareComposerDependencies(ctx context.Context, a Artifact, e PlanExecution, locked bool, run interpretedRunner) error {
	if err := preflightComposerManifest(ctx, a, e); err != nil {
		return err
	}
	_, hasDist := fileByPath(a, "composer-dist.lock.json")
	if locked && hasDist {
		if _, err := preflightComposer(ctx, a, e); err != nil {
			return err
		}
	}
	phar, err := verifyInterpretedCompanion(ctx, e, "composer_phar")
	if err != nil {
		return err
	}
	for name := range e.Environment.Tools {
		if strings.HasPrefix(name, "php_ext_") {
			if _, err = verifyInterpretedCompanion(ctx, e, name); err != nil {
				return err
			}
		}
	}
	args, err := stackmanager.PHPComposerCapabilityArguments(e.Environment)
	if err != nil {
		return err
	}
	output, err := run(ctx, a, e, e.Environment.Executable, args...)
	if err != nil {
		return fmt.Errorf("PHP capability probe: %s: %w", output, err)
	}
	if err = stackmanager.ValidatePHPComposerCapabilities([]byte(output)); err != nil {
		return err
	}
	prefix, err := stackmanager.PHPComposerArguments(e.Environment)
	if err != nil {
		return err
	}
	prefix = append(prefix, phar)
	if !locked {
		online := context.WithValue(ctx, dependencyResolutionNetworkKey{}, true)
		args = append(append([]string{}, prefix...), "update", "--no-install", "--no-dev", "--prefer-dist", "--no-interaction", "--no-progress", "--no-plugins", "--no-scripts")
		output, err = run(online, a, e, e.Environment.Executable, args...)
		if err != nil {
			return fmt.Errorf("Composer resolution: %s: %w", output, err)
		}
	}
	if !locked || !hasDist {
		raw, err := readRegular(ctx, filepath.Join(a.TreeDir, "composer.lock"), 4<<20)
		if err != nil {
			return err
		}
		var value struct {
			Packages []struct {
				Name, Type, Version string
				Dist                struct{ Type, URL string }
			}
		}
		if err = json.Unmarshal(raw, &value); err != nil {
			return err
		}
		if len(value.Packages) > 2048 {
			return fmt.Errorf("Composer package count exceeds limit")
		}
		lock := plannedDependencyLock{Schema: "mdx-download-lock/1", Artifacts: []plannedDependencyArtifact{}}
		var total int64
		for i, p := range value.Packages {
			if p.Dist.Type != "zip" || (p.Type != "" && p.Type != "library") || p.Version == "" || strings.Contains(strings.ToLower(p.Version), "dev") {
				return fmt.Errorf("Composer preparation requires stable registry ZIP libraries")
			}
			digest, size, err := captureDependencyDigest(ctx, p.Dist.URL, nil)
			if err != nil {
				return err
			}
			total += size
			if total > 1<<30 {
				return fmt.Errorf("Composer distribution closure exceeds 1GiB")
			}
			lock.Artifacts = append(lock.Artifacts, plannedDependencyArtifact{Path: fmt.Sprintf("package-%d.zip", i), URL: p.Dist.URL, SHA256: digest})
		}
		if err = writeDependencyLock(a.TreeDir, "composer-dist.lock.json", lock); err != nil {
			return err
		}
		// Only host-generated lock bytes enter the new private source index.
		a.Files = append([]File(nil), a.Files...)
		if err = indexDependencyLocks(ctx, &a, dependencyLockNames(e.Spec.ProfileID)); err != nil {
			return err
		}
	}
	if _, err = preflightComposer(ctx, a, e); err != nil {
		return err
	}
	// Composer validates the genuine content-hash against the authored manifest.
	output, err = run(ctx, a, e, e.Environment.Executable, append(append([]string{}, prefix...), "validate", "--strict", "--no-check-all", "--no-check-publish", "--no-interaction", "--no-plugins")...)
	if err != nil {
		return fmt.Errorf("Composer lock validation: %s: %w", output, err)
	}
	if locked && hasDist {
		input, err := preflightComposer(ctx, a, e)
		if err != nil {
			return err
		}
		if err = downloadPlannedDependencies(ctx, filepath.Join(filepath.Dir(a.DexPath), "verified-dist"), input.Downloads, nil); err != nil {
			return err
		}
	}
	if _, err = verifyInterpretedCompanion(ctx, e, "composer_phar"); err != nil {
		return err
	}
	for name := range e.Environment.Tools {
		if strings.HasPrefix(name, "php_ext_") {
			if _, err = verifyInterpretedCompanion(ctx, e, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func captureDependencyDigest(ctx context.Context, address string, client *http.Client) (string, int64, error) {
	if err := plannedDependencyURL(address); err != nil {
		return "", 0, err
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	copyClient := *client
	copyClient.Jar = nil
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 6 {
			return fmt.Errorf("too many dependency redirects")
		}
		return plannedDependencyURL(req.URL.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "Multidex-Dependency-Preparation/1")
	response, err := copyClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("dependency download returned HTTP%d", response.StatusCode)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(response.Body, (128<<20)+1))
	if err == nil {
		err = ctx.Err() // a cancelled stream can end like a complete one
	}
	if err != nil {
		return "", n, err
	}
	if n > 128<<20 {
		return "", n, fmt.Errorf("dependency archive exceeds128MiB")
	}
	return hex.EncodeToString(hash.Sum(nil)), n, nil
}

func writeDependencyLock(root, name string, lock plannedDependencyLock) error {
	raw, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	if _, err = decodePlannedDependencyLock(raw); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), append(raw, '\n'), 0600)
}

func preflightJVMPreparation(ctx context.Context, a Artifact, e PlanExecution, locked bool) error {
	tool, build := "maven_launcher", "pom.xml"
	if e.Spec.ProfileID == "multidex.jvm/gradle-http" {
		tool, build = "gradle_launcher", "build.gradle"
	}
	if _, err := verifyInterpretedCompanion(ctx, e, tool); err != nil {
		return err
	}
	if _, err := verifyInterpretedCompanion(ctx, e, "java"); err != nil {
		return err
	}
	if err := verifyJVMProfileTools(ctx, e); err != nil {
		return err
	}
	if _, ok := fileByPath(a, build); !ok {
		if build != "build.gradle" {
			return fmt.Errorf("include %s", build)
		}
		build = "build.gradle.kts"
	}
	raw, err := readInterpretedSource(ctx, a, build)
	if err != nil {
		return err
	}
	if build == "pom.xml" {
		decoder := xml.NewDecoder(strings.NewReader(string(raw)))
		for {
			token, err := decoder.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if start, ok := token.(xml.StartElement); ok {
				switch start.Name.Local {
				case "repositories", "pluginRepositories", "modules", "extensions":
					return fmt.Errorf("automatic Maven dependency preparation currently requires a single Maven Central project without %s", start.Name.Local)
				}
			}
		}
	}
	for _, file := range a.Files {
		for _, part := range strings.Split(file.Path, "/") {
			if part == ".gradle" || part == ".mvn" || part == "target" || part == "buildSrc" || part == ".m2" {
				return fmt.Errorf("authored JVM input contains generated/ambient path %s", part)
			}
		}
	}
	if locked {
		raw, err = readInterpretedSource(ctx, a, dependencyLockNames(e.Spec.ProfileID)[0])
		if err != nil {
			return err
		}
		if build == "pom.xml" {
			_, err = decodePlannedDependencyLock(raw)
			return err
		}
		metadata, err := readInterpretedSource(ctx, a, "gradle/verification-metadata.xml")
		if err != nil {
			return err
		}
		return validateGradleLocks(raw, metadata)
	}
	return nil
}

func prepareJVMDependencies(ctx context.Context, a Artifact, e PlanExecution, locked bool, run interpretedRunner) error {
	if err := preflightJVMPreparation(ctx, a, e, locked); err != nil {
		return err
	}
	work := filepath.Dir(a.DexPath)
	var args []string
	if e.Spec.ProfileID == "multidex.jvm/maven-http" {
		repo := filepath.Join(work, "maven-repository")
		if locked {
			raw, err := readInterpretedSource(ctx, a, "maven.lock.json")
			if err != nil {
				return err
			}
			lock, err := decodePlannedDependencyLock(raw)
			if err != nil {
				return err
			}
			if err = downloadPlannedDependencies(ctx, repo, lock, nil); err != nil {
				return err
			}
		}
		launcher := e.Environment.Tools["maven_launcher"].Path
		home := filepath.Dir(filepath.Dir(launcher))
		settings := filepath.Join(work, "settings.xml")
		// Mirror transitive repository declarations too; captured paths therefore
		// have one honest repository origin instead of guessed download URLs.
		body := `<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0"><mirrors><mirror><id>central</id><mirrorOf>*</mirrorOf><url>https://repo.maven.apache.org/maven2/</url></mirror></mirrors></settings>`
		if err := os.WriteFile(settings, []byte(body), 0600); err != nil {
			return err
		}
		args = []string{"-Xmx512m", "-Dmaven.home=" + home, "-Dclassworlds.conf=" + filepath.Join(home, "bin", "m2.conf"), "-Dmaven.multiModuleProjectDirectory=" + a.TreeDir, "-Dmaven.repo.local=" + repo, "-cp", launcher, "org.codehaus.plexus.classworlds.launcher.Launcher", "--batch-mode", "--strict-checksums", "--no-transfer-progress", "--settings", settings, "--global-settings", settings, "-DskipTests", "-Dmaven.test.skip=true", "package", "org.apache.maven.plugins:maven-dependency-plugin:3.9.0:copy-dependencies", "-DincludeScope=runtime", "-DoutputDirectory=" + filepath.Join(work, "runtime-lib")}
		if locked {
			args = append(args, "--offline")
		}
		output, err := run(ctx, a, e, e.Environment.Tools["java"].Path, args...)
		if err != nil {
			return fmt.Errorf("Maven dependency preparation: %s: %w", output, err)
		}
		if !locked {
			lock, err := captureMavenRepository(ctx, repo)
			if err != nil {
				return err
			}
			if err = writeDependencyLock(a.TreeDir, "maven.lock.json", lock); err != nil {
				return err
			}
		}
	} else {
		launcher := e.Environment.Tools["gradle_launcher"].Path
		home := filepath.Dir(filepath.Dir(launcher))
		init := filepath.Join(work, "dependency.init.gradle")
		policy := `import org.gradle.api.artifacts.dsl.LockMode
allprojects { p ->
 p.configurations.configureEach { resolutionStrategy.activateDependencyLocking() }
 p.dependencyLocking.lockMode = LockMode.STRICT
}
gradle.projectsEvaluated { if (!gradle.rootProject.subprojects.empty || !gradle.includedBuilds.empty) throw new GradleException('This profile requires one application project') }
`
		if err := os.WriteFile(init, []byte(policy), 0600); err != nil {
			return err
		}
		args = []string{"-Xmx512m", "-Dorg.gradle.java.home=" + filepath.Dir(filepath.Dir(e.Environment.Executable)), "-Dorg.gradle.java.installations.auto-download=false", "-Dorg.gradle.java.installations.auto-detect=false", "-cp", filepath.Join(home, "lib", "*"), "org.gradle.launcher.GradleMain", "--no-daemon", "--max-workers=2", "--console=plain", "--gradle-user-home", filepath.Join(work, "gradle-home"), "--project-cache-dir", filepath.Join(work, "gradle-cache"), "--init-script", init, "-Pkotlin.compiler.execution.strategy=in-process"}
		if locked {
			args = append(args, "--dependency-verification=strict")
		} else {
			args = append(args, "--write-locks", "--write-verification-metadata", "sha256")
		}
		args = append(args, "installDist")
		output, err := run(ctx, a, e, e.Environment.Tools["java"].Path, args...)
		if err != nil {
			return fmt.Errorf("Gradle dependency preparation: %s: %w", output, err)
		}
		lock, err := readRegular(ctx, filepath.Join(a.TreeDir, "gradle.lockfile"), 4<<20)
		if err != nil {
			return err
		}
		metadata, err := readRegular(ctx, filepath.Join(a.TreeDir, "gradle", "verification-metadata.xml"), 4<<20)
		if err != nil {
			return err
		}
		if err = validateGradleLocks(lock, metadata); err != nil {
			return err
		}
	}
	return verifyJVMProfileTools(ctx, e)
}

func captureMavenRepository(ctx context.Context, root string) (plannedDependencyLock, error) {
	lock := plannedDependencyLock{Schema: "mdx-download-lock/1", Artifacts: []plannedDependencyArtifact{}}
	var total int64
	err := filepath.WalkDir(root, func(file string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("Maven repository contains a link")
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".pom") && !strings.HasSuffix(d.Name(), ".jar") {
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.Contains(strings.ToUpper(rel), "SNAPSHOT") {
			return fmt.Errorf("Maven dependency preparation requires stable releases")
		}
		digest, size, err := digestRegular(ctx, file, 128<<20)
		if err != nil {
			return err
		}
		total += size
		if total > 1<<30 || len(lock.Artifacts) >= 4096 {
			return fmt.Errorf("Maven dependency closure exceeds its bounds")
		}
		lock.Artifacts = append(lock.Artifacts, plannedDependencyArtifact{Path: rel, URL: "https://repo.maven.apache.org/maven2/" + rel, SHA256: digest})
		return nil
	})
	sort.Slice(lock.Artifacts, func(i, j int) bool { return lock.Artifacts[i].Path < lock.Artifacts[j].Path })
	if err == nil && len(lock.Artifacts) == 0 {
		err = fmt.Errorf("Maven produced no captured dependency closure")
	}
	return lock, err
}
