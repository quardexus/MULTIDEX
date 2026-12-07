// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
)

// Downloads use the current package extension, including a byte-exact export
// of a legacy archive. The archive itself, manifest and signatures are intact.
func packageExportFilename(filename string) string {
	return strings.TrimSuffix(filename, filepath.Ext(filename)) + qdex.Extension
}

type packageExportError struct {
	status  int
	message string
}

func (err *packageExportError) Error() string { return err.message }

func unavailablePackageExport(message string) error {
	return &packageExportError{http.StatusConflict, message}
}

func writePackageExportError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "private, no-store")
	var exportErr *packageExportError
	if errors.As(err, &exportErr) {
		jsonErr(w, exportErr.message, exportErr.status)
		return
	}
	jsonErr(w, err.Error(), http.StatusInternalServerError)
}

// Keep the verified bytes on the same private file handle through the response.
// An archive replacement must not change a download after its digest was checked.
type packageExportSnapshot struct {
	file     *os.File
	filename string
	sha256   string
	size     int64
}

func (snapshot *packageExportSnapshot) Close() {
	name := snapshot.file.Name()
	snapshot.file.Close()
	os.Remove(name)
}

func (snapshot *packageExportSnapshot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, snapshot.filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Multidex-Package-SHA256", snapshot.sha256)
	w.Header().Set("X-Multidex-Package-Size", strconv.FormatInt(snapshot.size, 10))
	// Export URLs can select a different revision after an update, including two
	// updates within one second. Never let a previous Last-Modified/ETag turn a
	// verified new package into 304 with the browser's previous package body.
	request := r.Clone(r.Context())
	if request.Header.Get("If-Range") != "" {
		request.Header.Del("Range") // A range bound to an old revision must be resent in full.
	}
	for _, header := range []string{"If-Modified-Since", "If-Unmodified-Since", "If-None-Match", "If-Match", "If-Range"} {
		request.Header.Del(header)
	}
	http.ServeContent(w, request, snapshot.filename, time.Time{}, snapshot.file)
}

func (s *Server) prepareInstalledPackageExport(ctx context.Context, name string) (*packageExportSnapshot, error) {
	if !moduleNameRe.MatchString(name) {
		return nil, &packageExportError{http.StatusBadRequest, "invalid app name"}
	}
	_, release, err := s.moduleOps.acquire(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release() // Selection/copy is serialized; network streaming is not.
	manifest, err := s.readInstalledManifest(name)
	if err != nil {
		return nil, &packageExportError{http.StatusNotFound, "no installed package for " + name}
	}
	receipt, valid, err := s.validatedModuleActivationReceipt(name)
	if err != nil || !valid || receipt.Version != manifest.Version || receipt.PackageDigest == "" {
		return nil, unavailablePackageExport("Cannot identify the installed package revision for " + name + "; reinstall its approved package before exporting.")
	}
	releases, err := s.store.ListReleases(name, false, "")
	if err != nil {
		return nil, err
	}
	for _, archived := range releases {
		if archived.Version == manifest.Version && strings.EqualFold(archived.Sha256, receipt.PackageDigest) {
			return s.prepareArchivedPackageExport(name, manifest.Version, archived.Channel, receipt.PackageDigest)
		}
	}
	return nil, unavailablePackageExport(fmt.Sprintf("The installed package %s v%s is not available in the archive. Reinstall this package to archive it; an older archive will not be exported.", name, manifest.Version))
}

// expectedDigest is the protected installed receipt for current exports. An
// explicit historical download instead checks the selected release's digest.
func (s *Server) prepareArchivedPackageExport(name, version, channel, expectedDigest string) (*packageExportSnapshot, error) {
	if !moduleNameRe.MatchString(name) || !moduleVersionRe.MatchString(version) || !validArchivedChannel(channel) {
		return nil, &packageExportError{http.StatusBadRequest, "invalid app name, version or channel"}
	}
	source, release, err := s.store.OpenRelease(name, version, channel)
	if err != nil {
		return nil, &packageExportError{http.StatusNotFound, "no archived package for " + name + " v" + version}
	}
	defer source.Close()
	if expectedDigest == "" {
		expectedDigest = release.Sha256
	}
	want, err := hex.DecodeString(expectedDigest)
	if err != nil || len(want) != sha256.Size {
		return nil, unavailablePackageExport("The archived package has no valid digest; reinstall its approved package before exporting.")
	}
	root := s.securityDir
	if root == "" {
		root = os.TempDir()
	}
	dir := filepath.Join(root, "package-snapshots")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, "export-*.qbox")
	if err != nil {
		return nil, err
	}
	snapshot := &packageExportSnapshot{file: file, filename: name + "-" + version + qdex.Extension}
	complete := false
	defer func() {
		if !complete {
			snapshot.Close()
		}
	}()
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(source, installer.MaxDexArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	if size > installer.MaxDexArchiveBytes {
		return nil, unavailablePackageExport("The archived package exceeds the export size limit.")
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), expectedDigest) {
		return nil, unavailablePackageExport("The archived package does not match the requested revision; reinstall its approved package before exporting.")
	}
	if err := validatePackageExportIdentity(file, size, name, version); err != nil {
		return nil, unavailablePackageExport("The archived package identity is invalid: " + err.Error())
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	snapshot.sha256 = strings.ToLower(expectedDigest)
	snapshot.size = size
	complete = true
	return snapshot, nil
}

func validatePackageExportIdentity(file *os.File, size int64, name, version string) error {
	// The catalog hashes current bytes; it is not supplier authenticity proof.
	// Historical downloads must verify every signed payload entry from the same
	// private handle we serve, just as current exports are receipt-bound.
	signature, err := installer.VerifySignatureFile(file)
	if err != nil {
		return err
	}
	if !signature.Present || !signature.Valid {
		return fmt.Errorf("package author signature is absent or invalid: %s", signature.Reason)
	}
	archive, err := zip.NewReader(file, size)
	if err != nil {
		return err
	}
	if len(archive.File) > installer.MaxArchiveEntries {
		return fmt.Errorf("too many archive entries")
	}
	var manifest *zip.File
	for _, entry := range archive.File {
		if entry.Name == "manifest.json" {
			if manifest != nil {
				return fmt.Errorf("duplicate manifest")
			}
			manifest = entry
		}
	}
	if manifest == nil || manifest.UncompressedSize64 > uint64(installer.MaxManifestBytes) {
		return fmt.Errorf("missing or oversized manifest")
	}
	reader, err := manifest.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, installer.MaxManifestBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > installer.MaxManifestBytes {
		return fmt.Errorf("oversized manifest")
	}
	var identity struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return err
	}
	if identity.Name != name || identity.Version != version {
		return fmt.Errorf("manifest does not match requested app and version")
	}
	return nil
}
