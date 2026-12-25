// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/dexus/plexus"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/installer"
)

const plexusExportTTL = 2 * time.Hour

// plexusExports are application packages offered to other devices.
type plexusExports struct {
	layer *plexusLayer
	mu    sync.Mutex
	list  map[string]*plexusExport // by SHA-256
}

type plexusExport struct {
	Path  string
	Until time.Time
	close func() error
}

// plexusPackage is what the receiving device needs to know.
type plexusPackage struct {
	App     string `json:"app"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Bytes   int64  `json:"bytes"`
}

func (x *plexusExports) clear() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for sum, e := range x.list {
		_ = e.close()
		delete(x.list, sum)
	}
}

func (x *plexusExports) expire() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for old, e := range x.list {
		if !time.Now().Before(e.Until) {
			_ = e.close()
			delete(x.list, old)
		}
	}
}

func (x *plexusExports) add(sum, path string, closer func() error) {
	x.expire()
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.list == nil {
		x.list = map[string]*plexusExport{}
	}
	time.AfterFunc(plexusExportTTL, x.expire)
	if old := x.list[sum]; old != nil {
		_ = closer()
		old.Until = time.Now().Add(plexusExportTTL)
		return
	}
	x.list[sum] = &plexusExport{Path: path, Until: time.Now().Add(plexusExportTTL), close: closer}
}

type plexusFile struct {
	*os.File
	size int64
}

func (f plexusFile) Size() int64 { return f.size }

func (x *plexusExports) open(name string) (plexus.Blob, error) {
	sum, ok := strings.CutPrefix(name, "package:")
	x.mu.Lock()
	e := x.list[sum]
	x.mu.Unlock()
	if !ok || e == nil {
		return nil, errors.New("this device does not offer that content any more; ask for the package again")
	}
	file, err := os.Open(e.Path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return plexusFile{file, info.Size()}, nil
}

// describe prepares an installed application, or one just built by the same
// author, for another device.
func (x *plexusExports) describe(ctx context.Context, self plexus.NodeID, by plexus.Caller, call plexus.Call) plexus.Outcome {
	fail := func(err error) plexus.Outcome { return plexus.Outcome{Error: err.Error()} }
	a, err := plexusArgs(call)
	if err != nil {
		return fail(err)
	}
	var out plexusPackage
	if a.BuildRef != "" {
		session := a.Session
		if by.Intent != "" || session == "" || by.Node != self {
			session = plexusScope(by).SessionID // a build of another author stays private
		}
		out, err = x.built(ctx, session, a.BuildRef)
	} else {
		out, err = x.installed(ctx, a.App)
	}
	if err != nil {
		return fail(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return fail(err)
	}
	return plexus.Outcome{Result: raw}
}

func (x *plexusExports) installed(ctx context.Context, app string) (plexusPackage, error) {
	manifest, err := x.layer.s.readInstalledManifest(app)
	if err != nil {
		return plexusPackage{}, fmt.Errorf("%s is not installed on this device", app)
	}
	snapshot, err := x.layer.s.prepareInstalledPackageExport(ctx, app)
	if err != nil {
		return plexusPackage{}, err
	}
	x.add(snapshot.sha256, snapshot.file.Name(), func() error { snapshot.Close(); return nil })
	return plexusPackage{App: manifest.Name, Version: manifest.Version, SHA256: snapshot.sha256, Bytes: snapshot.size}, nil
}

func (x *plexusExports) workspace() (*appbuild.Workspace, error) {
	host, _ := x.layer.tools().(*agentToolHost)
	if host == nil || host.development == nil {
		return nil, errors.New("the build storage of this device is not ready")
	}
	return host.development.workspace, host.development.workspaceError
}

func (x *plexusExports) built(ctx context.Context, session, ref string) (plexusPackage, error) {
	s := x.layer.s
	workspace, err := x.workspace()
	if err != nil {
		return plexusPackage{}, err
	}
	artifact, err := workspace.Load(ctx, session, ref)
	if err != nil {
		return plexusPackage{}, err
	}
	if artifact.Kind != "candidate" || artifact.State != "packed" {
		return plexusPackage{}, errors.New("build_ref must name a successfully packed build")
	}
	snapshot, err := s.snapshotDexPackage(artifact.DexPath)
	if err != nil {
		return plexusPackage{}, err
	}
	sum := hex.EncodeToString(snapshot.SHA256[:])
	info, err := os.Stat(snapshot.Path)
	if err == nil && sum != artifact.PackageSHA256 {
		err = errors.New("the built package changed after it was sealed")
	}
	if err != nil {
		_ = snapshot.Close()
		return plexusPackage{}, err
	}
	x.add(sum, snapshot.Path, snapshot.Close)
	return plexusPackage{App: artifact.Manifest.Name, Version: artifact.Manifest.Version, SHA256: sum, Bytes: info.Size()}, nil
}

// install copies a package from the device that offers it and installs it by
// the same rules as any package from an approved source.
func (x *plexusExports) install(ctx context.Context, node *plexus.Node, by plexus.Caller, call plexus.Call) plexus.Outcome {
	fail := func(err error) plexus.Outcome { return plexus.Outcome{Error: err.Error()} }
	a, err := plexusArgs(call)
	if err != nil {
		return fail(err)
	}
	s := x.layer.s
	if node == nil {
		return fail(errors.New("Plexus is off"))
	}
	if !validPackageSum(a.SHA256) {
		return fail(errors.New("sha256 is not a checksum")) // it names a file below
	}
	dir := filepath.Join(x.layer.dir(), "incoming")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	path := filepath.Join(dir, strings.ToLower(a.SHA256)+".qbox")
	defer os.Remove(path)
	if err := x.fetch(ctx, node, by.Contour, a, path); err != nil {
		return fail(fmt.Errorf("copy %s from the other device: %w", a.App, err))
	}
	signature, err := inspectRemotePackageSignature(path)
	if err != nil {
		return fail(err)
	}
	manifest, err := installer.ReadManifestFromDex(path)
	if err != nil {
		return fail(err)
	}
	if manifest.Name != a.App {
		return fail(fmt.Errorf("the package contains %s, not %s", manifest.Name, a.App))
	}
	done, err := s.installDexPackageFromApprovedSourceWithExpectationContext(ctx, path, strings.ToLower(a.SHA256), signature,
		moduleInstallExpectation{executionTarget: a.Target, expectedPackageDigest: strings.ToLower(a.SHA256), startAfterInstall: true})
	if err != nil {
		var mutation *installMutationError
		changed := errors.As(err, &mutation) && mutation.MayHaveExecuted
		return plexus.Outcome{Error: err.Error(), Changed: changed}
	}
	if !done.Committed || done.Result == nil {
		return plexus.Outcome{Error: "the installer did not confirm the activation", Changed: true}
	}
	s.publishInstall(done)
	raw, err := json.Marshal(map[string]any{"installed": true, "app": manifest.Name, "version": manifest.Version, "sha256": a.SHA256, "restarted": done.Restarted})
	if err != nil {
		return fail(err)
	}
	return plexus.Outcome{Result: raw}
}

func (x *plexusExports) fetch(ctx context.Context, node *plexus.Node, contour string, a plexusToolArgs, path string) error {
	if a.From == node.ID() {
		return errors.New("the application is already on this device")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	done := int64(0)
	for try := 0; ; try++ {
		if done, err = node.Fetch(ctx, contour, a.From, "package:"+strings.ToLower(a.SHA256), file, done, maxDexSize); err == nil {
			break
		}
		// A copy that broke off goes on where it stopped once the device is back.
		if try >= 20 || ctx.Err() != nil || !errors.Is(err, plexus.ErrGone) && !errors.Is(err, plexus.ErrOffline) {
			return err
		}
		select {
		case <-time.After(15 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	return verifyFileSHA256(path, a.SHA256)
}
