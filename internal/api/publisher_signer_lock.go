// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"errors"
	"os"
	"sync"
)

// Keep the lock inode: deleting it would let another process lock a different
// file while this owner is still using the old handle. OS ownership is released
// on crash; a busy file returns a retryable operation failure without writes.
func lockPublisherSignerFile(path string) (func(), error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("publisher signer lock is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	unlock, err := tryPublisherSignerLock(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	held, heldErr := file.Stat()
	named, namedErr := os.Lstat(path)
	if heldErr != nil || namedErr != nil || !named.Mode().IsRegular() || !os.SameFile(held, named) {
		unlock()
		_ = file.Close()
		return nil, errors.New("publisher signer lock changed while opening")
	}
	var once sync.Once
	return func() { once.Do(func() { unlock(); _ = file.Close() }) }, nil
}
