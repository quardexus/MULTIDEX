// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
)

const probeOutputLimit = 64 << 10

type boundedOutput struct {
	bytes.Buffer
	limit int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	room := b.limit - b.Len()
	if room > 0 {
		if room > n {
			room = n
		}
		_, _ = b.Buffer.Write(p[:room])
	}
	return n, nil
}

func fileHash(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("executable is not a regular file")
	}
	if info.Size() > 512<<20 {
		return "", fmt.Errorf("executable exceeds integrity-check limit")
	}
	h := sha256.New()
	buf := make([]byte, 128<<10)
	for {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		n, e := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return "", e
		}
	}
	after, err := f.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", fmt.Errorf("executable changed during integrity check")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ProbeExecutable executes only the selected provider's version query. It
// resolves symlinks once and records the actual executable's path and digest.
func ProbeExecutable(ctx context.Context, p Provider, executable string, host Target) (Environment, error) {
	if !filepath.IsAbs(executable) {
		return Environment{}, &Failure{Code: "invalid_executable", Message: "Select an absolute executable path."}
	}
	// rustup shims retain the same bytes while the selected toolchain changes.
	// Resolve the actual SDK before hashing; invoke the original rustc name so
	// a symlink to rustup does not change its argv[0] dispatch role.
	if p.ID == "multidex.rust" {
		resolved, err := resolveRustSDKExecutable(ctx, executable, host)
		if err != nil {
			return Environment{}, err
		}
		executable = resolved
	}
	real, err := canonicalToolExecutable(executable)
	if err != nil {
		return Environment{}, &Failure{Code: "executable_unavailable", Message: err.Error()}
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return Environment{}, err
	}
	digest, err := fileHash(ctx, real)
	if err != nil {
		return Environment{}, &Failure{Code: "executable_unavailable", Message: err.Error()}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	versionArgs := p.VersionArgs
	if p.ID == "multidex.cpp" && host.OS == "windows" && strings.EqualFold(filepath.Base(real), "cl.exe") {
		versionArgs = []string{"/?"}
	}
	cmd := exec.Command(real, versionArgs...)
	output := &boundedOutput{limit: probeOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.WaitDelay = time.Second
	err = processguard.Run(probeCtx, cmd)
	if ctx.Err() != nil {
		return Environment{}, ctx.Err()
	}
	runtimeOnly := false
	if err != nil && p.ID == "multidex.dotnet" && probeCtx.Err() == nil {
		// A framework-dependent application can use a runtime-only host. It
		// must not become a build environment merely because dotnet exists.
		output.Reset()
		runtimeCmd := exec.Command(real, "--list-runtimes")
		runtimeCmd.Stdout = output
		runtimeCmd.Stderr = &boundedOutput{limit: probeOutputLimit}
		runtimeCmd.WaitDelay = time.Second
		err = processguard.Run(probeCtx, runtimeCmd)
		if err == nil {
			version := listedDotnetCoreVersion(output.String())
			if version == "" {
				err = fmt.Errorf("no supported .NET shared runtime was reported")
			} else {
				output.Reset()
				_, _ = output.WriteString(version)
				runtimeOnly = true
			}
		}
	}
	if err != nil {
		return Environment{}, &Failure{Code: "probe_failed", Message: fmt.Sprintf("%s version query failed: %v", p.Name, err)}
	}
	pattern, err := regexp.Compile(p.VersionPattern)
	if err != nil {
		return Environment{}, &Failure{Code: "invalid_provider", Message: "Invalid provider version expression."}
	}
	match := pattern.FindStringSubmatch(output.String())
	if len(match) < 2 || len(match[1]) > 128 {
		return Environment{}, &Failure{Code: "version_unknown", Message: "The executable did not report a recognizable runtime version."}
	}
	if p.ID == "multidex.node" {
		identity := &boundedOutput{limit: probeOutputLimit}
		identityCmd := exec.Command(real, "-p", `JSON.stringify({version:process.version,platform:process.platform,arch:process.arch})`)
		identityCmd.Stdout = identity
		identityCmd.Stderr = &boundedOutput{limit: probeOutputLimit}
		identityCmd.WaitDelay = time.Second
		if err := processguard.Run(probeCtx, identityCmd); err != nil {
			return Environment{}, &Failure{Code: "runtime_identity_unknown", Message: "Node could not report its operating system and architecture: " + err.Error()}
		}
		if err := validateNodeIdentity(identity.Bytes(), match[1], host); err != nil {
			return Environment{}, err
		}
	}
	after, err := fileHash(ctx, real)
	if err != nil || after != digest {
		return Environment{}, &Failure{Code: "executable_changed", Message: "The executable changed during discovery; repeat the scan."}
	}
	companions, err := discoverCompanions(ctx, p.ID, real, host)
	if err != nil {
		return Environment{}, err
	}
	nativeSDK, err := discoverNativeSDK(ctx, p.ID, real, host)
	if err != nil {
		return Environment{}, err
	}
	identity := probedEnvironmentIdentity(p.ID, real, digest, nativeSDK)
	identity = environmentProfileIdentity(identity, companions)
	if runtimeOnly {
		if !DotnetRuntimeAvailable(Environment{ProviderID: p.ID, Tools: companions}, "dotnet", match[1]) {
			return Environment{}, &Failure{Code: "runtime_identity_unknown", Message: "The reported .NET shared runtime does not match the selected host's framework files."}
		}
		identity = sha256.Sum256(append(identity[:], []byte("runtime-only")...))
	}
	return Environment{ID: "env-" + hex.EncodeToString(identity[:16]), ProviderID: p.ID, Version: match[1], Executable: real, SHA256: digest, Source: "system", Target: host.ID(), Status: "ready", InstalledAt: time.Now().UTC(), UsedBy: []string{}, AllowedActions: []AllowedAction{}, Tools: companions, NativeSDK: nativeSDK, RuntimeOnly: runtimeOnly}, nil
}

func probedEnvironmentIdentity(provider, executable, digest string, sdk *NativeSDK) [32]byte {
	identity := provider + "\x00" + executable + "\x00" + digest
	if sdk != nil {
		// Preserve legacy identities without native evidence. A different pinned
		// linker/OS SDK must never silently replace a still leased environment.
		data, _ := json.Marshal(sdk)
		identity += "\x00" + string(data)
	}
	return sha256.Sum256([]byte(identity))
}

// CandidateExecutables supplements the process PATH for desktop launches.
// It never modifies the user's system PATH or shell startup files.
func CandidateExecutables(p Provider) []string {
	seen := map[string]bool{}
	result := []string{}
	add := func(name string) {
		if name == "" {
			return
		}
		if absolute, err := filepath.Abs(name); err == nil {
			name = absolute
		} else {
			return
		}
		key := name
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seen[key] || appleToolStub(name) {
			return
		}
		info, err := os.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		seen[key] = true
		result = append(result, name)
	}
	for _, name := range p.ExecutableNames {
		if executable, err := exec.LookPath(name); err == nil {
			add(executable)
		}
	}
	dirs := append(filepath.SplitList(os.Getenv("PATH")), desktopToolDirectories()...)
	if p.ID == "multidex.node" {
		dirs = append(dirs, nvmToolDirectories()...)
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			continue
		}
		for _, name := range p.ExecutableNames {
			if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
				name += ".exe"
			}
			add(filepath.Join(dir, name))
		}
	}
	sort.Strings(result)
	return result
}

// appleToolStub reports a placeholder of macOS: without the Command Line Tools
// running it only opens the system's offer to install them.
func appleToolStub(name string) bool {
	if runtime.GOOS != "darwin" || filepath.Dir(name) != "/usr/bin" || !slices.Contains([]string{"python3", "clang++", "g++"}, filepath.Base(name)) {
		return false
	}
	return !commandLineToolsInstalled()
}

var commandLineToolsInstalled = func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	folder, err := exec.CommandContext(ctx, "/usr/bin/xcode-select", "-p").Output()
	if err != nil {
		return false
	}
	info, err := os.Stat(strings.TrimSpace(string(folder)))
	return err == nil && info.IsDir()
}

func commonToolDirectories() []string {
	userDir, _ := os.UserHomeDir()
	return []string{filepath.Join(userDir, ".local", "bin"), filepath.Join(userDir, ".cargo", "bin"), filepath.Join(userDir, ".dotnet"), filepath.Join(userDir, "go", "bin"), "/usr/local/bin", "/usr/local/go/bin", "/opt/homebrew/bin", "/usr/bin"}
}
