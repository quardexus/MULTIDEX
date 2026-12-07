// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package sourcegit

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/quardexus/multidex/internal/securematerial"
)

// Entry names one immediate child; Name must never contain a path separator.
// Git records the executable bit. Application metadata preserves other modes.
type Entry struct {
	Name, Hash      string
	Dir, Executable bool
}

func (s *Store) PutBlob(ctx context.Context, raw []byte) (string, error) {
	return s.putObject(ctx, plumbing.BlobObject, raw, MaxBlobBytes)
}

func (s *Store) PutTree(ctx context.Context, entries []Entry) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	if len(entries) > maxTreeEntries {
		return "", errors.New("source Git tree has too many entries")
	}
	tree := &object.Tree{}
	names := make(map[string]bool, len(entries))
	var encodedBytes int64
	for _, entry := range entries {
		if err := validateEntry(entry, names); err != nil {
			return "", err
		}
		encodedBytes += int64(len(entry.Name) + 32)
		if encodedBytes > MaxMetadataBytes {
			return "", errors.New("source Git tree exceeds size limit")
		}
		mode := filemode.Regular
		if entry.Dir {
			mode = filemode.Dir
		} else if entry.Executable {
			mode = filemode.Executable
		}
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: entry.Name, Hash: plumbing.NewHash(entry.Hash), Mode: mode})
	}
	sort.Sort(object.TreeEntrySorter(tree.Entries))
	encoded := &plumbing.MemoryObject{}
	if err := tree.Encode(encoded); err != nil {
		return "", err
	}
	return s.putEncoded(ctx, encoded)
}

// PutCommit uses a fixed internal identity and timestamp. Migration retries
// produce the same object ID for the same tree, parent and exact message.
func (s *Store) PutCommit(ctx context.Context, tree, parent, message string) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	if err := validID(tree); err != nil {
		return "", err
	}
	if parent != "" {
		if err := validID(parent); err != nil {
			return "", err
		}
	}
	if !utf8.ValidString(message) || strings.ContainsRune(message, 0) || int64(len(message)) > MaxMetadataBytes-512 {
		return "", errors.New("invalid source Git commit message")
	}
	sig := object.Signature{Name: "Multidex", Email: "source@multidex.invalid", When: time.Unix(1, 0).UTC()}
	commit := &object.Commit{TreeHash: plumbing.NewHash(tree), Message: message, Author: sig, Committer: sig}
	if parent != "" {
		commit.ParentHashes = []plumbing.Hash{plumbing.NewHash(parent)}
	}
	encoded := &plumbing.MemoryObject{}
	if err := commit.Encode(encoded); err != nil {
		return "", err
	}
	return s.putEncoded(ctx, encoded)
}

func (s *Store) putEncoded(ctx context.Context, encoded *plumbing.MemoryObject) (string, error) {
	r, err := encoded.Reader()
	if err != nil {
		return "", err
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, r}, MaxMetadataBytes+1))
	if err != nil {
		return "", err
	}
	return s.putObject(ctx, encoded.Type(), raw, MaxMetadataBytes)
}

func (s *Store) putObject(ctx context.Context, kind plumbing.ObjectType, raw []byte, max int64) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	if int64(len(raw)) > max {
		return "", errors.New("source Git object exceeds size limit")
	}
	if err := s.checkUnsupported(); err != nil {
		return "", err
	}
	id := plumbing.ComputeHash(kind, raw).String()
	// Serialize identical-object writers without taking the outer transaction
	// lock. Replacing an open object is not supported by Windows/SMB; rechecking
	// under a fixed bucket lock avoids that replacement entirely. At most 256
	// permanent bucket lock files are needed, regardless of object count.
	lockRel := filepath.Join("multidex-object-locks", id[:2]+".lock")
	if err := s.checkParents(lockRel); err != nil {
		return "", err
	}
	release, err := acquireLock(ctx, filepath.Join(s.root, lockRel))
	if err != nil {
		return "", err
	}
	defer release()
	old, err := s.readObject(ctx, id, kind, max)
	if err == nil {
		if !bytes.Equal(old, raw) {
			return "", fmt.Errorf("%w: object ID collision", ErrCorruptObject)
		}
		// A previous atomic write may have returned a final directory-sync
		// error after its rename became visible. Confirm durability on reuse.
		if err := s.syncDirectory(filepath.Join(s.root, "objects", id[:2])); err != nil {
			return "", err
		}
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	rel := filepath.Join("objects", id[:2], id[2:])
	if err = s.checkParents("objects/file"); err != nil {
		return "", err
	}
	if err = durableMkdir(filepath.Join(s.root, "objects", id[:2])); err != nil {
		return "", err
	}
	var compressed bytes.Buffer
	z := zlib.NewWriter(&compressed)
	if _, err = fmt.Fprintf(z, "%s %d%c", kind.String(), len(raw), 0); err == nil {
		_, err = io.Copy(z, contextReader{ctx, bytes.NewReader(raw)})
	}
	closeErr := z.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = checkContext(ctx); err != nil {
		return "", err
	}
	if err = securematerial.AtomicWrite(filepath.Join(s.root, rel), compressed.Bytes(), max+1<<20); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) ReadBlob(ctx context.Context, id string, max int64) ([]byte, error) {
	if max < 0 || max > MaxBlobBytes {
		return nil, errors.New("invalid source Git blob limit")
	}
	return s.readObject(ctx, id, plumbing.BlobObject, max)
}

func (s *Store) ReadTree(ctx context.Context, id string) ([]Entry, error) {
	raw, err := s.readObject(ctx, id, plumbing.TreeObject, MaxMetadataBytes)
	if err != nil {
		return nil, err
	}
	tree := &object.Tree{}
	if err = tree.Decode(memoryObject(plumbing.TreeObject, raw)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptObject, err)
	}
	if len(tree.Entries) > maxTreeEntries || !sort.IsSorted(object.TreeEntrySorter(tree.Entries)) {
		return nil, fmt.Errorf("%w: invalid tree order or entry count", ErrCorruptObject)
	}
	canonical := &plumbing.MemoryObject{}
	if err = tree.Encode(canonical); err != nil {
		return nil, fmt.Errorf("%w: invalid tree encoding", ErrCorruptObject)
	}
	if canonical.Hash().String() != id {
		return nil, fmt.Errorf("%w: noncanonical tree mode or encoding", ErrCorruptObject)
	}
	entries := make([]Entry, 0, len(tree.Entries))
	names := make(map[string]bool, len(tree.Entries))
	for _, item := range tree.Entries {
		entry := Entry{Name: item.Name, Hash: item.Hash.String()}
		switch item.Mode {
		case filemode.Dir:
			entry.Dir = true
		case filemode.Executable:
			entry.Executable = true
		case filemode.Regular:
		default:
			return nil, fmt.Errorf("%w: unsupported tree mode", ErrCorruptObject)
		}
		if err = validateEntry(entry, names); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCorruptObject, err)
		}
		entries = append(entries, entry)
	}
	return entries, checkContext(ctx)
}

func validateEntry(entry Entry, names map[string]bool) error {
	if err := validName(entry.Name); err != nil {
		return err
	}
	if err := validID(entry.Hash); err != nil {
		return err
	}
	key := strings.ToLower(entry.Name)
	if names[key] || entry.Dir && entry.Executable {
		return errors.New("duplicate or invalid source Git entry")
	}
	names[key] = true
	return nil
}

func (s *Store) ReadCommit(ctx context.Context, id string) (tree, parent, message string, err error) {
	raw, err := s.readObject(ctx, id, plumbing.CommitObject, MaxMetadataBytes)
	if err != nil {
		return "", "", "", err
	}
	commit := &object.Commit{}
	if err = commit.Decode(memoryObject(plumbing.CommitObject, raw)); err != nil {
		return "", "", "", fmt.Errorf("%w: %v", ErrCorruptObject, err)
	}
	tree = commit.TreeHash.String()
	if err = validID(tree); err != nil || len(commit.ParentHashes) > 1 {
		return "", "", "", fmt.Errorf("%w: invalid commit ancestry", ErrCorruptObject)
	}
	if len(commit.ParentHashes) == 1 {
		parent = commit.ParentHashes[0].String()
		if err = validID(parent); err != nil {
			return "", "", "", fmt.Errorf("%w: invalid commit parent", ErrCorruptObject)
		}
	}
	return tree, parent, commit.Message, checkContext(ctx)
}

func memoryObject(kind plumbing.ObjectType, raw []byte) *plumbing.MemoryObject {
	m := &plumbing.MemoryObject{}
	m.SetType(kind)
	_, _ = m.Write(raw)
	return m
}

// Decode loose framing ourselves: go-git's general object Header reader has no
// header ceiling. Neither a forged length nor a zlib bomb may allocate beyond
// this call's explicit budget. Object codecs run only after size/hash checks.
func (s *Store) readObject(ctx context.Context, id string, kind plumbing.ObjectType, max int64) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := validID(id); err != nil {
		return nil, err
	}
	rel := filepath.Join("objects", id[:2], id[2:])
	if err := s.checkParents(rel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if unsupported := s.checkUnsupported(); unsupported != nil {
				return nil, unsupported
			}
		}
		return nil, err
	}
	f, err := openPlain(filepath.Join(s.root, rel), MaxBlobBytes+1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if unsupported := s.checkUnsupported(); unsupported != nil {
				return nil, unsupported
			}
		}
		return nil, err
	}
	defer f.Close()
	compressed := bufio.NewReader(contextReader{ctx, f})
	z, err := zlib.NewReader(compressed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid compression", ErrCorruptObject)
	}
	defer z.Close()
	reader := bufio.NewReaderSize(contextReader{ctx, z}, 128)
	header := make([]byte, 0, 64)
	for len(header) < 64 {
		b, readErr := reader.ReadByte()
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: invalid header", ErrCorruptObject)
		}
		if b == 0 {
			break
		}
		header = append(header, b)
	}
	typeName, sizeText, found := strings.Cut(string(header), " ")
	size, parseErr := strconv.ParseInt(sizeText, 10, 64)
	if len(header) == 64 || !found || parseErr != nil || size < 0 || size > max || strconv.FormatInt(size, 10) != sizeText || typeName != kind.String() {
		return nil, fmt.Errorf("%w: unexpected type or object size", ErrCorruptObject)
	}
	raw, err := io.ReadAll(io.LimitReader(reader, size+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: invalid compressed content", ErrCorruptObject)
	}
	if int64(len(raw)) != size || plumbing.ComputeHash(kind, raw).String() != id {
		return nil, fmt.Errorf("%w: content length or hash mismatch", ErrCorruptObject)
	}
	// The buffered reader implements ReadByte, so zlib stops exactly at its
	// stream boundary; trailing bytes or another stream are not accepted.
	if _, err = compressed.ReadByte(); err != io.EOF {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: trailing compressed data", ErrCorruptObject)
	}
	return raw, checkContext(ctx)
}
