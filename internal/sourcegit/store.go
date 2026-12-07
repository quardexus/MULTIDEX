// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package sourcegit stores immutable application snapshots in a private bare
// Git repository. It does not run Git, load user configuration, execute hooks,
// contact remotes, or maintain a checkout. Only Multidex may mutate this store;
// external packing and Git maintenance are deliberately unsupported.
package sourcegit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	MaxBlobBytes       int64 = 128 << 20
	MaxMetadataBytes   int64 = 4 << 20
	maxTreeEntries           = 4096
	storeMarker              = "mdx-sourcegit/1\n"
	initializingMarker       = "mdx-sourcegit/1 initializing\n"
	storeHEAD                = "ref: refs/heads/main\n"
	storeConfig              = "[core]\n\trepositoryformatversion = 0\n\tbare = true\n\tlogallrefupdates = false\n[gc]\n\tauto = 0\n"
)

var (
	ErrUnsupportedStore = errors.New("unsupported externally modified source Git store")
	ErrCorruptObject    = errors.New("corrupt source Git object")
	ErrRefConflict      = errors.New("source Git reference already names a different commit")
	objectIDPattern     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	refPattern          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
)

// Store has no mutable object cache or open repository handles. Independent
// Store values referring to the same directory may be used concurrently.
type Store struct {
	root string
	// Optional instance-local fault seam; production uses securematerial's
	// directory flush. It is fixed before concurrent use, never a shared cache.
	directorySync func(string) error
}

func (s *Store) syncDirectory(name string) error {
	if s.directorySync != nil {
		return s.directorySync(name)
	}
	return securematerial.SyncDirectory(name)
}

// Open creates or validates our bare repository. The marker allows an
// interrupted first initialization to finish without accepting an unrelated
// repository or silently rebuilding a missing existing object database.
func Open(root string) (*Store, error) {
	return OpenContext(context.Background(), root)
}

// OpenContext also cancels waiting for another process's repository lock.
// Startup migrations use it so host shutdown can join their worker promptly.
func OpenContext(ctx context.Context, root string) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("source Git directory is required")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = durableMkdir(root); err != nil {
		return nil, err
	}
	s := &Store{root: root}
	release, err := s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	marker := filepath.Join(root, "multidex-format")
	raw, err := readPlain(ctx, marker, 64)
	if errors.Is(err, os.ErrNotExist) {
		entries, listErr := os.ReadDir(root)
		if listErr != nil {
			return nil, listErr
		}
		for _, entry := range entries {
			if entry.Name() != "multidex.lock" && !strings.HasPrefix(entry.Name(), ".multidex-secret-") {
				return nil, fmt.Errorf("%w: missing format marker", ErrUnsupportedStore)
			}
		}
		if err = securematerial.AtomicWrite(marker, []byte(initializingMarker), 64); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if string(raw) != storeMarker && string(raw) != initializingMarker {
		return nil, fmt.Errorf("%w: format marker", ErrUnsupportedStore)
	}
	initialized := string(raw) == storeMarker
	if err = s.checkUnsupported(); err != nil {
		return nil, err
	}
	for _, rel := range []string{"objects", "objects/info", "objects/pack", "refs", "refs/mdx", "refs/heads", "multidex-ref-locks", "multidex-object-locks", "locks"} {
		if err = checkContext(ctx); err != nil {
			return nil, err
		}
		if initialized {
			if err = plainDirectory(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				return nil, fmt.Errorf("source Git directory is missing or damaged: %w", err)
			}
			continue
		}
		if err = durableMkdir(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			return nil, err
		}
	}
	for _, item := range []struct{ name, text string }{{"config", storeConfig}, {"HEAD", storeHEAD}} {
		name := filepath.Join(root, item.name)
		raw, err = readPlain(ctx, name, 4<<10)
		if errors.Is(err, os.ErrNotExist) && !initialized {
			err = securematerial.AtomicWrite(name, []byte(item.text), 4<<10)
		} else if err == nil && string(raw) != item.text {
			err = fmt.Errorf("%w: %s", ErrUnsupportedStore, item.name)
		}
		if err != nil {
			return nil, err
		}
	}
	if !initialized {
		if err = checkContext(ctx); err != nil {
			return nil, err
		}
		if err = securematerial.AtomicWrite(marker, []byte(storeMarker), 64); err != nil {
			return nil, err
		}
	}
	if err = securematerial.SyncDirectory(root); err != nil {
		return nil, err
	}
	return s, checkContext(ctx)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return context.Canceled
	}
	return ctx.Err()
}

func plainDirectory(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("source Git directory is not a plain directory")
	}
	return nil
}

// Unlike MkdirAll + a sync of the leaf, this also persists each newly created
// directory's entry in its parent before objects or refs can depend on it.
func durableMkdir(name string) error {
	if err := plainDirectory(name); err == nil {
		// A previous mkdir may have succeeded before its directory sync failed.
		// Existence alone must not turn that failure into durable publication.
		if err := securematerial.SyncDirectory(filepath.Dir(name)); err != nil {
			return err
		}
		return securematerial.SyncDirectory(name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(name)
	if parent == name {
		return errors.New("source Git directory has no existing parent")
	}
	if err := durableMkdir(parent); err != nil {
		return err
	}
	if err := os.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := plainDirectory(name); err != nil {
		return err
	}
	if err := securematerial.SyncDirectory(parent); err != nil {
		return err
	}
	return securematerial.SyncDirectory(name)
}

func (s *Store) checkParents(rel string) error {
	if s == nil {
		return errors.New("source Git store is unavailable")
	}
	if err := plainDirectory(s.root); err != nil {
		return err
	}
	current := s.root
	for _, part := range strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/") {
		if part == "." {
			continue
		}
		current = filepath.Join(current, part)
		if err := plainDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) checkUnsupported() error {
	for _, rel := range []string{"packed-refs", "objects/info/alternates", "objects/info/http-alternates", "shallow"} {
		if _, err := os.Lstat(filepath.Join(s.root, filepath.FromSlash(rel))); err == nil {
			return fmt.Errorf("%w: %s", ErrUnsupportedStore, rel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	pack := filepath.Join(s.root, "objects", "pack")
	if err := plainDirectory(pack); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	f, err := os.Open(pack)
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.Readdirnames(1)
	if len(entries) != 0 {
		return fmt.Errorf("%w: packed objects", ErrUnsupportedStore)
	}
	if err != nil && err != io.EOF {
		return err
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := checkContext(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func readPlain(ctx context.Context, name string, max int64) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	f, err := openPlain(name, max)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, errors.New("source Git file exceeds size limit")
	}
	return raw, checkContext(ctx)
}

func openPlain(name string, max int64) (*os.File, error) {
	before, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > max {
		return nil, errors.New("source Git file is not a bounded regular file")
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.New("source Git file changed while opening")
	}
	return f, nil
}

func validID(id string) error {
	if !objectIDPattern.MatchString(id) || id == strings.Repeat("0", 40) {
		return errors.New("invalid source Git object ID")
	}
	return nil
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\:=<>\"|?*") || strings.TrimRight(name, ". ") != name {
		return errors.New("invalid source Git entry name")
	}
	for _, r := range name {
		if r < 32 || r == 127 {
			return errors.New("source Git entry name contains a control character")
		}
	}
	stem := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return errors.New("reserved source Git entry name")
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		n := stem[3:]
		if len(n) == 1 && n[0] >= '1' && n[0] <= '9' || n == "¹" || n == "²" || n == "³" {
			return errors.New("reserved source Git entry name")
		}
	}
	return nil
}

func validRef(ref string) error {
	if !refPattern.MatchString(ref) {
		return errors.New("invalid source Git artifact reference")
	}
	return validName(ref)
}

// SetRef creates an immutable artifact reference. Repeating the same commit is
// harmless; assigning a different commit is rejected, including across Store
// values and processes. It may be called while the caller holds Lock.
func (s *Store) SetRef(ctx context.Context, ref, id string) error {
	if err := validRef(ref); err != nil {
		return err
	}
	if _, _, _, err := s.ReadCommit(ctx, id); err != nil {
		return err
	}
	release, err := s.lockRef(ctx, ref)
	if err != nil {
		return err
	}
	defer release()
	if err = s.checkUnsupported(); err != nil {
		return err
	}
	rel := filepath.Join("refs", "mdx", ref)
	if err = s.checkParents(rel); err != nil {
		return err
	}
	raw, err := readPlain(ctx, filepath.Join(s.root, rel), 41)
	if err == nil {
		if !bytes.Equal(raw, []byte(id+"\n")) {
			return ErrRefConflict
		}
		return s.syncDirectory(filepath.Join(s.root, "refs", "mdx"))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = checkContext(ctx); err != nil {
		return err
	}
	return securematerial.AtomicWrite(filepath.Join(s.root, rel), []byte(id+"\n"), 41)
}

// RemoveRef removes only the expected immutable reference. Objects remain:
// another artifact or its parent chain may still need them. Missing is success.
func (s *Store) RemoveRef(ctx context.Context, ref, expectedID string) error {
	if err := validRef(ref); err != nil {
		return err
	}
	if err := validID(expectedID); err != nil {
		return err
	}
	release, err := s.lockRef(ctx, ref)
	if err != nil {
		return err
	}
	defer release()
	if err = s.checkUnsupported(); err != nil {
		return err
	}
	rel := filepath.Join("refs", "mdx", ref)
	if err = s.checkParents(rel); err != nil {
		return err
	}
	name := filepath.Join(s.root, rel)
	raw, err := readPlain(ctx, name, 41)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(raw) != expectedID+"\n" {
		return ErrRefConflict
	}
	if err = checkContext(ctx); err != nil {
		return err
	}
	if err = os.Remove(name); err != nil {
		return err
	}
	return securematerial.SyncDirectory(filepath.Dir(name))
}
