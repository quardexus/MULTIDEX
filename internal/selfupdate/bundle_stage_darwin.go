// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package selfupdate

import (
	"context"
	"crypto/rand"
	"debug/macho"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

func PrepareBundleUpdate(ctx context.Context, m Manifest, opts BundleUpdateOptions, progress ProgressFunc) (*BundleUpdate, error) {
	return prepareBundleUpdate(ctx, m, opts, "", progress)
}

// PrepareBundleUpdateFromArchive is the offline equivalent, not a trust
// bypass: the complete release signature and archive bytes are revalidated.
func PrepareBundleUpdateFromArchive(ctx context.Context, m Manifest, opts BundleUpdateOptions, archivePath string) (*BundleUpdate, error) {
	if archivePath == "" {
		return nil, errors.New("application update archive path is empty")
	}
	return prepareBundleUpdate(ctx, m, opts, archivePath, nil)
}

func prepareBundleUpdate(ctx context.Context, m Manifest, opts BundleUpdateOptions, archivePath string, progress ProgressFunc) (_ *BundleUpdate, err error) {
	if err := verifyBundleManifest(m, opts); err != nil {
		return nil, err
	}
	if opts.Platform != "darwin-"+runtime.GOARCH {
		return nil, errors.New("application update architecture differs from the running host")
	}
	target, namespace, err := bundlePaths(opts.Executable)
	if err != nil {
		return nil, err
	}
	old, err := inspectBundle(ctx, target, opts.LocalVersion, opts.Platform)
	if err != nil {
		return nil, fmt.Errorf("verify current application bundle: %w", err)
	}
	if err := prepareBundleNamespace(target, namespace); err != nil {
		return nil, err
	}
	lock, err := lockBundleNamespace(namespace)
	if err != nil {
		return nil, err
	}
	u := &BundleUpdate{namespace: namespace, lock: lock}
	keep := false
	defer func() {
		if !keep {
			_ = u.Close()
		}
	}()
	if previous, e := readBundleJournal(namespace); e == nil {
		// Only a durable accepted state or proven pre-activation/rolled-back
		// state can be reclaimed. Ambiguous activation retains both bundles.
		if e = reconcileCompletedBundle(ctx, namespace, previous); e != nil {
			return nil, e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, fmt.Errorf("read existing application update: %w", e)
	}
	if err := verifyBundleIdentity(ctx, target, opts.Platform, old); err != nil {
		return nil, fmt.Errorf("current application changed before its update lock: %w", err)
	}
	stageDir, err := os.MkdirTemp(namespace, "stage-*")
	if err != nil {
		return nil, err
	}
	u.journal = bundleJournal{Schema: bundleJournalSchema, Target: target, Stage: filepath.Join(stageDir, "Multidex.app"), Platform: opts.Platform, Old: old, Phase: "prepared"}
	journalWritten := false
	defer func() {
		if !keep && !journalWritten {
			err = errors.Join(err, removeBundleStage(namespace, u.journal.Stage))
		}
	}()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	u.journal.Health = filepath.Join(namespace, "health-"+hex.EncodeToString(nonce[:]))
	archive := filepath.Join(stageDir, "update.dmg")
	f, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if archivePath == "" {
		err = downloadVerifiedInto(ctx, m, f, progress)
	} else {
		err = copyVerifiedBundleArchive(ctx, m, archivePath, f)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	if err := VerifyStagedFile(archive, m.Size, m.SHA256); err != nil {
		return nil, err
	}
	if err := unpackBundleDMG(ctx, archive, stageDir, u.journal.Stage); err != nil {
		return nil, err
	}
	u.journal.New, err = inspectBundle(ctx, u.journal.Stage, m.Version, opts.Platform)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := syncBundleTree(u.journal.Stage); err != nil {
		return nil, err
	}
	// After this write a crash leaves enough identity to distinguish either
	// side of exchange. Never delete that journal on an uncertain write result.
	journalWritten = true
	if err := writeBundleJournal(namespace, u.journal); err != nil {
		return nil, err
	}
	keep = true
	return u, nil
}

func copyVerifiedBundleArchive(ctx context.Context, m Manifest, src string, dst *os.File) error {
	if err := VerifyStagedFile(src, m.Size, m.SHA256); err != nil {
		return err
	}
	i, err := os.Lstat(src)
	if err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(i, opened) {
		return errors.New("application update archive changed while opening")
	}
	buf := make([]byte, 128<<10)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, e := f.Read(buf)
		written += int64(n)
		if written > m.Size {
			return errors.New("application update archive grew during copy")
		}
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
	}
	if written != m.Size {
		return errors.New("application update archive size changed during copy")
	}
	return nil // the private destination is independently SHA-verified next
}

func bundleCommand(ctx context.Context, timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// Command output is deliberately not included: hdiutil may print unrelated
	// mount metadata, and codesign may print local signing identities.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func unpackBundleDMG(ctx context.Context, archive, stageDir, destination string) (err error) {
	mount := filepath.Join(stageDir, "mount")
	if err := os.Mkdir(mount, 0o700); err != nil {
		return err
	}
	attachErr := bundleCommand(ctx, 90*time.Second, "/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, archive)
	// Even an attach timeout can have mounted successfully. Always attempt a
	// detach of this transaction's exact mountpoint; never detach by guessed disk.
	defer func() {
		detachErr := bundleCommand(context.Background(), 30*time.Second, "/usr/bin/hdiutil", "detach", mount)
		if detachErr != nil && bundleMountPresent(mount, stageDir) {
			err = errors.Join(err, fmt.Errorf("detach application update disk image: %w", detachErr))
		}
	}()
	if attachErr != nil {
		return fmt.Errorf("mount application update disk image: %w", attachErr)
	}
	if !bundleMountPresent(mount, stageDir) {
		return errors.New("application update disk image did not mount at its private path")
	}
	source := filepath.Join(mount, "Multidex.app")
	// Reject unsafe links and excessive payloads before copying as well as after.
	if _, err := bundleTreeFingerprint(source); err != nil {
		return err
	}
	if err := bundleCommand(ctx, 2*time.Minute, "/usr/bin/ditto", source, destination); err != nil {
		return fmt.Errorf("copy application update bundle: %w", err)
	}
	return nil
}

func inspectBundle(ctx context.Context, root, version, platform string) (bundleIdentity, error) {
	var identity bundleIdentity
	if _, err := readBundleVersion(root, version); err != nil {
		return identity, err
	}
	exe := filepath.Join(root, filepath.FromSlash(bundleExecutable))
	i, err := os.Lstat(exe)
	if err != nil {
		return identity, err
	}
	if !i.Mode().IsRegular() || i.Mode().Perm()&0o100 == 0 {
		return identity, errors.New("application bundle executable is not a direct executable file")
	}
	want := macho.CpuArm64
	if platform == "darwin-amd64" {
		want = macho.CpuAmd64
	} else if platform != "darwin-arm64" {
		return identity, errors.New("unsupported application bundle architecture")
	}
	valid := false
	if fat, e := macho.OpenFat(exe); e == nil {
		for _, arch := range fat.Arches {
			if arch.Cpu == want && arch.Type == macho.TypeExec {
				valid = true
			}
		}
		_ = fat.Close()
	} else if binary, e := macho.Open(exe); e == nil {
		valid = binary.Cpu == want && binary.Type == macho.TypeExec
		_ = binary.Close()
	}
	if !valid {
		return identity, errors.New("application bundle Mach-O architecture does not match release")
	}
	if err := bundleCommand(ctx, 45*time.Second, "/usr/bin/codesign", "--verify", "--deep", "--strict", root); err != nil {
		return identity, fmt.Errorf("verify application bundle code signature: %w", err)
	}
	digest, err := bundleTreeFingerprint(root)
	if err != nil {
		return identity, err
	}
	return bundleIdentity{Version: version, TreeSHA256: digest}, nil
}

func verifyBundleIdentity(ctx context.Context, root, platform string, want bundleIdentity) error {
	got, err := inspectBundle(ctx, root, want.Version, platform)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("application bundle changed since its verified staging")
	}
	return nil
}

func syncBundleTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		f, e := os.Open(p)
		if e != nil {
			return e
		}
		e = f.Sync()
		return errors.Join(e, f.Close())
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDirectory(dirs[i]); err != nil {
			return err
		}
	}
	return syncDirectory(filepath.Dir(root))
}
