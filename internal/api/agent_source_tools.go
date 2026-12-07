// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/installer"
)

// The mode catalogue owns admission. Source and build references share one
// appbuild Workspace; each artifact keeps the originating conversation owner.
func agentArtifactID(scope agent.CallScope) string {
	digest := sha256.Sum256([]byte(scope.SessionID + "\x00" + scope.TurnID + "\x00" + scope.StepID))
	return "artifact-" + hex.EncodeToString(digest[:])
}

func agentWebManifest(m installer.Manifest) error {
	if m.Runtime.Mode != "" && m.Runtime.Mode != "web" || m.Command != "" || len(m.Executable) != 0 || m.Console != nil || !m.Frontend || m.Index == "" {
		return errors.New("this operation supports frontend static web packages only")
	}
	return nil
}

func (s *Server) agentSourcesOpen(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if s == nil || s.cfg == nil || s.securityDir == "" || !agentSourceHostReady(workspace, scope, commit) {
		return agentToolFailure("host_unavailable", "source storage and a complete durable scope are required")
	}
	app, _ := args["app"].(string)
	if len(app) > 128 || !moduleNameRe.MatchString(app) {
		return agentToolFailure("invalid_args", "app must be an exact local application name")
	}
	version, versionOK := args["version"].(string)
	if _, supplied := args["version"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "opening archived sources requires tools/8")
		}
		if !versionOK || len(version) > 128 || !moduleVersionRe.MatchString(version) {
			return agentToolFailure("invalid_args", "version must be an exact archived application version from sources.versions")
		}
	}
	channel, channelOK := args["channel"].(string)
	if _, supplied := args["channel"]; supplied {
		if scope.Mode != "tools/8" {
			return agentToolFailure("unsupported_mode", "opening an exact archive channel requires tools/8")
		}
		if !channelOK || channel == "" || !validArchivedChannel(channel) || version == "" {
			return agentToolFailure("invalid_args", "channel must be stable, beta or nightly and requires an exact version from sources.versions")
		}
	}
	if target, targetErr := s.conversationEditTarget(scope.SessionID); targetErr != nil {
		return agentToolFailure("host_unavailable", targetErr.Error())
	} else if target != nil && target.App != app {
		return agentToolFailure("scope_conflict", "this conversation is pinned to a different application")
	}
	if err := ctx.Err(); err != nil {
		return agentSourceError("cancelled", err)
	}
	var snapshot installer.InstalledPackageSnapshot
	var binding appbuild.Binding
	var err error
	if version == "" {
		snapshot, binding, err = s.captureAgentSource(ctx, app, scope.Mode)
	} else if s.store == nil {
		return agentToolFailure("host_unavailable", "application archive storage is required")
	} else {
		snapshot, binding, _, err = s.captureArchivedAgentSource(ctx, app, version, channel)
	}
	if err != nil {
		return agentSourceError("source_unavailable", err)
	}
	defer os.Remove(snapshot.Path) // only this operation's verified temporary archive
	ref := agentArtifactID(scope)
	preparedVersion := binding.BaseVersion
	if preparedVersion == "" {
		preparedVersion = version
	}
	prepared := map[string]interface{}{
		"app": app, "source_ref": ref, "version": preparedVersion,
		"active_revision": binding.ActiveRevision, "package_sha256": snapshot.SHA256,
		"publisher": snapshot.Signature.Fingerprint, "author_key": snapshot.Signature.AuthorKey,
	}
	if channel != "" {
		prepared["channel"] = channel
	}
	encoded, err := json.Marshal(prepared)
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	if err = ctx.Err(); err != nil {
		return agentSourceError("cancelled", err)
	}
	if err = commit(agent.ToolIntent{CallID: ref, App: app, Capability: "sources.open", Args: encoded, Contract: contract}); err != nil {
		return agentSourceError("journal_failed", err)
	}
	if err = ctx.Err(); err != nil {
		receipt := agentSourceError("cancelled", err)
		receipt.CallID = ref
		return receipt
	}
	artifact, err := workspace.Import(ctx, appbuild.SourceInput{Ref: ref, Owner: scope.SessionID, Binding: binding, DexPath: snapshot.Path, SHA256: snapshot.SHA256, Signature: snapshot.Signature})
	if err != nil {
		receipt := agentSourceError("source_import_failed", err)
		receipt.CallID, receipt.MayHaveExecuted = ref, true
		return receipt
	}
	receipt := agentSourceOpenedResult(artifact)
	receipt.CallID = ref
	if !receipt.OK {
		receipt.MayHaveExecuted = true
	}
	return receipt
}

func (s *Server) conversationEditTarget(sessionID string) (*agent.EditTarget, error) {
	if s == nil || sessionID == "" {
		return nil, errors.New("conversation target storage is unavailable")
	}
	// Direct adapter tests and narrowly embedded hosts may not attach the
	// conversation service. They have no target scope to enforce.
	if s.conversations == nil {
		return nil, nil
	}
	snapshot, err := s.conversations.Get(sessionID, 0, 1)
	if err != nil {
		// Tool adapters are also used directly by package tests and embedded
		// callers without a published conversation. A live agent dispatch can
		// only carry an existing session ID, so absence means there is no
		// durable target scope to enforce here.
		var failure *agent.Error
		if errors.As(err, &failure) && failure.Code == "not_found" {
			return nil, nil
		}
		return nil, err
	}
	return snapshot.EditTarget, nil
}

// Capture one complete signed payload while the existing alias coordinator
// prevents installs from changing its lineage. Never hold this lock for a model.
func (s *Server) captureAgentSource(ctx context.Context, app, mode string) (snapshot installer.InstalledPackageSnapshot, binding appbuild.Binding, err error) {
	if err = RequireStorageDir(s.multistorAppsDir()); err != nil {
		return
	}
	_, release, err := s.moduleOps.acquire(ctx, app)
	if err != nil {
		return snapshot, binding, err
	}
	defer release()
	defer func() {
		if err != nil && snapshot.Path != "" {
			_ = os.Remove(snapshot.Path)
		}
	}()
	manifest, err := s.readInstalledManifest(app)
	if err != nil {
		return snapshot, binding, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	if manifest.Name != app {
		return snapshot, binding, errors.New("installed manifest does not match the requested app")
	}
	if mode == "tools/8" {
		err = appbuild.ValidateManifest(*manifest)
	} else {
		err = agentWebManifest(*manifest)
	}
	if err != nil {
		return
	}
	lineage, valid, err := s.validatedModuleActivationReceipt(app)
	if err != nil {
		return snapshot, binding, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	if !valid || lineage.Alias != app || lineage.Version != manifest.Version || lineage.AuthorKey == "" || lineage.Publisher == "" {
		return snapshot, binding, errors.New("installed app has no matching protected publisher/version receipt")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(lineage.Revision)
	if err != nil || len(decoded) != sha256.Size {
		return snapshot, binding, errors.New("protected signature revision is invalid")
	}
	var signatureDigest [sha256.Size]byte
	copy(signatureDigest[:], decoded)
	installDir := filepath.Join(s.installedAppsDir(), app)
	before, err := TreeRevision(installDir)
	if err != nil {
		return snapshot, binding, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	snapshot, err = installer.SnapshotVerifiedInstalledPackage(installDir, filepath.Join(s.securityDir, "package-snapshots"), signatureDigest, lineage.AuthorKey, lineage.Publisher)
	if err != nil {
		return snapshot, binding, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	after, err := TreeRevision(installDir)
	if err != nil {
		return snapshot, binding, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	if before != after {
		return snapshot, binding, errors.New("installed app changed while its source was captured")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	binding = appbuild.Binding{App: app, BaseVersion: manifest.Version, ActiveRevision: before}
	return
}

func agentSourceOpenedResult(a appbuild.Artifact) agent.ToolReceipt {
	files := a.Files[:min(20, len(a.Files))]
	manifest := map[string]interface{}{"display_name": agentIndexTitle(a.Manifest.DisplayName), "description": agentIndexTitle(a.Manifest.Description), "index": a.Manifest.Index, "icon": a.Manifest.Icon, "type": a.Manifest.Type,
		"runtime": a.Manifest.Runtime, "frontend": a.Manifest.Frontend, "platforms": a.Manifest.Platforms}
	if len(a.Manifest.Executable) != 0 {
		manifest["executable"] = a.Manifest.Executable
	}
	if a.Manifest.Command != "" {
		manifest["command"] = a.Manifest.Command
	}
	if a.Manifest.Console != nil {
		manifest["console"] = a.Manifest.Console
	}
	value := map[string]interface{}{
		"source_ref": a.Ref, "app": a.Binding.App, "version": a.Manifest.Version,
		"package_sha256": a.PackageSHA256, "active_revision": a.Binding.ActiveRevision,
		"manifest":            manifest,
		"source_availability": appbuild.InspectSources(a),
		"total":               len(a.Files),
	}
	manifest["format_version"] = a.Manifest.FormatVersion
	if a.Manifest.Package != nil {
		manifest["package_contract_path"] = "manifest.json"
		if a.Manifest.Compatibility != nil && len(a.Manifest.Compatibility.Targets) > 0 {
			manifest["targets"] = a.Manifest.Compatibility.Targets
		}
		if len(a.Manifest.Package.Components) > 0 {
			comp := a.Manifest.Package.Components[0]
			manifest["provider_id"] = comp.Provider.ID
			manifest["profile_id"] = comp.Provider.ID + "/" + comp.Profile
		}
	}
	if a.Binding.MustNotExist {
		value["installed"] = false
	}
	for {
		value["files"] = files
		if len(files) < len(a.Files) {
			value["next_offset"] = len(files)
		}
		receipt := agentToolResult(value)
		if receipt.OK && len(receipt.Result) <= 6<<10 {
			return receipt
		}
		if len(files) == 0 {
			return agentToolFailure("source_result_too_large", "source metadata exceeds the bounded result size")
		}
		files = files[:len(files)-1]
	}
}

func agentSourceHostReady(workspace *appbuild.Workspace, scope agent.CallScope, commit func(agent.ToolIntent) error) bool {
	return workspace != nil && commit != nil && scope.SessionID != "" && len(scope.SessionID) <= 256 && scope.TurnID != "" && scope.StepID != ""
}

func agentSourceError(code string, err error) agent.ToolReceipt {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = "cancelled"
	} else if errors.Is(err, ErrStorageUnavailable) {
		code = "storage_unavailable"
	}
	return agentToolFailure(code, err.Error())
}

// Query inputs are normally schema-normalized by the host. Validate critical
// fields here too, so direct trusted callers cannot bypass owner/range checks.
func (s *Server) agentSourcesQuery(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, name string, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if !agentSourceHostReady(workspace, scope, commit) {
		return agentToolFailure("host_unavailable", "source storage and a complete durable scope are required")
	}
	defaults := map[string][2]int{"sources.list": {20, 50}, "sources.read": {2048, 4096}, "sources.search": {10, 20}}
	limits, found := defaults[name]
	if !found {
		return agentToolFailure("unknown_tool", "this reader only handles sources.list, sources.read and sources.search")
	}
	ref, _ := args["ref"].(string)
	path, pathOK := args["path"].(string)
	query, queryOK := args["query"].(string)
	if ref == "" || len(ref) > 128 || ref != strings.TrimSpace(ref) || name == "sources.read" && (!pathOK || path == "") || name == "sources.search" && (!queryOK || query == "") {
		return agentToolFailure("invalid_args", "use an issued ref and the required exact path or search text")
	}
	if _, present := args["path"]; present && (!pathOK || path == "") {
		return agentToolFailure("invalid_args", "path must be a nonempty exact package-relative string")
	}
	for _, key := range []string{"offset", "limit"} {
		if value, present := args[key]; present && value == nil {
			return agentToolFailure("invalid_args", "offset and limit cannot be null")
		}
	}
	offset, err := agentSourceInteger(args["offset"], 0, 0, int(^uint(0)>>1))
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	limit, err := agentSourceInteger(args["limit"], limits[0], 1, limits[1])
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	if _, err = workspace.Load(ctx, scope.SessionID, ref); err != nil {
		return agentSourceError("unknown_ref", err)
	}
	normalized := map[string]interface{}{"ref": ref, "offset": offset, "limit": limit}
	if path != "" {
		normalized["path"] = path
	}
	if name == "sources.search" {
		normalized["query"] = query
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	if err = ctx.Err(); err != nil {
		return agentSourceError("cancelled", err)
	}
	id := agentArtifactID(scope)
	if err = commit(agent.ToolIntent{CallID: id, Capability: name, Args: encoded, Contract: contract}); err != nil {
		return agentSourceError("journal_failed", err)
	}
	var result interface{}
	switch name {
	case "sources.list":
		result, err = workspace.List(ctx, scope.SessionID, ref, offset, limit)
	case "sources.read":
		result, err = workspace.Read(ctx, scope.SessionID, ref, path, offset, limit)
	case "sources.search":
		result, err = workspace.Search(ctx, scope.SessionID, ref, path, query, offset, limit)
	}
	var receipt agent.ToolReceipt
	if err != nil {
		receipt = agentSourceError("source_read_failed", err)
	} else {
		receipt = agentToolResult(result)
	}
	receipt.CallID = id
	return receipt
}

func agentSourceInteger(value interface{}, fallback, minimum, maximum int) (int, error) {
	if value == nil {
		return fallback, nil
	}
	var parsed int64
	switch n := value.(type) {
	case json.Number:
		exact, valid := new(big.Rat).SetString(n.String())
		if !json.Valid([]byte(n.String())) || !valid || !exact.IsInt() || !exact.Num().IsInt64() {
			return 0, errors.New("source offset/limit must be exact bounded integers")
		}
		parsed = exact.Num().Int64()
	case int:
		parsed = int64(n)
	case float64:
		exact := new(big.Rat).SetFloat64(n)
		if exact == nil || !exact.IsInt() || !exact.Num().IsInt64() {
			return 0, errors.New("source offset/limit must be exact bounded integers")
		}
		parsed = exact.Num().Int64()
	default:
		return 0, errors.New("source offset/limit must be integers")
	}
	if parsed < int64(minimum) || parsed > int64(maximum) {
		return 0, errors.New("source offset/limit is out of range")
	}
	return int(parsed), nil
}
