// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package floweditor embeds the visual flow editor so a running Multidex can
// serve it same-origin at /flow-editor/. The editor also works as a plain
// local file; embedding removes the CORS question for the common case.
package floweditor

import _ "embed"

//go:embed index.html
var IndexHTML []byte

//go:embed flow.default.json
var DefaultFlow []byte

// NodeContracts is the shared, non-executable canvas contract used by both
// the editor's detached import validator and the durable draft store.
//
//go:embed node-contracts.json
var NodeContracts []byte
