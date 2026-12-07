// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
)

// macOS keeps the data key as a generic password in the user's keychain and
// reaches it only through Apple's /usr/bin/security. The item's access list
// then names that signed system tool rather than the Multidex executable, so
// no "allow access" dialog follows a Multidex update: a native client would
// be a new, differently signed application after every build. The key never
// travels on a command line, where other users could read it (ps).

const (
	securityToolPath = "/usr/bin/security"
	keychainService  = "com.quardexus.multidex.data-key"
	keychainAccount  = "data-key-v1"
	// securityItemNotFound is the exit status of security for
	// errSecItemNotFound ("could not be found in the keychain").
	securityItemNotFound = 44
)

// securityRunner runs the security tool with args and stdin; exitCode is
// meaningful only when err is nil. Tests substitute a fake.
type securityRunner func(ctx context.Context, args []string, stdin []byte) (stdout, stderr []byte, exitCode int, err error)

type keychainStore struct {
	service, account string
	run              securityRunner
	exists           func(path string) bool
}

func (k *keychainStore) describe() string { return "macOS Keychain" }

func (k *keychainStore) load(ctx context.Context) ([][]byte, error) {
	stdout, stderr, code, err := k.run(ctx, []string{"find-generic-password", "-s", k.service, "-a", k.account, "-w"}, nil)
	switch {
	case err != nil:
		return nil, fmt.Errorf("run security find-generic-password: %v", err)
	case code == 0:
		// -w prints the password followed by one newline.
		return [][]byte{bytes.TrimSuffix(stdout, []byte("\n"))}, nil
	case code == securityItemNotFound || bytes.Contains(stderr, []byte("could not be found")):
		return nil, errDataKeyNotFound
	default:
		return nil, fmt.Errorf("security find-generic-password exited with status %d: %s", code, firstStderrLine(stderr))
	}
}

func (k *keychainStore) create(ctx context.Context, value []byte) error {
	for _, token := range []string{k.service, k.account, string(value)} {
		if !securityToken(token) {
			return errors.New("refusing a keychain value that the interactive security command line cannot carry")
		}
	}
	// Adding to a keychain file that does not exist can raise a "Keychain Not
	// Found" dialog. Without a default keychain there is no key store.
	stdout, stderr, code, err := k.run(ctx, []string{"default-keychain"}, nil)
	if err != nil {
		return fmt.Errorf("run security default-keychain: %v", err)
	}
	if code != 0 {
		// No default keychain (a launchd daemon without a login session):
		// there is no key store to keep the key in.
		return fmt.Errorf("%w: security default-keychain exited with status %d: %s", errNoKeyStore, code, firstStderrLine(stderr))
	}
	path := strings.Trim(strings.TrimSpace(string(stdout)), `"`)
	if path == "" || !(k.exists(path) || k.exists(path+"-db")) {
		return fmt.Errorf("%w: there is no default keychain file", errNoKeyStore)
	}
	// Interactive mode reads the command from stdin, so the key is never an
	// argument of any process. Without -U an existing item is kept: the add
	// then fails and the caller reads the stored key instead.
	command := "add-generic-password -s " + k.service + " -a " + k.account + " -w " + string(value) + "\n"
	_, _, code, err = k.run(ctx, []string{"-i"}, []byte(command))
	if err != nil {
		return fmt.Errorf("run security -i: %v", err)
	}
	if code != 0 {
		// Its error output is not repeated: it could quote the command line,
		// which holds the key.
		return fmt.Errorf("security add-generic-password exited with status %d", code)
	}
	return nil
}

// securityToken accepts the characters the interactive security command line
// splits and passes through unchanged: no blanks, quotes or escapes.
func securityToken(token string) bool {
	if token == "" || !isASCIIAlphanumeric(token[0]) {
		return false
	}
	for i := 0; i < len(token); i++ {
		if c := token[i]; !isASCIIAlphanumeric(c) && !strings.ContainsRune("._:-", rune(c)) {
			return false
		}
	}
	return true
}

func isASCIIAlphanumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func firstStderrLine(stderr []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(stderr)), "\n")
	return oneLine(line)
}
