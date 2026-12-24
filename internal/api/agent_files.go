// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleAgentFileList(w http.ResponseWriter, r *http.Request) {
	files, err := s.conversations.ListFiles(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]any{"files": files})
}

func (s *Server) handleAgentFileUpload(w http.ResponseWriter, r *http.Request) {
	// The scoped wrapper authorizes the session first. Fence the same identity
	// again after reading the upload so an expired frame cannot publish a file.
	app, valid := s.optionalAppPrincipal(r)
	if !valid {
		jsonErr(w, "a valid app identity token is required", http.StatusUnauthorized)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	steadyUpload(w, r)
	r.Body = http.MaxBytesReader(w, r.Body, agent.MaxAttachmentBytes+(64<<10))
	multipart, err := r.MultipartReader()
	if err != nil {
		jsonErr(w, "expected a multipart file upload", http.StatusBadRequest)
		return
	}
	part, err := multipart.NextPart()
	if err != nil {
		jsonErr(w, "one file part is required", http.StatusBadRequest)
		return
	}
	_, disposition, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	name := disposition["filename"]
	if err != nil || part.FormName() != "file" || name == "" {
		jsonErr(w, "one named file part is required", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(part, agent.MaxAttachmentBytes+1))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(data)) > agent.MaxAttachmentBytes {
		conversationError(w, &agent.Error{Code: "too_large", Detail: "attachment exceeds 16 MiB"})
		return
	}
	if _, err = multipart.NextPart(); !errors.Is(err, io.EOF) {
		jsonErr(w, "upload must contain exactly one file", http.StatusBadRequest)
		return
	}
	if app != "" && !s.instanceCredentialCurrent(w, r, agent.AgentOwner{Kind: "app", ID: app}, token) {
		return
	}
	file, err := s.conversations.AttachFile(r.Context(), r.PathValue("id"), name, part.Header.Get("Content-Type"), bytes.NewReader(data))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonStatus(w, http.StatusCreated, file)
}

func (s *Server) handleAgentFileRead(w http.ResponseWriter, r *http.Request) {
	offset, err := conversationLimit(r, "offset", 0, int(agent.MaxAttachmentBytes))
	if err != nil {
		conversationError(w, err)
		return
	}
	limit, err := conversationLimit(r, "limit", 4096, 4096)
	if err != nil {
		conversationError(w, err)
		return
	}
	window, err := s.conversations.ReadFile(r.PathValue("id"), r.PathValue("file"), offset, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, window)
}

func (s *Server) handleAgentFileContent(w http.ResponseWriter, r *http.Request) {
	file, stream, err := s.conversations.OpenFile(r.PathValue("id"), r.PathValue("file"))
	if err != nil {
		conversationError(w, err)
		return
	}
	defer stream.Close()
	disposition := "attachment"
	// SVG/HTML and other active formats are always downloads. Only decoded
	// raster types from the file store may be previewed on the host origin.
	switch file.MediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		disposition = "inline"
	}
	w.Header().Set("Content-Type", file.MediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(file.Bytes, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": file.Name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, stream)
}
