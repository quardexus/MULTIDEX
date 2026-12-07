// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package sourcegit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var errLockBusy = errors.New("source Git lock is held")

// Lock serializes publication and migration across Workspace values, processes
// and Windows SMB clients. It is non-reentrant. Keep the lock file permanently:
// unlinking it would allow a new process to lock a different inode. Kernel
// ownership ends automatically if the process dies.
func (s *Store) Lock(ctx context.Context) (release func(), err error) {
	if err = s.checkParents("multidex.lock"); err != nil {
		return nil, err
	}
	return acquireLock(ctx, filepath.Join(s.root, "multidex.lock"))
}

// LockNamed owns one application's shared checkout, independently of Lock and
// other application names. Callers must use a consistent order when acquiring
// both application and repository locks.
func (s *Store) LockNamed(ctx context.Context, name string) (func(), error) {
	if err := validRef(name); err != nil || strings.ToLower(name) != name || strings.Contains(name, "_") {
		return nil, errors.New("invalid source Git named lock")
	}
	rel := filepath.Join("locks", name+".lock")
	if err := s.checkParents(rel); err != nil {
		return nil, err
	}
	return acquireLock(ctx, filepath.Join(s.root, rel))
}

func (s *Store) lockRef(ctx context.Context, ref string) (func(), error) {
	rel := filepath.Join("multidex-ref-locks", ref+".lock")
	if err := s.checkParents(rel); err != nil {
		return nil, err
	}
	return acquireLock(ctx, filepath.Join(s.root, rel))
}

func acquireLock(ctx context.Context, name string) (func(), error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("source Git lock is not a plain file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if err = checkContext(ctx); err != nil {
			_ = f.Close()
			return nil, err
		}
		unlock, lockErr := tryLockFile(f)
		if lockErr == nil {
			held, heldErr := f.Stat()
			named, namedErr := os.Lstat(name)
			if heldErr != nil || namedErr != nil || !named.Mode().IsRegular() || !os.SameFile(held, named) {
				unlock()
				_ = f.Close()
				return nil, errors.New("source Git lock changed while opening")
			}
			var once sync.Once
			return func() { once.Do(func() { unlock(); _ = f.Close() }) }, nil
		}
		if !errors.Is(lockErr, errLockBusy) {
			_ = f.Close()
			return nil, lockErr
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
