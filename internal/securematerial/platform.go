// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestKeyStoreEnv points a Multidex process at a test key store instead of
// the OS key store. Test harnesses set it for every
// host they start, so that no test reads, creates or waits for a key in the
// key store of the person or CI runner running it. Values:
//
//   - an absolute path: a JSON file standing in for the OS key store (it is
//     created on first use; another file means another computer);
//   - "none": no key store at all, so the explicit key file is used;
//   - "unavailable": a key store that exists but cannot be used now.
const TestKeyStoreEnv = "MULTIDEX_TEST_KEY_STORE"

var (
	platformProtector = sync.OnceValue(newPlatformProtector)
	// protectorOverride replaces the platform protector in unit tests.
	protectorOverride atomic.Pointer[keystoreProtector]
)

func currentProtector() *keystoreProtector {
	if p := protectorOverride.Load(); p != nil {
		return p
	}
	return platformProtector()
}

func newPlatformProtector() *keystoreProtector {
	if spec := strings.TrimSpace(os.Getenv(TestKeyStoreEnv)); spec != "" {
		return newTestEnvProtector(spec, log.Printf)
	}
	if testing.Testing() {
		// Unit tests of every package that stores protected material must
		// neither read nor create the real data key of the person or CI runner
		// running them, nor wait on a locked keychain or write a key file into
		// a real profile: they use an in-memory key store. keystore*_test.go
		// cover the real stores behind MULTIDEX_TEST_OS_KEYSTORE=1.
		return newKeystoreProtector(&memoryKeyStore{}, LocationTestMemory, "", nil, func(string, ...any) {})
	}
	store, kind, reason := newOSKeyStore()
	return newKeystoreProtector(store, kind, reason, defaultFileKey(), log.Printf)
}

func newTestEnvProtector(spec string, logf func(string, ...any)) *keystoreProtector {
	switch {
	case spec == "none":
		logf("Protected material: %s=none, this process uses no key store", TestKeyStoreEnv)
		return newKeystoreProtector(nil, "", "no key store in this test run", defaultFileKey(), logf)
	case spec == "unavailable":
		logf("Protected material: %s=unavailable, the key store of this process cannot be used", TestKeyStoreEnv)
		return newKeystoreProtector(&unavailableKeyStore{reason: "the test key store is unavailable"}, LocationTestFile, "", defaultFileKey(), logf)
	case filepath.IsAbs(spec):
		logf("Protected material: using the test key store %s instead of the OS key store", spec)
		return newKeystoreProtector(&testFileKeyStore{path: filepath.Clean(spec)}, LocationTestFile, "", defaultFileKey(), logf)
	default:
		// A mistyped value must never reach the real key store.
		logf("Protected material: %s=%q is not an absolute path, \"none\" or \"unavailable\"; secrets stay locked", TestKeyStoreEnv, spec)
		return newKeystoreProtector(&unavailableKeyStore{reason: TestKeyStoreEnv + " is invalid"}, LocationTestFile, "", nil, logf)
	}
}

// defaultFileKey is the explicit key file of this installation: data-key.json
// in the security root (multistor/security of a portable installation).
func defaultFileKey() *fileKeyStore {
	root, err := DefaultDir()
	if err != nil {
		return nil
	}
	return &fileKeyStore{path: filepath.Join(root, DataKeyFileName)}
}

// KeyStatus reports where the data key lives and whether it can be used. It
// may ask the key store once, without creating a key.
func KeyStatus() KeyStoreState { return currentProtector().state() }

// RetryKeyStore lets the next use ask the key store again at once instead of
// after the retry interval, for a "Retry" after the person unlocked it. It
// returns the state after asking.
func RetryKeyStore() KeyStoreState {
	p := currentProtector()
	p.mu.Lock()
	p.pausedUntil, p.lookupAfter, p.storeProbed = time.Time{}, time.Time{}, false
	p.mu.Unlock()
	return p.state()
}

// memoryKeyStore is the key store of unit tests.
type memoryKeyStore struct {
	mu     sync.Mutex
	values [][]byte
}

func (m *memoryKeyStore) describe() string { return "in-memory test key store" }

func (m *memoryKeyStore) load(context.Context) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.values) == 0 {
		return nil, errDataKeyNotFound
	}
	out := make([][]byte, len(m.values))
	for i, value := range m.values {
		out[i] = append([]byte(nil), value...)
	}
	return out, nil
}

func (m *memoryKeyStore) create(_ context.Context, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.values) > 0 {
		return errors.New("the item already exists")
	}
	m.values = append(m.values, append([]byte(nil), value...))
	return nil
}

// unavailableKeyStore is a key store that exists but cannot be used now.
type unavailableKeyStore struct{ reason string }

func (u *unavailableKeyStore) describe() string { return "test key store" }

func (u *unavailableKeyStore) load(context.Context) ([][]byte, error) {
	return nil, errors.New(u.reason)
}

func (u *unavailableKeyStore) create(context.Context, []byte) error { return errors.New(u.reason) }

// UseTestKeyStore replaces this process's key store in unit tests of other
// packages and returns the function that restores it. mode is "memory" (a
// fresh, empty in-memory key store), "unavailable" (a key store that cannot be
// used now) or "none" (no key store; the key file is keyFileDir/data-key.json,
// or no key file when keyFileDir is empty). It panics outside a test binary.
func UseTestKeyStore(mode, keyFileDir string) (restore func()) {
	if !testing.Testing() {
		panic("securematerial.UseTestKeyStore outside a test binary")
	}
	var fileKey *fileKeyStore
	if keyFileDir != "" {
		fileKey = &fileKeyStore{path: filepath.Join(keyFileDir, DataKeyFileName)}
	}
	quiet := func(string, ...any) {}
	var p *keystoreProtector
	switch mode {
	case "memory":
		p = newKeystoreProtector(&memoryKeyStore{}, LocationTestMemory, "", fileKey, quiet)
	case "unavailable":
		p = newKeystoreProtector(&unavailableKeyStore{reason: "the test key store is locked"}, LocationTestMemory, "", fileKey, quiet)
	case "none":
		p = newKeystoreProtector(nil, "", "no key store in this test", fileKey, quiet)
	default:
		panic("securematerial.UseTestKeyStore: unknown mode " + mode)
	}
	previous := protectorOverride.Swap(p)
	return func() { protectorOverride.Store(previous) }
}
