// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"context"
	"errors"
	"fmt"
)

// Windows keeps the data key as a generic credential of Credential Manager:
// "Quardexus/Multidex/data-key-v1", persisted on
// this computer (CRED_PERSIST_LOCAL_MACHINE). The person sees it under
// "Windows Credentials" and can delete it there, like a Keychain item. The
// Win32 calls live in keystore_windows.go; tests substitute a fake.

// credentialTargetName names the Multidex data key in Credential Manager.
const credentialTargetName = "Quardexus/Multidex/data-key-v1"

type credentialAPI interface {
	// read returns the credential blob, errDataKeyNotFound when there is no
	// such credential, errNoKeyStore when the process has no logon session
	// with a credential store, or another error.
	read(target string) ([]byte, error)
	// write stores the blob, replacing an existing credential.
	write(target string, value []byte) error
	// lock waits for the lock that every Multidex process of this user takes
	// to create the key: Credential Manager has no create-if-absent.
	lock(ctx context.Context) (unlock func(), err error)
}

type credentialManagerStore struct {
	target string
	api    credentialAPI
}

func (c *credentialManagerStore) describe() string { return "Windows Credential Manager" }

func (c *credentialManagerStore) load(context.Context) ([][]byte, error) {
	value, err := c.api.read(c.target)
	if err != nil {
		return nil, err
	}
	return [][]byte{value}, nil
}

func (c *credentialManagerStore) create(ctx context.Context, value []byte) error {
	unlock, err := c.api.lock(ctx)
	if err != nil {
		return fmt.Errorf("wait for the key-creation lock: %v", err)
	}
	defer unlock()
	// Under the lock a credential that exists is never replaced: another
	// process created the key first and every process continues with it.
	if _, err := c.api.read(c.target); err == nil {
		return errors.New("the Multidex data key credential already exists")
	} else if !errors.Is(err, errDataKeyNotFound) {
		return err
	}
	return c.api.write(c.target, value)
}
