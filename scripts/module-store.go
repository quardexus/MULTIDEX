// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build ignore

// Archives one signed module package into the local QDEX Store with the same
// qboxstore.Archive + SetShared path used for earlier store publications. An
// existing version is immutable and is refused.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qboxstore"
)

func main() {
	root := flag.String("root", "", "QBOX Store root directory")
	pkg := flag.String("package", "", "signed .qbox to archive")
	name := flag.String("name", "", "expected product name")
	version := flag.String("version", "", "expected product version")
	flag.Parse()
	if err := run(*root, *pkg, *name, *version); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(root, pkg, name, version string) error {
	if root == "" || pkg == "" || name == "" || version == "" {
		return fmt.Errorf("root, package, name and version are required")
	}
	manifest, err := qboxstore.ReadManifest(pkg)
	if err != nil {
		return fmt.Errorf("read package manifest: %w", err)
	}
	if manifest.Name != name || manifest.Version != version {
		return fmt.Errorf("package contains %s %s, expected %s %s", manifest.Name, manifest.Version, name, version)
	}
	if sig, err := installer.VerifySignature(pkg); err != nil {
		return fmt.Errorf("package signature verification failed: %w", err)
	} else if !sig.Present || !sig.Valid {
		return fmt.Errorf("package signature verification failed: %s", sig.Reason)
	}
	for _, channel := range []string{qboxstore.ChannelStable, qboxstore.ChannelBeta, qboxstore.ChannelNightly} {
		if _, err := os.Stat(filepath.Join(root, name, channel, version)); !os.IsNotExist(err) {
			return fmt.Errorf("%s %s is already in the store (%s); publish a new version", name, version, channel)
		}
	}
	if _, err := os.Stat(filepath.Join(root, name, fmt.Sprintf("%s-%s.qbox", name, version))); !os.IsNotExist(err) {
		return fmt.Errorf("%s %s is already in the store; publish a new version", name, version)
	}
	store, err := qboxstore.New(root)
	if err != nil {
		return err
	}
	product, err := store.Archive(pkg, qboxstore.ChannelStable)
	if err != nil {
		return err
	}
	if product.Name != name || product.Version != version {
		return fmt.Errorf("archived %s %s, expected %s %s", product.Name, product.Version, name, version)
	}
	if err := store.SetShared(name, true); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"archived": true, "name": product.Name, "version": product.Version, "platforms": product.Platforms,
	})
}
