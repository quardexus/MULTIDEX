// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const acquireMetadataLimit int64 = 16 << 20
const acquireMetadataTimeout = 60 * time.Second

// A slow CDN or a dropped connection must not fail a whole SDK install on its first metadata read.
var acquireMetadataAttempts, acquireMetadataBackoff = 3, 2 * time.Second

const acquireArchiveLimit int64 = 2 << 30
const acquireExpandedLimit int64 = 8 << 30
const acquireFileLimit int64 = 512 << 20
const acquireEntryLimit = 120000
const managedReceiptLimit = 1 << 20

type ManagedAcquireOptions struct {
	Client *http.Client
	// RunAdapter must bound stdout and kill the complete child process tree on
	// cancellation. The command is an exact executable and argv, never a shell.
	RunAdapter func(context.Context, string, []string, []byte, string) ([]byte, error)
	// Bootstrap resolves the validated dependency DAG through the manager's
	// durable operations. Acquisition never silently installs dependencies.
	Bootstrap func(context.Context, Provider) ([]Environment, error)
	Probe     func(context.Context, Provider, string, Target) (Environment, error)
}

type ManagedAcquirer struct {
	host       Target
	options    ManagedAcquireOptions
	mu         sync.Mutex
	flightMu   sync.Mutex
	flights    map[string]*acquisitionFlight
	nextWaiter uint64
}

func NewManagedAcquirer(host Target, options ManagedAcquireOptions) *ManagedAcquirer {
	if options.Client == nil {
		var transport http.RoundTripper
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := base.Clone()
			cloned.ResponseHeaderTimeout = acquireMetadataTimeout
			transport = cloned
		}
		options.Client = &http.Client{Timeout: 30 * time.Minute, Transport: transport}
	}
	if options.Probe == nil {
		options.Probe = ProbeExecutable
	}
	if options.RunAdapter == nil {
		options.RunAdapter = runAcquisitionAdapter
	}
	return &ManagedAcquirer{host: host, options: options}
}

func (a *ManagedAcquirer) Availability(p Provider, host Target) AllowedAction {
	result := AllowedAction{Name: "prepare", Allowed: false}
	if a == nil || host != a.host || !ValidTarget(host.ID()) {
		result.ReasonCode = "unsupported_host"
		result.Message = "This environment must be prepared on its actual target host."
		return result
	}
	if !p.Builtin {
		if p.Adapter == nil || a.options.RunAdapter == nil {
			result.ReasonCode = "adapter_unavailable"
			result.Message = "Attach a verified provider adapter and enable its guarded preparation executor."
			return result
		}
		if len(p.Bootstrap) > 0 && a.options.Bootstrap == nil {
			result.ReasonCode = "bootstrap_required"
			result.Message = "Prepare this provider's declared bootstrap environments first."
			return result
		}
		result.Allowed = true
		return result
	}
	switch p.ID {
	case "multidex.go", "multidex.node", "multidex.python", "multidex.dotnet", "multidex.jvm", "multidex.rust":
		result.Allowed = true
	case "multidex.php":
		if host.OS == "windows" && host.Arch == "amd64" {
			result.Allowed = true
			result.Message = "PHP's official archive requires the matching Microsoft Visual C++ runtime."
		} else {
			result.ReasonCode = "native_sdk_required"
			result.Message = "Attach a PHP runtime with the required extensions from this OS's package manager; a verified portable archive is unavailable for this target."
		}
	case "multidex.cpp":
		result.ReasonCode = "native_sdk_required"
		result.Message = "Attach a C/C++ compiler plus CMake and this OS's SDK/linker (Windows Build Tools, macOS Command Line Tools, or Linux development packages). A compiler alone does not establish a usable CMake toolchain."
	case "multidex.web":
		result.ReasonCode = "not_required"
		result.Message = "Web does not require an external runtime or SDK."
	default:
		result.ReasonCode = "unknown_provider"
		result.Message = "No acquisition recipe is registered for this provider."
	}
	return result
}

type acquisitionArtifact struct {
	Version           string `json:"version"`
	URL               string `json:"url"`
	Algorithm         string `json:"hash_algorithm"`
	Hash              string `json:"hash"`
	Format            string `json:"format"`
	Executable        string `json:"executable,omitempty"`
	MetadataURL       string `json:"metadata_url"`
	MetadataSHA256    string `json:"metadata_sha256"`
	Vendor            string `json:"vendor"`
	RustTarget        string `json:"rust_target,omitempty"`
	Custom            bool   `json:"custom,omitempty"`
	allowCaseDistinct bool
}

func (a *ManagedAcquirer) acquireOne(ctx context.Context, p Provider, version, managedRoot string, progress func(string, Progress)) (environment Environment, resultErr error) {
	if allowed := a.Availability(p, a.host); !allowed.Allowed {
		return Environment{}, &Failure{Code: allowed.ReasonCode, Message: allowed.Message}
	}
	if !filepath.IsAbs(managedRoot) {
		return Environment{}, &Failure{Code: "invalid_storage", Message: "Managed environment storage must be absolute."}
	}
	if err := validateAcquireVersion(version); err != nil {
		return Environment{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if progress == nil {
		progress = func(string, Progress) {}
	}
	if err := os.MkdirAll(managedRoot, 0700); err != nil {
		return Environment{}, err
	}
	if err := acquireRealDirectory(managedRoot); err != nil {
		return Environment{}, err
	}
	if cached, err := a.existingAcquisition(ctx, p, version, managedRoot); err == nil {
		progress("ready", Progress{})
		return cached, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Environment{}, err
	}
	progress("resolving", Progress{})
	artifact, err := a.resolveArtifact(ctx, p, version)
	if err != nil {
		return Environment{}, err
	}
	if err := validateArtifact(artifact); err != nil {
		return Environment{}, err
	}
	tooling, err := a.resolveProfileTooling(ctx, p)
	if err != nil {
		return Environment{}, err
	}
	identity := acquisitionIdentity(p, artifact, a.host, tooling)
	final := filepath.Join(managedRoot, "sdk-"+identity)
	// Serialize activation/reuse, not network downloads for unrelated SDKs.
	a.mu.Lock()
	existing, existsErr := a.existing(ctx, p, artifact, final)
	a.mu.Unlock()
	if existsErr == nil {
		return existing, nil
	}
	if !errors.Is(existsErr, os.ErrNotExist) {
		return Environment{}, existsErr
	}
	stage, err := os.MkdirTemp(managedRoot, ".staging-")
	if err != nil {
		return Environment{}, err
	}
	defer func() {
		if stage != "" {
			if cleanupErr := acquireRemoveStage(managedRoot, stage); cleanupErr != nil {
				resultErr = errors.Join(&Failure{Code: "acquisition_outcome_unknown", Message: "Preparation stopped but its owned staging cleanup could not be confirmed."}, resultErr, cleanupErr)
			}
		}
	}()
	archive := filepath.Join(stage, "download")
	if err := a.download(ctx, artifact, archive, progress); err != nil {
		return Environment{}, err
	}
	tree := filepath.Join(stage, "tree")
	if err := os.Mkdir(tree, 0700); err != nil {
		return Environment{}, err
	}
	progress("extracting", Progress{})
	extractArtifact := artifact
	extractArtifact.allowCaseDistinct = a.host.OS == "linux"
	if err := extractAcquisition(ctx, archive, tree, extractArtifact); err != nil {
		return Environment{}, err
	}
	executable, err := findAcquiredExecutable(tree, p, a.host, artifact.Executable)
	if err != nil {
		return Environment{}, err
	}
	progress("verifying", Progress{})
	verified, err := a.options.Probe(ctx, p, executable, a.host)
	if err != nil {
		return Environment{}, err
	}
	if !acquireVersionMatches(artifact.Version, verified.Version) {
		return Environment{}, &Failure{Code: "version_mismatch", Message: "The downloaded executable reports a different version than its verified release metadata."}
	}
	if err := a.installProfileTooling(ctx, tree, &verified, tooling, progress); err != nil {
		return Environment{}, err
	}
	rel, err := filepath.Rel(tree, verified.Executable)
	if err != nil || !acquireContained(tree, verified.Executable) {
		return Environment{}, &Failure{Code: "invalid_executable", Message: "The runtime executable escaped managed staging."}
	}
	receipt := managedReceipt{Schema: Schema, ProviderID: p.ID, Version: verified.Version, Target: a.host.ID(), Executable: filepath.ToSlash(rel), SHA256: verified.SHA256}
	receipt.NativeSDK = cloneNativeSDK(verified.NativeSDK)
	receipt.Tools = map[string]ToolExecutable{}
	for name, tool := range verified.Tools {
		if !acquireContained(tree, tool.Path) {
			return Environment{}, &Failure{Code: "incomplete_toolchain", Message: "A managed SDK companion resolved outside its immutable installation: " + name}
		}
		companionRel, err := filepath.Rel(tree, tool.Path)
		if err != nil {
			return Environment{}, err
		}
		stored := tool
		stored.Path = filepath.ToSlash(companionRel)
		receipt.Tools[name] = stored
	}
	raw, _ := json.Marshal(receipt)
	if err := securematerial.WriteRecord(filepath.Join(tree, ".multidex-environment.json"), raw, managedReceiptLimit); err != nil {
		return Environment{}, err
	}
	// URL queries can contain signed download credentials. Preserve public
	// provenance and hashes without retaining temporary credentials.
	provenance := artifact
	provenance.URL = acquirePublicURL(provenance.URL)
	provenance.MetadataURL = acquirePublicURL(provenance.MetadataURL)
	raw, _ = json.Marshal(provenance)
	if err := securematerial.WriteRecord(filepath.Join(tree, ".multidex-provenance.json"), raw, 64<<10); err != nil {
		return Environment{}, err
	}
	if err := writeAcquisitionCache(ctx, tree, p, a.host, provenance, tooling); err != nil {
		return Environment{}, err
	}
	if err := ctx.Err(); err != nil {
		return Environment{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if prior, err := a.existing(ctx, p, artifact, final); err == nil {
		return prior, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Environment{}, err
	}
	progress("activating", Progress{})
	if err := ctx.Err(); err != nil {
		return Environment{}, err
	}
	if err := os.Rename(tree, final); err != nil {
		return Environment{}, err
	}
	if err := securematerial.SyncDirectory(managedRoot); err != nil {
		return Environment{}, &Failure{Code: "acquisition_outcome_unknown", Message: "The SDK was renamed but activation durability could not be confirmed. Reconcile this exact operation before retrying."}
	}
	verified.Executable = filepath.Join(final, rel)
	verified.Source = "managed"
	for name, tool := range verified.Tools {
		tool.Path = filepath.Join(final, filepath.FromSlash(receipt.Tools[name].Path))
		verified.Tools[name] = tool
	}
	envIdentity := environmentProfileIdentity(probedEnvironmentIdentity(p.ID, verified.Executable, verified.SHA256, verified.NativeSDK), verified.Tools)
	verified.ID = "env-" + hex.EncodeToString(envIdentity[:16])
	return verified, nil
}

func acquireEnvironmentID(provider, executable, digest string) string {
	h := sha256.Sum256([]byte(provider + "\x00" + executable + "\x00" + digest))
	return "env-" + hex.EncodeToString(h[:16])
}
func acquirePublicURL(value string) string {
	u, err := url.Parse(value)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}
func acquireContained(root, value string) bool {
	rel, err := filepath.Rel(root, value)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
func acquireRealDirectory(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return &Failure{Code: "invalid_storage", Message: "Managed storage contains an unexpected link or non-directory."}
	}
	return nil
}
func acquireRemoveStage(root, stage string) error {
	if !acquireContained(root, stage) || filepath.Dir(stage) != filepath.Clean(root) || !strings.HasPrefix(filepath.Base(stage), ".staging-") {
		return errors.New("refusing cleanup outside owned staging")
	}
	if err := acquireRealDirectory(stage); err != nil {
		return err
	}
	return os.RemoveAll(stage)
}

func (a *ManagedAcquirer) existing(ctx context.Context, p Provider, artifact acquisitionArtifact, dir string) (Environment, error) {
	if err := acquireRealDirectory(dir); err != nil {
		return Environment{}, err
	}
	raw, err := securematerial.ReadRecord(filepath.Join(dir, ".multidex-environment.json"), managedReceiptLimit)
	if err != nil {
		return Environment{}, &Failure{Code: "invalid_ownership", Message: "Existing SDK installation has no valid ownership receipt."}
	}
	var receipt managedReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.Schema != Schema || receipt.ProviderID != p.ID || receipt.Target != a.host.ID() || !acquireVersionMatches(artifact.Version, receipt.Version) {
		return Environment{}, &Failure{Code: "invalid_ownership", Message: "Existing SDK ownership differs from the selected release."}
	}
	path := filepath.Join(dir, filepath.FromSlash(receipt.Executable))
	if !acquireContained(dir, path) {
		return Environment{}, &Failure{Code: "invalid_ownership", Message: "Existing SDK executable escapes its owned root."}
	}
	// Verify the recorded executable and companions before executing a probe.
	if digest, err := fileHash(ctx, path); err != nil || digest != receipt.SHA256 {
		return Environment{}, &Failure{Code: "environment_changed", Message: "The managed SDK executable changed after activation."}
	}
	for name, saved := range receipt.Tools {
		toolPath := filepath.Join(dir, filepath.FromSlash(saved.Path))
		if !acquireContained(dir, toolPath) {
			return Environment{}, &Failure{Code: "invalid_ownership", Message: "The managed SDK companion escapes its owned root: " + name}
		}
		if digest, err := fileHash(ctx, toolPath); err != nil || digest != saved.SHA256 {
			return Environment{}, &Failure{Code: "environment_changed", Message: "The managed SDK companion changed after activation: " + name}
		}
	}
	verified, err := a.options.Probe(ctx, p, path, a.host)
	if err != nil {
		return Environment{}, err
	}
	if verified.SHA256 != receipt.SHA256 || verified.Version != receipt.Version || !acquireContained(dir, verified.Executable) {
		return Environment{}, &Failure{Code: "environment_changed", Message: "The managed SDK changed after activation."}
	}
	if !reflect.DeepEqual(verified.NativeSDK, receipt.NativeSDK) {
		return Environment{}, &Failure{Code: "environment_changed", Message: "The external native SDK differs from the recorded acquisition. Probe the current toolchain explicitly."}
	}
	if len(receipt.Tools) != len(verified.Tools) {
		return Environment{}, &Failure{Code: "environment_changed", Message: "The managed SDK's companion set changed after activation."}
	}
	for name, tool := range verified.Tools {
		saved, ok := receipt.Tools[name]
		if !ok || !acquireContained(dir, tool.Path) || filepath.Clean(filepath.Join(dir, filepath.FromSlash(saved.Path))) != filepath.Clean(tool.Path) || saved.SHA256 != tool.SHA256 {
			return Environment{}, &Failure{Code: "environment_changed", Message: "The managed SDK companion changed after activation: " + name}
		}
	}
	verified.Source = "managed"
	return verified, nil
}

func validateArtifact(a acquisitionArtifact) error {
	if a.Version == "" || len(a.Version) > 128 || a.Format != "zip" && a.Format != "tar.gz" {
		return &Failure{Code: "invalid_release", Message: "Unsupported release version or archive format."}
	}
	want := 64
	if a.Algorithm == "sha512" {
		want = 128
	} else if a.Algorithm != "sha256" {
		return &Failure{Code: "invalid_release", Message: "Release metadata lacks a supported archive digest."}
	}
	decoded, err := hex.DecodeString(a.Hash)
	if err != nil || len(a.Hash) != want || len(decoded)*2 != want {
		return &Failure{Code: "invalid_release", Message: "Release archive digest is malformed."}
	}
	return validateAcquireURL(a.URL, a.Custom)
}
func validateAcquireURL(value string, custom bool) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Port() != "" && u.Port() != "443" {
		return &Failure{Code: "invalid_download_url", Message: "SDK download requires an HTTPS URL without embedded credentials."}
	}
	if custom {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range []string{"go.dev", "dl.google.com", "nodejs.org", "api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com", "builds.dotnet.microsoft.com", "ci.dot.net", "download.visualstudio.microsoft.com", "api.adoptium.net", "static.rust-lang.org", "windows.php.net", "downloads.php.net", "www.php.net", "getcomposer.org", "archive.apache.org", "dlcdn.apache.org", "services.gradle.org", "downloads.gradle.org"} {
		if host == allowed {
			return nil
		}
	}
	return &Failure{Code: "untrusted_download_host", Message: "Official SDK metadata redirected to an unrecognized distribution host."}
}
func (a *ManagedAcquirer) request(ctx context.Context, value string, custom bool) (*http.Response, error) {
	if err := validateAcquireURL(value, custom); err != nil {
		return nil, err
	}
	client := *a.options.Client
	prior := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 8 {
			return errors.New("too many SDK redirects")
		}
		if err := validateAcquireURL(req.URL.String(), custom); err != nil {
			return err
		}
		if prior != nil {
			return prior(req, via)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, value, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Multidex-EnvironmentManager/1")
	req.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(req)
	if err != nil {
		// net/http wraps failures with the complete URL, including a custom
		// provider's temporary query credential. Keep the underlying cause only.
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return nil, fmt.Errorf("SDK download transport failed: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, &Failure{Code: "download_unavailable", Message: fmt.Sprintf("SDK distribution returned HTTP %d.", response.StatusCode), Retryable: response.StatusCode == 429 || response.StatusCode >= 500}
	}
	return response, nil
}
func (a *ManagedAcquirer) metadata(ctx context.Context, value string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		raw, err := a.metadataOnce(ctx, value)
		if err == nil || attempt >= acquireMetadataAttempts || !retryableMetadataError(ctx, err) {
			return raw, err
		}
		timer := time.NewTimer(time.Duration(attempt) * acquireMetadataBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
	}
}

// Transport and read failures and HTTP 429/5xx are worth another read; refusals and bounds are not.
func retryableMetadataError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var failure *Failure
	if errors.As(err, &failure) {
		return failure.Retryable
	}
	return true
}

func (a *ManagedAcquirer) metadataOnce(ctx context.Context, value string) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, acquireMetadataTimeout)
	defer cancel()
	response, err := a.request(reqCtx, value, false)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.ContentLength > acquireMetadataLimit {
		return nil, &Failure{Code: "metadata_too_large", Message: "SDK release metadata exceeded its size bound."}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, acquireMetadataLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > acquireMetadataLimit {
		return nil, &Failure{Code: "metadata_too_large", Message: "SDK release metadata exceeded its size bound."}
	}
	return raw, nil
}
func (a *ManagedAcquirer) download(ctx context.Context, artifact acquisitionArtifact, file string, progress func(string, Progress)) error {
	response, err := a.request(ctx, artifact.URL, artifact.Custom)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.ContentLength > acquireArchiveLimit {
		return &Failure{Code: "archive_too_large", Message: "SDK archive exceeds the download bound."}
	}
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	var digest hash.Hash = sha256.New()
	if artifact.Algorithm == "sha512" {
		digest = sha512.New()
	}
	var total *int64
	if response.ContentLength >= 0 {
		n := response.ContentLength
		total = &n
	}
	reader := io.LimitReader(response.Body, acquireArchiveLimit+1)
	buffer := make([]byte, 128<<10)
	var count int64
	last := time.Time{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := reader.Read(buffer)
		if n > 0 {
			count += int64(n)
			if count > acquireArchiveLimit {
				return &Failure{Code: "archive_too_large", Message: "SDK archive exceeds the download bound."}
			}
			if _, err := out.Write(buffer[:n]); err != nil {
				return err
			}
			_, _ = digest.Write(buffer[:n])
			if time.Since(last) > 200*time.Millisecond {
				progress("downloading", Progress{Completed: count, Total: total})
				last = time.Now()
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	// A cancelled stream can end like a complete one.
	if err := ctx.Err(); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), artifact.Hash) {
		return &Failure{Code: "archive_integrity", Message: "The downloaded SDK does not match its release checksum; it was not extracted or executed."}
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}
