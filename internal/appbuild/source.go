// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/installer"
)

const maxQueryBytes = 6 << 10

func validPath(name string) error {
	if name == "" || !utf8.ValidString(name) || name == "." || path.IsAbs(name) || path.Clean(name) != name || strings.ContainsAny(name, "\\:=<>\"|?*") {
		return fmt.Errorf("invalid package-relative path %q", name)
	}
	for _, r := range name {
		if r < 32 || r == 127 {
			return fmt.Errorf("path contains control characters")
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == ".." || strings.TrimRight(part, ". ") != part {
			return fmt.Errorf("ambiguous package path")
		}
		stem := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		switch stem {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
			return fmt.Errorf("reserved device path")
		}
		if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
			suffix := stem[3:]
			if len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '9' || suffix == "¹" || suffix == "²" || suffix == "³" {
				return fmt.Errorf("reserved device path")
			}
		}
	}
	return nil
}

// The signature and the publisher attestation carrier are written by the
// signer from the host's own state; neither is ever authored source.
func editablePath(name string) bool {
	return !strings.EqualFold(name, "manifest.json") && !strings.EqualFold(name, projectRecipePath) && !strings.EqualFold(name, installer.SignatureName) && !strings.EqualFold(name, installer.AttestationName) && !strings.HasPrefix(strings.ToLower(name), plannedBuildPrefix)
}

func executablePath(m installer.Manifest, name string) bool {
	if m.Package != nil {
		for _, artifact := range m.Package.Artifacts {
			if strings.EqualFold(name, artifact.Path) && (artifact.Role == "executable" || artifact.Role == "library") {
				return true
			}
		}
	}
	for _, output := range m.Executable {
		if strings.EqualFold(name, output) {
			return true
		}
	}
	return false
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := checkContext(r.ctx); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func readRegular(ctx context.Context, path string, maximum int64) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > maximum {
		return nil, fmt.Errorf("file is not a regular file within package bounds")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(before, current) {
		return nil, fmt.Errorf("file changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maximum || int64(len(raw)) != before.Size() {
		return nil, fmt.Errorf("file size changed or exceeds package bounds")
	}
	return raw, checkContext(ctx)
}

func digestBytes(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func digestRegular(ctx context.Context, path string, maximum int64) (string, int64, error) {
	return streamRegular(ctx, path, maximum, nil)
}

func writeFile(ctx context.Context, name string, raw []byte, exclusive bool) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if exclusive {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(name, flags, 0600)
	if errors.Is(err, os.ErrPermission) && !exclusive {
		// A package can bring read-only files.
		if info, statErr := os.Lstat(name); statErr == nil && info.Mode().IsRegular() && os.Chmod(name, 0600) == nil {
			f, err = os.OpenFile(name, flags, 0600)
		}
	}
	if err != nil {
		return err
	}
	_, err = io.Copy(f, contextReader{ctx, bytes.NewReader(raw)})
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func copyRegular(ctx context.Context, source, dest string, maximum int64) error {
	return streamCopyRegular(ctx, source, dest, maximum, nil, true)
}

func scanTree(ctx context.Context, root string) ([]File, error) {
	manifest, err := installer.ReadInstalledManifest(root)
	if err != nil {
		return nil, err
	}
	return scanTreeWithManifest(ctx, root, manifest)
}

func scanArtifactTree(ctx context.Context, a Artifact) ([]File, error) {
	if a.BuildSpec == nil {
		manifest, err := installer.ReadInstalledManifest(a.TreeDir)
		if err != nil {
			return nil, err
		}
		a.Manifest = *manifest
	}
	return scanTreeWithArtifact(ctx, a)
}

func scanTreeWithManifest(ctx context.Context, root string, manifest *installer.Manifest) ([]File, error) {
	return scanTreeWithArtifact(ctx, Artifact{TreeDir: root, Manifest: *manifest})
}

func scanTreeWithArtifact(ctx context.Context, a Artifact) ([]File, error) {
	root, manifest := a.TreeDir, &a.Manifest
	if err := realDirectory(root); err != nil {
		return nil, err
	}
	files := []File{}
	names := map[string]bool{}
	var total uint64
	var imagesTotal uint64
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = checkContext(ctx); err != nil {
			return err
		}
		if name == root {
			return nil
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if err = validPath(rel); err != nil {
			return err
		}
		key := strings.ToLower(rel)
		if names[key] {
			return fmt.Errorf("case-colliding package paths")
		}
		names[key] = true
		if len(names) > installer.MaxArchiveEntries {
			return fmt.Errorf("package has too many entries")
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not package source")
		}
		if entry.IsDir() {
			return nil
		}
		// A carrier left in a tree (an imported package of another publisher)
		// is not candidate content: the signer settles it at packaging time.
		if rel == installer.SignatureName || rel == installer.AttestationName {
			return nil
		}
		if containerFileAllowed(a, rel) {
			digest, size, err := digestRegular(ctx, name, maxContainerImageBytes)
			if err != nil {
				return err
			}
			file := File{Path: rel, Bytes: size, SHA256: digest, Role: containerImageRole}
			if err := validateContainerFile(a, file); err != nil {
				return err
			}
			imagesTotal += uint64(size)
			if imagesTotal > maxContainerImagesBytes {
				return fmt.Errorf("container images exceed expanded payload limit")
			}
			files = append(files, file)
			return nil
		}
		raw, err := readRegular(ctx, name, int64(installer.MaxArchiveEntryBytes))
		if err != nil {
			return err
		}
		total += uint64(len(raw))
		if total > installer.MaxArchiveExpandedBytes {
			return fmt.Errorf("package expansion exceeds installer limit")
		}
		text := utf8.Valid(raw) && !bytes.ContainsRune(raw, 0)
		editable := editablePath(rel) && !executablePath(*manifest, rel)
		if manifest.Package != nil && !text {
			editable = false
		}
		files = append(files, File{Path: rel, Bytes: int64(len(raw)), SHA256: digestBytes(raw), Text: text, Editable: editable})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func fileByPath(a Artifact, name string) (File, bool) {
	i := sort.Search(len(a.Files), func(i int) bool { return a.Files[i].Path >= name })
	if i < len(a.Files) && a.Files[i].Path == name {
		return a.Files[i], true
	}
	return File{}, false
}

func verifiedFile(ctx context.Context, a Artifact, f File) ([]byte, error) {
	if f.Role == containerImageRole {
		return nil, fmt.Errorf("container images are streamed artifacts, not readable source blobs")
	}
	var raw []byte
	var err error
	if a.Source != nil {
		entry, ok := a.sourceFiles[f.Path]
		if !ok || a.sourceStore == nil {
			return nil, fmt.Errorf("source commit is not attached")
		}
		raw, err = a.sourceStore.ReadBlob(ctx, entry.hash, f.Bytes)
	} else if a.TreeDir != "" {
		raw, err = readRegular(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(f.Path)), int64(installer.MaxArchiveEntryBytes))
		if errors.Is(err, os.ErrNotExist) && a.legacyWorkspace != nil {
			fresh, reloadErr := refreshLegacySource(ctx, a)
			if reloadErr != nil {
				return nil, reloadErr
			}
			return verifiedFile(ctx, fresh, f)
		}
	} else {
		return nil, fmt.Errorf("source has no captured content")
	}
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != f.Bytes || digestBytes(raw) != f.SHA256 {
		return nil, fmt.Errorf("source file changed: %s", f.Path)
	}
	return raw, nil
}

func copyIndexedTree(ctx context.Context, source, dest string, files []File) error {
	base := Artifact{TreeDir: source}
	for _, f := range files {
		if f.Role == containerImageRole {
			if f.Bytes <= 0 || f.Bytes > maxContainerImageBytes || !hashPattern.MatchString(f.SHA256) || f.Text || f.Editable {
				return fmt.Errorf("invalid container image index")
			}
			if err := validPath(f.Path); err != nil {
				return err
			}
			if err := streamCopyRegular(ctx, filepath.Join(source, filepath.FromSlash(f.Path)), filepath.Join(dest, filepath.FromSlash(f.Path)), maxContainerImageBytes, &f, true); err != nil {
				return err
			}
			info, err := os.Lstat(filepath.Join(source, filepath.FromSlash(f.Path)))
			if err != nil {
				return err
			}
			if err := os.Chmod(filepath.Join(dest, filepath.FromSlash(f.Path)), info.Mode().Perm()); err != nil {
				return err
			}
			continue
		}
		raw, err := verifiedFile(ctx, base, f)
		if err != nil {
			return err
		}
		sourceInfo, err := os.Lstat(filepath.Join(source, filepath.FromSlash(f.Path)))
		if err != nil || !sourceInfo.Mode().IsRegular() {
			return fmt.Errorf("source file permissions unavailable: %s", f.Path)
		}
		target := filepath.Join(dest, filepath.FromSlash(f.Path))
		if err = writeFile(ctx, target, raw, true); err != nil {
			return err
		}
		// A preserved native script command can launch an executable source
		// directly. Keep those ordinary file permissions while retaining the
		// private artifact directory as its access boundary.
		if err = os.Chmod(target, sourceInfo.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func queryFits(value any) bool {
	raw, err := json.Marshal(value)
	return err == nil && len(raw) <= maxQueryBytes
}
func offsetPointer(value int) *int { return &value }

func (w *Workspace) List(ctx context.Context, owner, ref string, offset, limit int) (FilePage, error) {
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return FilePage{}, err
	}
	if offset < 0 || offset > len(a.Files) || limit < 1 || limit > 50 {
		return FilePage{}, fmt.Errorf("invalid file page")
	}
	out := FilePage{Ref: ref, Files: []File{}, Total: len(a.Files)}
	end := offset
	for end < len(a.Files) && len(out.Files) < limit {
		out.Files = append(out.Files, a.Files[end])
		out.NextOffset = offsetPointer(end + 1)
		if !queryFits(out) {
			out.Files = out.Files[:len(out.Files)-1]
			break
		}
		end++
	}
	out.NextOffset = nil
	if end < len(a.Files) {
		out.NextOffset = offsetPointer(end)
	}
	if len(out.Files) == 0 && end < len(a.Files) {
		return FilePage{}, fmt.Errorf("file index entry exceeds response budget")
	}
	return out, nil
}

func (w *Workspace) Read(ctx context.Context, owner, ref, name string, offset, limit int) (TextWindow, error) {
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return TextWindow{}, err
	}
	if err = validPath(name); err != nil {
		return TextWindow{}, err
	}
	f, exists := fileByPath(a, name)
	if !exists {
		return TextWindow{}, fmt.Errorf("file is not in this artifact")
	}
	if !f.Text {
		return TextWindow{}, fmt.Errorf("file is not supported UTF-8 text")
	}
	raw, err := verifiedFile(ctx, a, f)
	if err != nil {
		return TextWindow{}, err
	}
	totalChars := utf8.RuneCount(raw)
	if offset < 0 || offset > totalChars || limit < 1 || limit > 4096 {
		return TextWindow{}, fmt.Errorf("invalid text window")
	}
	out := TextWindow{Ref: ref, Path: name, SHA256: f.SHA256, Bytes: f.Bytes, TotalChars: totalChars, Offset: offset}
	startByte := byteAtRune(raw, offset)
	end := min(totalChars, offset+limit)
	for {
		out.Text = string(raw[startByte : startByte+byteAtRune(raw[startByte:], end-offset)])
		out.Truncated = end < totalChars
		out.NextOffset = nil
		if out.Truncated {
			out.NextOffset = offsetPointer(end)
		}
		if queryFits(out) {
			break
		}
		if end == offset {
			return TextWindow{}, fmt.Errorf("text metadata exceeds response budget")
		}
		end = offset + (end-offset)*3/4
	}
	if end == offset && offset < totalChars {
		return TextWindow{}, fmt.Errorf("text window cannot fit response budget")
	}
	return out, nil
}

func (w *Workspace) Search(ctx context.Context, owner, ref, name, query string, offset, limit int) (SearchPage, error) {
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return SearchPage{}, err
	}
	if query == "" || !utf8.ValidString(query) || len(query) > 4096 || offset < 0 || limit < 1 || limit > 20 {
		return SearchPage{}, fmt.Errorf("invalid source search")
	}
	if name != "" {
		if err = validPath(name); err != nil {
			return SearchPage{}, err
		}
		if _, ok := fileByPath(a, name); !ok {
			return SearchPage{}, fmt.Errorf("file is not in this artifact")
		}
	}
	out := SearchPage{Ref: ref, Hits: []SearchHit{}}
	seen := 0
	for _, f := range a.Files {
		if !f.Text || name != "" && f.Path != name {
			continue
		}
		raw, err := verifiedFile(ctx, a, f)
		if err != nil {
			return SearchPage{}, err
		}
		from := 0
		for from <= len(raw) {
			if err = checkContext(ctx); err != nil {
				return SearchPage{}, err
			}
			match := bytes.Index(raw[from:], []byte(query))
			if match < 0 {
				break
			}
			at := from + match
			from = at + len(query)
			if seen < offset {
				seen++
				continue
			}
			if len(out.Hits) == limit {
				out.NextOffset = offsetPointer(seen)
				return out, nil
			}
			start := utf8.RuneCount(raw[:at])
			beginByte, before := at, 0
			for before < 80 && beginByte > 0 {
				_, size := utf8.DecodeLastRune(raw[:beginByte])
				beginByte -= size
				before++
			}
			// Context is bounded even when the match sits on a giant minified line.
			contextChars := min(240, before+utf8.RuneCountInString(query)+80)
			endByte := beginByte + byteAtRune(raw[beginByte:], contextChars)
			hit := SearchHit{Path: f.Path, SHA256: f.SHA256, Text: string(raw[beginByte:endByte]), Offset: start, ContextOffset: start - before}
			out.Hits = append(out.Hits, hit)
			out.NextOffset = offsetPointer(seen + 1)
			if !queryFits(out) {
				out.Hits = out.Hits[:len(out.Hits)-1]
				if len(out.Hits) == 0 {
					return SearchPage{}, fmt.Errorf("search hit exceeds response budget")
				}
				out.NextOffset = offsetPointer(seen)
				return out, nil
			}
			seen++
		}
	}
	if offset > seen {
		return SearchPage{}, fmt.Errorf("search offset exceeds matching hits")
	}
	out.NextOffset = nil
	return out, nil
}

// Translate only the required prefix, without allocating a rune copy of a
// potentially large source file for every small window or search hit.
func byteAtRune(raw []byte, count int) int {
	offset := 0
	for n := 0; n < count && offset < len(raw); n++ {
		_, size := utf8.DecodeRune(raw[offset:])
		offset += size
	}
	return offset
}
