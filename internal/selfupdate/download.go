// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"
)

// ProgressFunc receives download progress: bytes written so far and the
// signed total size.
type ProgressFunc func(done, total int64)

// downloadResponseHeaderTimeout bounds connect and response headers of the
// artifact request; downloadStallLimit bounds silence on its body.
const downloadResponseHeaderTimeout = 2 * time.Minute

var downloadStallLimit = 2 * time.Minute

// The update host sometimes drops a connection in the middle of a large body,
// and a fresh request then succeeds, so a broken transfer is simply repeated
// from the start, up to downloadAttempts times in all.
var (
	downloadAttempts   = 3
	downloadRetryDelay = 3 * time.Second
)

// finalDownloadError marks a failure that repeating the same request cannot
// fix: a request that cannot be built, an HTTP status other than a temporary
// server error, bytes that disagree with the signed metadata, or a staged file
// that cannot be written. Its message is the wrapped error's.
type finalDownloadError struct{ err error }

func (e *finalDownloadError) Error() string { return e.err.Error() }
func (e *finalDownloadError) Unwrap() error { return e.err }

func finalDownload(err error) error { return &finalDownloadError{err: err} }

// temporaryHTTPStatus reports statuses a later identical request may not get.
func temporaryHTTPStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// stagedWriter marks a failure to write the staged file as final: the disk is
// full or failing, and downloading the artifact again would only stop at the
// same place. Breaks on the network side stay repeatable.
type stagedWriter struct{ f *os.File }

func (w stagedWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if err != nil {
		err = finalDownload(err)
	}
	return n, err
}

// stallGuard cancels a response whose body stops delivering bytes for limit
// while letting a slow but live stream run to completion.
type stallGuard struct {
	body    io.ReadCloser
	cancel  context.CancelFunc
	limit   time.Duration
	timer   *time.Timer
	stalled atomic.Bool
}

// NewStallGuard wraps a response body; cancel must end the request it belongs to.
func NewStallGuard(body io.ReadCloser, cancel context.CancelFunc, limit time.Duration) io.ReadCloser {
	g := &stallGuard{body: body, cancel: cancel, limit: limit}
	g.timer = time.AfterFunc(limit, func() { g.stalled.Store(true); cancel() })
	return g
}

func (g *stallGuard) Read(p []byte) (int, error) {
	n, err := g.body.Read(p)
	if n > 0 {
		g.timer.Reset(g.limit)
	}
	if err != nil && g.stalled.Load() {
		return n, fmt.Errorf("download stalled: no data received for %s", g.limit)
	}
	return n, err
}

func (g *stallGuard) Close() error {
	g.timer.Stop()
	g.cancel()
	return g.body.Close()
}

type countingWriter struct {
	done     int64
	total    int64
	progress ProgressFunc
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.done += int64(len(p))
	if c.progress != nil {
		c.progress(c.done, c.total)
	}
	return len(p), nil
}

// DownloadVerifiedWithProgress downloads the signed release into the target
// installation's portable update directory, verifies size and sha256, and
// reports byte progress through onProgress (which may be nil). The download
// runs on the caller's goroutine — run it off the UI thread.
func DownloadVerifiedWithProgress(ctx context.Context, manifest Manifest, target string, onProgress ProgressFunc) (stagedPath string, err error) {
	return downloadVerifiedWithProgress(ctx, manifest, target, onProgress, os.CreateTemp)
}

func downloadVerifiedWithProgress(
	ctx context.Context,
	manifest Manifest,
	target string,
	onProgress ProgressFunc,
	createTemp func(string, string) (*os.File, error),
) (stagedPath string, err error) {
	dir, err := PrepareArtifactDirectory(target)
	if err != nil {
		return "", err
	}
	// Every path after successful preparation owns the empty namespace it may
	// have created. A retained/concurrent artifact makes this a no-op.
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	staged, err := createTemp(dir, "."+filepath.Base(target)+".update-*")
	if err != nil {
		return "", fmt.Errorf("create update staging file: %w", err)
	}
	stagingPath := staged.Name()
	if err := ValidateArtifactPath(target, stagingPath, ArtifactUpdate); err != nil {
		_ = staged.Close()
		_ = os.Remove(stagingPath)
		return "", err
	}
	stagedPath = stagingPath
	keepStaged := false
	defer func() {
		cleanup := !keepStaged
		if closeErr := staged.Close(); closeErr != nil {
			cleanup = true
			if err == nil {
				err = closeErr
			}
		}
		if cleanup {
			if cleanupErr := RemoveStagedDownload(stagingPath); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove partial update: %w", cleanupErr))
			}
			if cleanupErr := RemoveArtifactDirectoryIfEmpty(target); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove empty update directory: %w", cleanupErr))
			}
		}
	}()

	if err := downloadVerifiedInto(ctx, manifest, staged, onProgress); err != nil {
		return "", err
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		return "", fmt.Errorf("inspect current executable permissions: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("current executable is not a regular file")
	}
	mode := info.Mode().Perm()
	if runtime.GOOS != "windows" && mode&0o100 == 0 {
		return "", errors.New("current executable is missing owner execute permission")
	}
	if err := staged.Chmod(mode); err != nil {
		return "", fmt.Errorf("set staged permissions: %w", err)
	}
	if err := staged.Sync(); err != nil {
		return "", fmt.Errorf("sync staged update: %w", err)
	}
	keepStaged = true
	return stagedPath, nil
}

// DownloadVerifiedPackage downloads a signed installer package for the system
// package manager into a new private file in dir, named from pattern the way
// os.CreateTemp names it, and rechecks size and sha256 on disk. A package is
// not a portable update: it lives outside the installation, takes no
// executable permissions, and keeps the extension its installer requires. The
// caller owns the returned file.
func DownloadVerifiedPackage(ctx context.Context, manifest Manifest, dir, pattern string, onProgress ProgressFunc) (string, error) {
	staged, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("create package staging file: %w", err)
	}
	path := staged.Name()
	err = downloadVerifiedInto(ctx, manifest, staged, onProgress)
	if err == nil {
		err = staged.Sync()
	}
	if err = errors.Join(err, staged.Close()); err == nil {
		err = VerifyStagedFile(path, manifest.Size, manifest.SHA256)
	}
	if err != nil {
		if cleanupErr := RemoveStagedDownload(path); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove partial package: %w", cleanupErr))
		}
		return "", err
	}
	return path, nil
}

// downloadVerifiedInto is shared by executable and application-bundle updates.
// Its caller owns the exclusively created private file and its cleanup; archive
// downloads must not inherit executable permissions or portable paths. A
// broken transfer is repeated from the start into the same file, with progress
// reported from zero again; cancellation and final failures are not repeated.
func downloadVerifiedInto(ctx context.Context, manifest Manifest, staged *os.File, onProgress ProgressFunc) error {
	for attempt := 1; ; attempt++ {
		err := downloadVerifiedOnce(ctx, manifest, staged, onProgress)
		var final *finalDownloadError
		if err == nil || errors.As(err, &final) || ctx.Err() != nil || attempt >= downloadAttempts {
			return err
		}
		log.Printf("Update download attempt %d of %d failed: %v; retrying", attempt, downloadAttempts, err)
		if err := staged.Truncate(0); err != nil {
			return fmt.Errorf("reset staged download for retry: %w", err)
		}
		if _, err := staged.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("reset staged download for retry: %w", err)
		}
		if onProgress != nil {
			onProgress(0, manifest.Size)
		}
		timer := time.NewTimer(downloadRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func downloadVerifiedOnce(ctx context.Context, manifest Manifest, staged *os.File, onProgress ProgressFunc) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	// Connect and headers are bounded; the artifact body is bounded by silence
	// (downloadStallLimit), not by a total wall clock. A 35 MiB release on a
	// slow link legitimately takes longer than any fixed budget, while a stream
	// that stops delivering bytes must still fail promptly.
	transport.ResponseHeaderTimeout = downloadResponseHeaderTimeout
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, manifest.URL, nil)
	if err != nil {
		return finalDownload(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download update: %w", err)
	}
	body := NewStallGuard(resp.Body, cancel, downloadStallLimit)
	defer body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("download update: unexpected HTTP status %s", resp.Status)
		if temporaryHTTPStatus(resp.StatusCode) {
			return err
		}
		return finalDownload(err)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != manifest.Size {
		return finalDownload(errors.New("download content length does not match signed metadata"))
	}

	hash := sha256.New()
	counter := &countingWriter{total: manifest.Size, progress: onProgress}
	written, err := io.Copy(io.MultiWriter(stagedWriter{staged}, hash, counter), io.LimitReader(body, manifest.Size+1))
	if err != nil {
		return fmt.Errorf("download update body: %w", err)
	}
	if written != manifest.Size {
		err := fmt.Errorf("downloaded size %d does not match signed size %d", written, manifest.Size)
		if written > manifest.Size {
			return finalDownload(err)
		}
		return err // the body ended early: a broken transfer
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != manifest.SHA256 {
		return finalDownload(errors.New("download sha256 does not match signed metadata"))
	}
	return nil
}

// VerifyStagedFile rechecks the exact portable staging file immediately before
// activation. Download verification and the later swap are separated by UI
// shutdown, so relying only on the first hash would turn intervening disk or
// filesystem corruption into an executable replacement.
func VerifyStagedFile(path string, expectedSize int64, expectedSHA256 string) error {
	return verifyDirectFile(path, expectedSize, expectedSHA256, "staged update", "signed metadata")
}

// FingerprintExecutable records the exact current executable identity before
// Swap creates its rollback copy. Callers retain the returned size and digest
// and must verify both the backup and restored target immediately before use.
func FingerprintExecutable(path string) (int64, string, error) {
	return fingerprintDirectFile(path, "update executable")
}

// VerifyExecutable rechecks an executable immediately before launching it.
func VerifyExecutable(path string, expectedSize int64, expectedSHA256 string) error {
	return verifyDirectFile(path, expectedSize, expectedSHA256, "update executable", "expected executable")
}

// VerifyRollbackBackup validates both the exact target-adjacent backup
// pathname and its exact pre-swap bytes immediately before rollback.
func VerifyRollbackBackup(target, backup string, expectedSize int64, expectedSHA256 string) error {
	if err := ValidateArtifactPath(target, backup, ArtifactBackup); err != nil {
		return err
	}
	return verifyDirectFile(backup, expectedSize, expectedSHA256, "rollback backup", "expected executable")
}

func verifyDirectFile(path string, expectedSize int64, expectedSHA256, role, expectation string) error {
	size, digest, err := fingerprintDirectFile(path, role)
	if err != nil {
		return err
	}
	if size != expectedSize {
		return fmt.Errorf("%s size %d does not match %s size %d", role, size, expectation, expectedSize)
	}
	if digest != expectedSHA256 {
		return fmt.Errorf("%s sha256 does not match %s", role, expectation)
	}
	return nil
}

func fingerprintDirectFile(path, role string) (int64, string, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return 0, "", err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return 0, "", fmt.Errorf("%s is not a direct regular file", role)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(pathInfo, openedInfo) {
		return 0, "", fmt.Errorf("%s changed while opening", role)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return 0, "", fmt.Errorf("hash %s: %w", role, err)
	}
	afterInfo, err := os.Lstat(path)
	if err != nil {
		return 0, "", err
	}
	if afterInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, afterInfo) {
		return 0, "", fmt.Errorf("%s changed while hashing", role)
	}
	return openedInfo.Size(), hex.EncodeToString(hash.Sum(nil)), nil
}

// removeStagedDownload tolerates the short Windows/SMB/antivirus lease that
// may survive Close for a few milliseconds. Cancellation must not leave a
// partial executable in the portable update directory.
func RemoveStagedDownload(path string) error {
	var lastErr error
	for attempt := 0; attempt < 80; attempt++ {
		if err := os.Remove(path); err == nil || os.IsNotExist(err) {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return lastErr
}
