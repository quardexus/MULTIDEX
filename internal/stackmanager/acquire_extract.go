// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

type acquisitionEntry struct {
	name, kind, target string
	mode               os.FileMode
	size               int64
}
type acquisitionExtractor struct {
	ctx           context.Context
	root          string
	entries       map[string]acquisitionEntry
	folded        map[string]string
	caseSensitive bool
	size          int64
	count         int
}

// stagingRootCaseSensitive probes whether the owned extraction directory
// distinguishes uppercase and lowercase paths. Linux distributions such as
// python-build-standalone ship standard Unix terminfo directories (A vs a)
// that are valid on case-sensitive Linux filesystems but would collide on
// case-insensitive hosts or mounts.
func stagingRootCaseSensitive(root string) bool {
	lower := filepath.Join(root, ".mdx-case-probe-a")
	upper := filepath.Join(root, ".mdx-case-probe-A")
	file, err := os.OpenFile(lower, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	_ = file.Close()
	defer os.Remove(lower)
	_, err = os.Lstat(upper)
	return errors.Is(err, os.ErrNotExist)
}

func portableArchivePath(value string) (string, error) {
	value = strings.TrimSuffix(value, "/")
	if value == "" || len(value) > 4096 || strings.ContainsAny(value, "\\:\x00\r\n") || strings.HasPrefix(value, "/") || path.Clean(value) != value || value == ".." || strings.HasPrefix(value, "../") {
		return "", errors.New("SDK archive contains an unsafe path")
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || strings.TrimRight(part, ". ") != part || strings.ContainsAny(part, `<>"|?*`) {
			return "", errors.New("SDK archive contains a non-portable path")
		}
		base := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9' {
			return "", errors.New("SDK archive contains a reserved device path")
		}
	}
	return value, nil
}

func (x *acquisitionExtractor) register(entry acquisitionEntry) error {
	name, err := portableArchivePath(entry.name)
	if err != nil {
		return err
	}
	entry.name = name
	if err := x.ctx.Err(); err != nil {
		return err
	}
	parent := path.Dir(name)
	if parent != "." {
		if err := x.register(acquisitionEntry{name: parent, kind: "dir", mode: 0755}); err != nil {
			return err
		}
	}
	if prior, exists := x.entries[name]; exists {
		if prior.kind == "dir" && entry.kind == "dir" {
			return nil
		}
		return errors.New("SDK archive has duplicate or case-colliding paths")
	}
	key := strings.ToLower(name)
	if !x.caseSensitive {
		if other, exists := x.folded[key]; exists {
			prior := x.entries[other]
			if other == name && prior.kind == "dir" && entry.kind == "dir" {
				return nil
			}
			return errors.New("SDK archive has duplicate or case-colliding paths")
		}
	}
	x.count++
	if x.count > acquireEntryLimit {
		return errors.New("SDK archive has too many entries")
	}
	if entry.size < 0 || entry.size > acquireFileLimit || x.size+entry.size > acquireExpandedLimit {
		return errors.New("SDK archive exceeds its expanded size bound")
	}
	x.size += entry.size
	if !x.caseSensitive {
		x.folded[key] = name
	}
	x.entries[name] = entry
	if entry.kind == "dir" {
		return os.Mkdir(filepath.Join(x.root, filepath.FromSlash(name)), 0755)
	}
	return nil
}

func (x *acquisitionExtractor) write(entry acquisitionEntry, reader io.Reader) error {
	if err := x.register(entry); err != nil {
		return err
	}
	mode := os.FileMode(0644)
	if entry.mode&0111 != 0 {
		mode = 0755
	}
	destination := filepath.Join(x.root, filepath.FromSlash(entry.name))
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyN(file, acquisitionContextReader{x.ctx, reader}, entry.size)
	closeErr := file.Close()
	return errors.Join(copyErr, closeErr)
}

type acquisitionContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r acquisitionContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// Links are materialized into regular files/directories after the archive is
// completely indexed. No archive link ever becomes a host filesystem link.
func (x *acquisitionExtractor) materialize(entry acquisitionEntry, visiting map[string]bool) (string, error) {
	if err := x.ctx.Err(); err != nil {
		return "", err
	}
	if entry.kind != "link" {
		return entry.name, nil
	}
	if visiting[entry.name] || len(visiting) > 64 {
		return "", errors.New("SDK archive link cycle or depth limit")
	}
	visiting[entry.name] = true
	defer delete(visiting, entry.name)
	target, exists := x.entries[entry.target]
	if !exists {
		return "", errors.New("SDK archive link target is missing")
	}
	resolved, err := x.materialize(target, visiting)
	if err != nil {
		return "", err
	}
	return resolved, nil
}
func (x *acquisitionExtractor) copyAlias(destination, source string) error {
	if x.count++; x.count > acquireEntryLimit {
		return errors.New("SDK materialized links exceed entry limit")
	}
	from := filepath.Join(x.root, filepath.FromSlash(source))
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("SDK link did not resolve to a regular file")
	}
	if x.size+info.Size() > acquireExpandedLimit {
		return errors.New("SDK materialized links exceed size limit")
	}
	x.size += info.Size()
	to := filepath.Join(x.root, filepath.FromSlash(destination))
	if err := os.MkdirAll(filepath.Dir(to), 0755); err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, acquisitionContextReader{x.ctx, in})
	return errors.Join(copyErr, out.Close())
}
func (x *acquisitionExtractor) links() error {
	names := make([]string, 0, len(x.entries))
	for name := range x.entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry := x.entries[name]
		if entry.kind != "link" {
			continue
		}
		resolved, err := x.materialize(entry, map[string]bool{})
		if err != nil {
			return err
		}
		target := x.entries[resolved]
		if target.kind != "dir" {
			if err := x.copyAlias(name, resolved); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(name, resolved+"/") {
			return errors.New("SDK directory link contains itself")
		}
		if err := os.Mkdir(filepath.Join(x.root, filepath.FromSlash(name)), 0755); err != nil {
			return err
		}
		for _, child := range names {
			if !strings.HasPrefix(child, resolved+"/") {
				continue
			}
			value := x.entries[child]
			destination := name + strings.TrimPrefix(child, resolved)
			if value.kind == "dir" {
				if err := os.MkdirAll(filepath.Join(x.root, filepath.FromSlash(destination)), 0755); err != nil {
					return err
				}
				continue
			}
			childResolved, err := x.materialize(value, map[string]bool{name: true})
			if err != nil {
				return err
			}
			if x.entries[childResolved].kind == "dir" {
				return errors.New("SDK nested directory aliases require an explicit distribution layout")
			}
			if err := x.copyAlias(destination, childResolved); err != nil {
				return err
			}
		}
	}
	return nil
}

func acquisitionArchiveName(value string, a acquisitionArtifact) (string, bool, error) {
	for strings.HasPrefix(value, "./") {
		value = strings.TrimPrefix(value, "./")
	}
	if value == "" || value == "." {
		return "", false, nil
	}
	clean, err := portableArchivePath(value)
	if err != nil {
		return "", false, err
	}
	if a.RustTarget == "" {
		return clean, true, nil
	}
	parts := strings.Split(clean, "/")
	if len(parts) < 3 {
		return "", false, nil
	}
	if parts[1] != "rustc" && parts[1] != "cargo" && parts[1] != "rust-std-"+a.RustTarget {
		return "", false, nil
	}
	if parts[2] != "bin" && parts[2] != "lib" && parts[2] != "libexec" && parts[2] != "share" {
		return "", false, nil
	}
	return strings.Join(parts[2:], "/"), true, nil
}
func acquisitionLinkTarget(original, link string, hard bool, a acquisitionArtifact) (string, error) {
	if link == "" || strings.ContainsAny(link, "\\:\x00\r\n") || strings.HasPrefix(link, "/") {
		return "", errors.New("SDK archive contains an absolute or unsafe link")
	}
	value := path.Clean(path.Join(path.Dir(original), link))
	if hard {
		value = path.Clean(link)
	}
	resolved, keep, err := acquisitionArchiveName(value, a)
	if err != nil {
		return "", err
	}
	if !keep {
		return "", errors.New("SDK link points outside selected components")
	}
	return resolved, nil
}

func extractAcquisition(ctx context.Context, archive, root string, a acquisitionArtifact) error {
	caseSensitive := a.allowCaseDistinct && stagingRootCaseSensitive(root)
	x := &acquisitionExtractor{ctx: ctx, root: root, entries: map[string]acquisitionEntry{}, folded: map[string]string{}, caseSensitive: caseSensitive}
	if a.Format == "zip" {
		input, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		defer input.Close()
		if len(input.File) > acquireEntryLimit {
			return errors.New("SDK archive has too many entries")
		}
		for _, file := range input.File {
			name, keep, err := acquisitionArchiveName(file.Name, a)
			if err != nil {
				return err
			}
			if !keep {
				continue
			}
			if file.UncompressedSize64 > uint64(acquireFileLimit) {
				return errors.New("SDK archive entry exceeds size limit")
			}
			entry := acquisitionEntry{name: name, kind: "file", mode: file.Mode(), size: int64(file.UncompressedSize64)}
			if file.FileInfo().IsDir() {
				entry.kind = "dir"
				entry.size = 0
				if err := x.register(entry); err != nil {
					return err
				}
				continue
			}
			reader, err := file.Open()
			if err != nil {
				return err
			}
			if file.Mode()&os.ModeSymlink != 0 {
				data, readErr := io.ReadAll(io.LimitReader(reader, 4097))
				reader.Close()
				if readErr != nil {
					return readErr
				}
				if len(data) > 4096 {
					return errors.New("SDK link exceeds length bound")
				}
				entry.kind = "link"
				entry.size = 0
				entry.target, err = acquisitionLinkTarget(file.Name, string(data), false, a)
				if err != nil {
					return err
				}
				if err := x.register(entry); err != nil {
					return err
				}
			} else {
				err = x.write(entry, reader)
				closeErr := reader.Close()
				if err != nil || closeErr != nil {
					return errors.Join(err, closeErr)
				}
			}
		}
	} else if a.Format == "tar.gz" {
		file, err := os.Open(archive)
		if err != nil {
			return err
		}
		defer file.Close()
		gzipReader, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer gzipReader.Close()
		input := tar.NewReader(acquisitionContextReader{ctx, gzipReader})
		var expanded int64
		for count := 0; ; count++ {
			if count > acquireEntryLimit {
				return errors.New("SDK archive has too many entries")
			}
			header, err := input.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if header.Size < 0 || header.Size > acquireFileLimit || expanded+header.Size > acquireExpandedLimit {
				return errors.New("SDK archive exceeds total expanded bounds")
			}
			expanded += header.Size
			name, keep, err := acquisitionArchiveName(header.Name, a)
			if err != nil {
				return err
			}
			if !keep {
				continue
			}
			entry := acquisitionEntry{name: name, kind: "file", mode: os.FileMode(header.Mode), size: header.Size}
			switch header.Typeflag {
			case tar.TypeDir:
				entry.kind = "dir"
				entry.size = 0
				err = x.register(entry)
			case tar.TypeReg, tar.TypeRegA:
				err = x.write(entry, input)
			case tar.TypeSymlink, tar.TypeLink:
				entry.kind = "link"
				entry.size = 0
				entry.target, err = acquisitionLinkTarget(header.Name, header.Linkname, header.Typeflag == tar.TypeLink, a)
				if err == nil {
					err = x.register(entry)
				}
			default:
				err = errors.New("SDK archive contains unsupported special files")
			}
			if err != nil {
				return err
			}
		}
		if n, err := io.Copy(io.Discard, io.LimitReader(acquisitionContextReader{ctx, gzipReader}, (128<<10)+1)); err != nil {
			return err
		} else if n > 128<<10 {
			return errors.New("SDK tar archive has excessive trailing compressed content")
		}
	} else {
		return errors.New("unsupported SDK archive format")
	}
	return x.links()
}

func findAcquiredExecutable(root string, p Provider, host Target, explicit string) (string, error) {
	if explicit != "" {
		name, err := portableArchivePath(explicit)
		if err != nil {
			return "", err
		}
		result := filepath.Join(root, filepath.FromSlash(name))
		info, err := os.Lstat(result)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("declared SDK executable is missing")
		}
		return result, nil
	}
	names := map[string]bool{}
	for _, name := range p.ExecutableNames {
		names[name] = true
		if host.OS == "windows" {
			names[name+".exe"] = true
		}
	}
	candidates := []string{}
	err := filepath.WalkDir(root, func(file string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		base := entry.Name()
		if !names[base] {
			return nil
		}
		rel, _ := filepath.Rel(root, file)
		slash := filepath.ToSlash(rel)
		if strings.HasSuffix(slash, "/bin/"+base) || path.Dir(slash) == "bin" || p.ID == "multidex.node" && host.OS == "windows" || p.ID == "multidex.python" && host.OS == "windows" || path.Dir(slash) == "." {
			candidates = append(candidates, file)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// A distribution may provide python and python3 aliases. Prefer the exact
	// registered order; all candidates must have an unambiguous bin location.
	for _, preferred := range p.ExecutableNames {
		if host.OS == "windows" {
			preferred += ".exe"
		}
		matches := []string{}
		for _, candidate := range candidates {
			if filepath.Base(candidate) == preferred {
				matches = append(matches, candidate)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return "", fmt.Errorf("ambiguous SDK executable %s", preferred)
		}
	}
	return "", &Failure{Code: "executable_missing", Message: "The verified archive lacks this provider's executable at its expected runtime layout."}
}
