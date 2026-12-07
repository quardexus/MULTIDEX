//go:build linux

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	secretsBusName         = "org.freedesktop.secrets"
	secretsServicePath     = dbus.ObjectPath("/org/freedesktop/secrets")
	secretsServiceIface    = "org.freedesktop.Secret.Service"
	secretsCollectionIface = "org.freedesktop.Secret.Collection"
	secretsItemIface       = "org.freedesktop.Secret.Item"
)

func newOSKeyStore() (keyStore, string, string) {
	return &secretServiceStore{
		connect:    connectSecretService,
		attributes: map[string]string{"xdg:schema": "com.quardexus.Multidex.DataKey", "version": "1"},
		label:      "Multidex data key",
		lockName:   "com.quardexus.Multidex.DataKeyCreation",
	}, LocationSecretService, ""
}

// dbusSecret is the Secret Service's Secret struct, (oayays).
type dbusSecret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

type dbusSecretService struct {
	ctx     context.Context
	conn    *dbus.Conn
	service dbus.BusObject
	session dbus.ObjectPath
}

func connectSecretService(ctx context.Context) (secretServiceSession, error) {
	address, err := sessionBusAddress()
	if err != nil {
		// Without a session bus there is no Secret Service: a server or a
		// daemon without a desktop session keeps the key in its key file.
		return nil, fmt.Errorf("%w: %v", errNoKeyStore, err)
	}
	// WithContext closes the connection when ctx ends, which also bounds the
	// authentication handshake and the calls that take no context.
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to the D-Bus session bus: %v", err)
	}
	s := &dbusSecretService{ctx: ctx, conn: conn, service: conn.Object(secretsBusName, secretsServicePath)}
	// The "plain" algorithm carries the key unencrypted over the user's own
	// session bus; other processes of the same user are outside the model.
	var output dbus.Variant
	if err := s.service.CallWithContext(ctx, secretsServiceIface+".OpenSession", 0, "plain", dbus.MakeVariant("")).
		Store(&output, &s.session); err != nil {
		_ = conn.Close()
		if secretServiceMissing(err) {
			return nil, fmt.Errorf("%w: the session bus has no Secret Service", errNoKeyStore)
		}
		return nil, fmt.Errorf("open a Secret Service session: %v", err)
	}
	return s, nil
}

// sessionBusAddress finds the session bus the way libdbus does, without
// autolaunch: it never starts a bus (dbus-launch) and, unlike
// dbus.SessionBus, never changes this process's environment.
func sessionBusAddress() (string, error) {
	if address := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); address != "" && address != "autolaunch:" {
		return address, nil
	}
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		socket := filepath.Join(runtimeDir, "bus")
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			return "unix:path=" + dbus.EscapeBusAddressValue(socket), nil
		}
	}
	return "", errors.New("no D-Bus session bus (DBUS_SESSION_BUS_ADDRESS is not set and $XDG_RUNTIME_DIR/bus does not exist)")
}

func (s *dbusSecretService) search(attributes map[string]string) ([]string, []string, error) {
	var unlocked, locked []dbus.ObjectPath
	if err := s.service.CallWithContext(s.ctx, secretsServiceIface+".SearchItems", 0, attributes).
		Store(&unlocked, &locked); err != nil {
		return nil, nil, err
	}
	return objectPathStrings(unlocked), objectPathStrings(locked), nil
}

func (s *dbusSecretService) secret(item string) ([]byte, error) {
	var secret dbusSecret
	if err := s.conn.Object(secretsBusName, dbus.ObjectPath(item)).
		CallWithContext(s.ctx, secretsItemIface+".GetSecret", 0, s.session).Store(&secret); err != nil {
		return nil, err
	}
	return secret.Value, nil
}

func (s *dbusSecretService) defaultCollection() (string, bool, error) {
	var path dbus.ObjectPath
	if err := s.service.CallWithContext(s.ctx, secretsServiceIface+".ReadAlias", 0, "default").Store(&path); err != nil {
		return "", false, err
	}
	if path == "/" || !path.IsValid() {
		return "", false, nil
	}
	var locked bool
	if err := s.conn.Object(secretsBusName, path).
		CallWithContext(s.ctx, "org.freedesktop.DBus.Properties.Get", 0, secretsCollectionIface, "Locked").
		Store(&locked); err != nil {
		return "", false, err
	}
	return string(path), locked, nil
}

func (s *dbusSecretService) createItem(collection, label string, attributes map[string]string, value []byte) (bool, error) {
	properties := map[string]dbus.Variant{
		secretsItemIface + ".Label":      dbus.MakeVariant(label),
		secretsItemIface + ".Attributes": dbus.MakeVariant(attributes),
	}
	secret := dbusSecret{Session: s.session, Parameters: []byte{}, Value: value, ContentType: "text/plain"}
	var item, prompt dbus.ObjectPath
	// replace=false: an existing item is never overwritten.
	if err := s.conn.Object(secretsBusName, dbus.ObjectPath(collection)).
		CallWithContext(s.ctx, secretsCollectionIface+".CreateItem", 0, properties, secret, false).
		Store(&item, &prompt); err != nil {
		return false, err
	}
	return prompt != "/", nil
}

func (s *dbusSecretService) lockCreation(name string) (func(), error) {
	for {
		reply, err := s.conn.RequestName(name, dbus.NameFlagDoNotQueue)
		if err != nil {
			return nil, err
		}
		if reply == dbus.RequestNameReplyPrimaryOwner || reply == dbus.RequestNameReplyAlreadyOwner {
			return func() { _, _ = s.conn.ReleaseName(name) }, nil
		}
		select {
		case <-s.ctx.Done():
			return nil, fmt.Errorf("another process is still creating the key: %v", s.ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// close ends the connection, which also ends the Secret Service session and
// releases the creation lock.
func (s *dbusSecretService) close() { _ = s.conn.Close() }

// secretServiceMissing reports the bus's answer that nothing provides (or can
// be started to provide) org.freedesktop.secrets.
func secretServiceMissing(err error) bool {
	var remote dbus.Error
	if !errors.As(err, &remote) {
		return false
	}
	switch remote.Name {
	case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner":
		return true
	}
	return false
}

func objectPathStrings(paths []dbus.ObjectPath) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i] = string(path)
	}
	return out
}
