// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package selfupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

var bundleStageNameRE = regexp.MustCompile(`^stage-[0-9]+$`)
var bundleHealthNameRE = regexp.MustCompile(`^health-[0-9a-f]{32}$`)

func bundlePaths(executable string) (target, namespace string, err error) {
	if !filepath.IsAbs(executable) {
		return "", "", errors.New("application bundle executable must be absolute")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", "", fmt.Errorf("resolve application bundle executable: %w", err)
	}
	macos := filepath.Dir(executable)
	contents := filepath.Dir(macos)
	target = filepath.Dir(contents)
	if filepath.Base(executable) != "multidex-app" || filepath.Base(macos) != "MacOS" || filepath.Base(contents) != "Contents" || !strings.HasSuffix(filepath.Base(target), ".app") {
		return "", "", errors.New("executable is not inside a Multidex application bundle")
	}
	if err := bundleOwnedPath(target, true, false); err != nil {
		return "", "", err
	}
	namespace = filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".update")
	return target, namespace, nil
}

func bundleOwnedPath(p string, directory, private bool) error {
	i, err := os.Lstat(p)
	if err != nil {
		return err
	}
	var s unix.Stat_t
	if err := unix.Lstat(p, &s); err != nil {
		return err
	}
	if s.Uid != uint32(os.Geteuid()) || i.Mode()&os.ModeSymlink != 0 || i.IsDir() != directory || (!directory && !i.Mode().IsRegular()) {
		return fmt.Errorf("unsafe application update path: %s", filepath.Base(p))
	}
	if private && i.Mode().Perm()&0o077 != 0 {
		return errors.New("application update state must be private to its owner")
	}
	return nil
}

func prepareBundleNamespace(target, namespace string) error {
	// A successful probe proves replacement permission before stopping the UI.
	probe, err := os.MkdirTemp(filepath.Dir(target), ".multidex-update-probe-*")
	if err != nil {
		return fmt.Errorf("application folder is not writable; install a user-owned copy to update without administrator privileges: %w", err)
	}
	if err := os.Remove(probe); err != nil {
		return err
	}
	if err := os.Mkdir(namespace, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := bundleOwnedPath(namespace, true, true); err != nil {
		return err
	}
	var a, b unix.Stat_t
	if err := unix.Lstat(target, &a); err != nil {
		return err
	}
	if err := unix.Lstat(namespace, &b); err != nil {
		return err
	}
	if a.Dev != b.Dev {
		return errors.New("application update staging is not on the application filesystem")
	}
	return nil
}

// The stable lock inode is intentionally retained between transactions. No
// process unlinks it, so another opener cannot lock an unlinked predecessor.
func lockBundleNamespace(namespace string) (*os.File, error) {
	if err := bundleOwnedPath(namespace, true, true); err != nil {
		return nil, err
	}
	p := filepath.Join(namespace, "lock")
	fd, err := unix.Open(p, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), p)
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	if err := bundleOwnedPath(p, false, true); err != nil {
		return nil, err
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrUpdateInProgress
		}
		return nil, err
	}
	held, err := f.Stat()
	if err != nil {
		return nil, err
	}
	named, err := os.Lstat(p)
	if err != nil || !os.SameFile(held, named) {
		return nil, errors.New("application update lock changed while opening")
	}
	ok = true
	return f, nil
}

func writeBundleJournal(namespace string, journal bundleJournal) error {
	if err := validateBundleJournal(namespace, journal); err != nil {
		return err
	}
	f, err := os.CreateTemp(namespace, ".journal-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	data, err := json.Marshal(journal)
	if err == nil {
		_, err = f.Write(append(data, '\n'))
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	p := filepath.Join(namespace, "transaction.json")
	if _, e := os.Lstat(p); e == nil {
		if e = bundleOwnedPath(p, false, true); e != nil {
			return e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	if err := syncDirectory(namespace); err != nil {
		// CommittedError is reserved for the actual bundle exchange. A durable
		// journal transition alone must never make a caller assume new code was
		// installed (especially before Rollback has exchanged the directories).
		return fmt.Errorf("application update journal durability could not be confirmed: %w", err)
	}
	return nil
}

func readBundleJournal(namespace string) (bundleJournal, error) {
	var j bundleJournal
	if err := bundleOwnedPath(namespace, true, true); err != nil {
		return j, err
	}
	p := filepath.Join(namespace, "transaction.json")
	if err := bundleOwnedPath(p, false, true); err != nil {
		return j, err
	}
	f, err := os.Open(p)
	if err != nil {
		return j, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(data) > 16384 {
		return j, errors.New("application update journal is too large or unreadable")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&j); err != nil {
		return j, err
	}
	if d.Decode(&struct{}{}) != io.EOF {
		return j, errors.New("application update journal has trailing data")
	}
	return j, validateBundleJournal(namespace, j)
}

func validateBundleJournal(namespace string, j bundleJournal) error {
	if j.Schema != bundleJournalSchema || !filepath.IsAbs(j.Target) || filepath.Clean(j.Target) != j.Target || !strings.HasSuffix(filepath.Base(j.Target), ".app") || namespace != filepath.Join(filepath.Dir(j.Target), "."+filepath.Base(j.Target)+".update") {
		return errors.New("application update journal target is invalid")
	}
	stageDir := filepath.Dir(j.Stage)
	if filepath.Base(j.Stage) != "Multidex.app" || filepath.Dir(stageDir) != namespace || !bundleStageNameRE.MatchString(filepath.Base(stageDir)) || filepath.Dir(j.Health) != namespace || !bundleHealthNameRE.MatchString(filepath.Base(j.Health)) {
		return errors.New("application update journal paths are outside their private namespace")
	}
	if (j.Platform != "darwin-arm64" && j.Platform != "darwin-amd64") || !validBundleDigest(j.Old.TreeSHA256) || !validBundleDigest(j.New.TreeSHA256) || compareVersions(j.New.Version, j.Old.Version) <= 0 {
		return errors.New("application update journal identities are invalid")
	}
	switch j.Phase {
	case "prepared", "activating", "activated", "rolling-back", "rolled-back", "accepted", "discarding":
	default:
		return errors.New("application update journal phase is invalid")
	}
	return nil
}

// Never remove a mount or traverse a symlink during cleanup, even when a
// transaction was interrupted while hdiutil was attached.
func removeBundleStage(namespace, stage string) error {
	dir := filepath.Dir(stage)
	if filepath.Dir(dir) != namespace || !bundleStageNameRE.MatchString(filepath.Base(dir)) {
		return errors.New("unsafe application staging cleanup path")
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := bundleOwnedPath(dir, true, true); err != nil {
		return err
	}
	var base unix.Stat_t
	if err := unix.Lstat(namespace, &base); err != nil {
		return err
	}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		var s unix.Stat_t
		if e := unix.Lstat(p, &s); e != nil {
			return e
		}
		if s.Dev != base.Dev {
			return errors.New("refusing to remove a mounted application update stage")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func removeBundleProof(namespace string, j bundleJournal) error {
	if err := validateBundleJournal(namespace, j); err != nil {
		return err
	}
	for _, p := range []string{j.Health, HealthInfoPath(j.Health), HealthAcceptedPath(j.Health)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(namespace, "transaction.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(namespace)
}
