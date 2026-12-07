// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Package appbuild prepares complete application candidates without inference,
// signing authority, installation or conversation policy.
package appbuild

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/sourcegit"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const MaxChangeBytes = 256 << 10
const MaxChanges = 64
const maxRecordBytes int64 = 4 << 20
const recordFormat = "mdx-appbuild/1"
const gitRecordFormat = "mdx-appbuild/2"

// ErrInvalidChanges marks a change list rejected against an immutable base:
// no candidate exists afterwards, so the author may correct and retry it.
var ErrInvalidChanges = errors.New("invalid file changes")

// ChangeError keeps the exact rejection text while classifying it.
type ChangeError struct {
	Err    error
	Detail *ChangeDiagnostic
}

// ChangeDiagnostic identifies a rejected edit without returning source content.
type ChangeDiagnostic struct {
	Code           string `json:"code"`
	Path           string `json:"path,omitempty"`
	EditIndex      *int   `json:"edit_index,omitempty"`
	MatchCount     *int   `json:"match_count,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	ActualSHA256   string `json:"actual_sha256,omitempty"`
}

func (e *ChangeError) Error() string        { return e.Err.Error() }
func (e *ChangeError) Unwrap() error        { return e.Err }
func (e *ChangeError) Is(target error) bool { return target == ErrInvalidChanges }

// Workspace is one artifact store. Artifact paths are always derived from root.
type Workspace struct {
	root          string
	sealMu        sync.Mutex
	write         func(string, []byte, int64) error
	mkdirAll      func(string, os.FileMode) error
	remove        func(string) error
	goRuntimeRoot string
	sources       *sourcegit.Store
}

type Binding struct {
	App            string `json:"app"`
	BaseVersion    string `json:"base_version,omitempty"`
	ActiveRevision string `json:"active_revision,omitempty"`
	MustNotExist   bool   `json:"must_not_exist"`
}

type File struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256"`
	Text     bool   `json:"text"`
	Editable bool   `json:"editable"`
	Role     string `json:"role,omitempty"` // container-image is streamed, never an editable Git blob
}

type Diagnostic struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
}

type Artifact struct {
	Ref           string                  `json:"ref"`
	Owner         string                  `json:"owner"`
	ParentRef     string                  `json:"parent_ref,omitempty"`
	ForkedFrom    *ForkOrigin             `json:"forked_from,omitempty"`
	Kind          string                  `json:"kind"`
	State         string                  `json:"state"`
	Binding       Binding                 `json:"binding"`
	Manifest      installer.Manifest      `json:"manifest"`
	BuildSpec     *stackmanager.BuildSpec `json:"build_spec,omitempty"`
	Files         []File                  `json:"files"`
	Diagnostics   []Diagnostic            `json:"diagnostics,omitempty"`
	PackageSHA256 string                  `json:"package_sha256,omitempty"`
	Signature     installer.SigResult     `json:"signature"`
	Source        *sourceVersion          `json:"source,omitempty"`
	// A new authored draft must not lose its icon requirement during repairs.
	RequiresAuthoredIcon bool   `json:"requires_authored_icon,omitempty"`
	TreeDir              string `json:"-"`
	DexPath              string `json:"-"`
	sourceStore          *sourcegit.Store
	sourceFiles          map[string]sourceFile
	containerRoot        string
	legacyWorkspace      *Workspace
}

// sourceVersion is private storage metadata, not part of the agent tool API.
// Git tracks executable bits; the complete ordinary permissions are retained
// separately so script-based packages survive an exact checkout.
type sourceVersion struct {
	Commit string            `json:"commit"`
	Modes  map[string]uint32 `json:"modes"`
}

type sourceFile struct {
	hash string
	mode os.FileMode
}

type SourceInput struct {
	Ref, Owner      string
	Binding         Binding
	DexPath, SHA256 string
	Signature       installer.SigResult
}

type Change struct {
	Op             string        `json:"op"`
	Path           string        `json:"path"`
	ExpectedSHA256 string        `json:"expected_sha256,omitempty"`
	Content        *string       `json:"content,omitempty"`
	Search         *string       `json:"search,omitempty"`
	Replacement    *string       `json:"replacement,omitempty"`
	Edits          []Replacement `json:"edits,omitempty"`
}

// Replacement ranges are matched against the immutable base, never each other.
type Replacement struct {
	Search      string  `json:"search"`
	Replacement *string `json:"replacement"`
}

type BuildRequest struct {
	Ref, Owner, BaseRef string
	ForkRef             string
	Binding             Binding
	Manifest            installer.Manifest
	Execution           *PlanExecution
	// ExplicitVersion makes a requested version change meaningful on its own.
	// Automatic version increments alone remain no-ops when content is unchanged.
	ExplicitVersion bool
	Changes         []Change
	// Only PrepareDependencies may admit bounded, generated lockfile text.
	generatedDependencyLocks bool
}

// Fork provenance is separate from same-package edit ancestry. It never grants
// access to the source app's runtime data, installed revision or permissions.
type ForkOrigin struct {
	App     string `json:"app"`
	Version string `json:"version"`
	Ref     string `json:"ref"`
}

type BuildResult struct {
	Artifact Artifact
	NoChange bool
}

type FilePage struct {
	Ref        string `json:"ref"`
	Files      []File `json:"files"`
	Total      int    `json:"total"`
	NextOffset *int   `json:"next_offset,omitempty"`
}

type TextWindow struct {
	Ref        string `json:"ref"`
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Text       string `json:"text"`
	Bytes      int64  `json:"bytes"`
	TotalChars int    `json:"total_chars"`
	Offset     int    `json:"offset"`
	NextOffset *int   `json:"next_offset,omitempty"`
	Truncated  bool   `json:"truncated"`
}

type SearchHit struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	Text          string `json:"text"`
	Offset        int    `json:"offset"`
	ContextOffset int    `json:"context_offset"`
}

type SearchPage struct {
	Ref        string      `json:"ref"`
	Hits       []SearchHit `json:"hits"`
	NextOffset *int        `json:"next_offset,omitempty"`
}

// checkContext is also used inside filesystem loops; no generation deadline is added.
func checkContext(ctx context.Context) error {
	if ctx == nil {
		return context.Canceled
	}
	return ctx.Err()
}
