// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const desktopActivationFilename = "desktop-activation.json"

type desktopActivationRecord struct {
	Version int    `json:"version"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
}

// This private channel has exactly one operation: restore the existing GUI.
// It does not depend on the optional debug listener or expose the host API.
// The installation lock is held until Close has removed its descriptor.
type desktopActivation struct {
	server *http.Server
	done   chan struct{}
	path   string
	record []byte
	close  sync.Once
}

func startDesktopActivation(locksDirectory string, restore func()) (*desktopActivation, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		_ = listener.Close()
		return nil, err
	}
	record := desktopActivationRecord{Version: 1, Port: listener.Addr().(*net.TCPAddr).Port, Token: hex.EncodeToString(token[:])}
	raw, err := json.Marshal(record)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	activation := &desktopActivation{done: make(chan struct{}), path: filepath.Join(locksDirectory, desktopActivationFilename), record: raw}
	activation.server = &http.Server{ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: time.Second, MaxHeaderBytes: 4096,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Connection", "close")
			if r.Method != http.MethodPost || r.URL.Path != "/restore" || r.URL.RawQuery != "" || r.ContentLength != 0 || r.Header.Get("Origin") != "" ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+record.Token)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			restore()
			w.WriteHeader(http.StatusNoContent)
		})}
	if err := securematerial.AtomicWrite(activation.path, raw, 1024); err != nil {
		_ = listener.Close()
		return nil, err
	}
	go func() {
		defer close(activation.done)
		_ = activation.server.Serve(listener)
	}()
	return activation, nil
}

func (a *desktopActivation) Close() {
	if a == nil {
		return
	}
	a.close.Do(func() {
		// Stop admissions and join every handler before the UI owner can free
		// its native window. A handler only enqueues a restore; it never waits
		// on the UI thread, so graceful shutdown cannot deadlock that thread.
		_ = a.server.Shutdown(context.Background())
		<-a.done
		if raw, err := securematerial.ReadBounded(a.path, 1024); err == nil && bytes.Equal(raw, a.record) {
			_ = os.Remove(a.path)
		}
	})
}

func requestDesktopActivation(locksDirectory string) error {
	path := filepath.Join(locksDirectory, desktopActivationFilename)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("desktop activation descriptor is not a regular file")
	}
	raw, err := securematerial.ReadBounded(path, 1024)
	if err != nil {
		return err
	}
	var record desktopActivationRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.Version != 1 || record.Port < 1 || record.Port > 65535 || len(record.Token) != 64 {
		return errors.New("desktop activation descriptor is invalid")
	}
	if token, err := hex.DecodeString(record.Token); err != nil || len(token) != 32 {
		return errors.New("desktop activation token is invalid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(record.Port)+"/restore", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+record.Token)
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("desktop activation returned HTTP %d", response.StatusCode)
	}
	return nil
}
