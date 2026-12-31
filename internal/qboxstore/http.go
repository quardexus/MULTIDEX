// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// HTTP helpers for the embedded peer catalog.
package qboxstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ServeProductsRequest is the negotiated HTTP entry point.
func (s *Store) ServeProductsRequest(w http.ResponseWriter, r *http.Request, publicOnly bool) {
	c, err := requestCapabilities(r)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.serveCompatibleProducts(w, publicOnly, c)
}

func requestCapabilities(r *http.Request) (ClientCapabilities, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return ClientCapabilities{}, fmt.Errorf("invalid query encoding")
	}
	return ParseClientCapabilities(query)
}

func (s *Store) serveCompatibleProducts(w http.ResponseWriter, publicOnly bool, c ClientCapabilities) {
	products, err := s.CompatibleProducts(publicOnly, c)
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"products": products})
}

// ServeReleases writes a product releases response.
func (s *Store) ServeReleases(w http.ResponseWriter, r *http.Request, name string, publicOnly bool, basePath string, channels ...string) {
	baseURL := requestBaseURL(r, basePath)
	c, err := requestCapabilities(r)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(channels) > 0 {
		if c.Channel != "" && c.Channel != channels[0] {
			writeJSONError(w, "conflicting channel", http.StatusBadRequest)
			return
		}
		c.Channel = channels[0]
	}
	releases, err := s.CompatibleReleases(name, publicOnly, baseURL, c)
	if err != nil {
		writeStoreError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"product": name, "releases": releases})
}

// ServeDownload sends an archived package if allowed by sharing policy.
// The download name uses .qbox without changing any signed archive bytes.
func (s *Store) ServeDownload(w http.ResponseWriter, r *http.Request, name, version, filename string, publicOnly bool) {
	path, err := s.downloadPath(name, version, filename, publicOnly, r.URL.Query().Get("channel"))
	if err != nil {
		writeStoreError(w, err, http.StatusBadRequest)
		return
	}
	downloadName := strings.TrimSuffix(filename, filepath.Ext(filename)) + qdex.Extension
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadName}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.serveArchive(w, r, path)
}

func requestBaseURL(r *http.Request, basePath string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := r.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		first, _, _ := strings.Cut(forwarded, ",")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "https":
			scheme = "https"
		case "http":
			scheme = "http"
		}
	}
	return scheme + "://" + r.Host + strings.TrimRight(basePath, "/")
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, msg string, status int) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeStoreError keeps what the file system said in the log: it names the folders of this computer.
func writeStoreError(w http.ResponseWriter, err error, status int) {
	var path *fs.PathError
	var rename *os.LinkError
	if status >= 500 || errors.As(err, &path) || errors.As(err, &rename) {
		log.Printf("package store: %v", err)
		err = errors.New("the package store could not read its files")
	}
	writeJSONError(w, err.Error(), status)
}

// Reopen relative to a directory handle so a raced ancestor cannot redirect
// a validated package path outside the archive. Serve the same open file.
func (s *Store) serveArchive(w http.ResponseWriter, r *http.Request, path string) {
	rel, err := filepath.Rel(s.root, path)
	if err != nil || !s.isValidStorePath(path) {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	file, err := root.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}
