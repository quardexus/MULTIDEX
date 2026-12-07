// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"context"
	"errors"
	"fmt"
)

// Linux keeps the data key as one item of the Secret Service
// (org.freedesktop.secrets: GNOME Keyring, KWallet, KeePassXC) in its default
// collection. Multidex never unlocks a collection or answers a prompt: a
// locked collection counts as no key store.

// secretServiceSession is one conversation with the Secret Service over the
// D-Bus session bus (keystore_linux.go); tests substitute a fake.
type secretServiceSession interface {
	// search returns the items whose attributes include all of attributes.
	search(attributes map[string]string) (unlocked, locked []string, err error)
	secret(item string) ([]byte, error)
	// defaultCollection returns "" when the service has no default collection.
	defaultCollection() (path string, locked bool, err error)
	// createItem adds an item and never replaces one; prompted means the
	// service wanted a user prompt instead, which is never shown.
	createItem(collection, label string, attributes map[string]string, value []byte) (prompted bool, err error)
	// lockCreation waits for a lock shared by every process of the session
	// (a D-Bus name); the bus releases it when the connection ends.
	lockCreation(name string) (unlock func(), err error)
	close()
}

type secretServiceStore struct {
	connect    func(ctx context.Context) (secretServiceSession, error)
	attributes map[string]string
	label      string
	// lockName serialises key creation: the Secret Service has no
	// create-if-absent, and two items would mean two keys.
	lockName string
}

func (s *secretServiceStore) describe() string { return "Secret Service" }

func (s *secretServiceStore) load(ctx context.Context) ([][]byte, error) {
	var values [][]byte
	err := s.with(ctx, func(session secretServiceSession) (err error) {
		values, err = s.loadFrom(session)
		return err
	})
	return values, err
}

func (s *secretServiceStore) loadFrom(session secretServiceSession) ([][]byte, error) {
	unlocked, locked, err := session.search(s.attributes)
	if err != nil {
		return nil, fmt.Errorf("search the Multidex data key: %v", err)
	}
	if len(unlocked) == 0 {
		if len(locked) > 0 {
			return nil, errors.New("the collection holding the Multidex data key is locked")
		}
		return nil, errDataKeyNotFound
	}
	values := make([][]byte, 0, len(unlocked))
	for _, item := range unlocked {
		value, err := session.secret(item)
		if err != nil {
			return nil, fmt.Errorf("read the Multidex data key: %v", err)
		}
		values = append(values, value)
	}
	return values, nil
}

func (s *secretServiceStore) create(ctx context.Context, value []byte) error {
	return s.with(ctx, func(session secretServiceSession) error {
		unlock, err := session.lockCreation(s.lockName)
		if err != nil {
			return fmt.Errorf("wait for the key-creation lock: %v", err)
		}
		defer unlock()
		// Another process may have created the key while this one waited.
		if _, err := s.loadFrom(session); !errors.Is(err, errDataKeyNotFound) {
			return err
		}
		collection, locked, err := session.defaultCollection()
		switch {
		case err != nil:
			return fmt.Errorf("find the default collection: %v", err)
		case collection == "":
			// A Secret Service without a default collection cannot keep the
			// key: like no key store at all.
			return fmt.Errorf("%w: the Secret Service has no default collection", errNoKeyStore)
		case locked:
			return errors.New("the default collection is locked")
		}
		prompted, err := session.createItem(collection, s.label, s.attributes, value)
		switch {
		case err != nil:
			return fmt.Errorf("create the Multidex data key: %v", err)
		case prompted:
			return errors.New("the Secret Service asked for a user prompt, which Multidex does not show")
		}
		return nil
	})
}

func (s *secretServiceStore) with(ctx context.Context, do func(secretServiceSession) error) error {
	session, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer session.close()
	return do(session)
}
