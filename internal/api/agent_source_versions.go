// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
)

// Version discovery reads the existing local archive. It neither activates a
// release nor captures file bodies; sources.open verifies the selected package.
func (s *Server) agentSourceVersions(ctx context.Context, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if scope.Mode != "tools/8" {
		return agentToolFailure("unsupported_mode", "source version discovery requires tools/8")
	}
	if s == nil || s.store == nil || s.cfg == nil || commit == nil || scope.SessionID == "" || len(scope.SessionID) > 256 || scope.TurnID == "" || scope.StepID == "" {
		return agentToolFailure("host_unavailable", "application archive storage and a complete durable scope are required")
	}
	app, _ := args["app"].(string)
	if len(app) > 128 || !moduleNameRe.MatchString(app) {
		return agentToolFailure("invalid_args", "app must be an exact local application name")
	}
	for _, key := range []string{"offset", "limit"} {
		if value, supplied := args[key]; supplied && value == nil {
			return agentToolFailure("invalid_args", "offset and limit cannot be null")
		}
	}
	offset, err := agentSourceInteger(args["offset"], 0, 0, int(^uint(0)>>1))
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	limit, err := agentSourceInteger(args["limit"], 20, 1, 50)
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	if target, targetErr := s.conversationEditTarget(scope.SessionID); targetErr != nil {
		return agentSourceError("host_unavailable", targetErr)
	} else if target != nil && target.App != app {
		return agentToolFailure("scope_conflict", "this conversation is pinned to a different application")
	}
	if err = ctx.Err(); err != nil {
		return agentSourceError("cancelled", err)
	}
	encoded, err := json.Marshal(map[string]interface{}{"app": app, "offset": offset, "limit": limit})
	if err != nil {
		return agentSourceError("invalid_args", err)
	}
	id := agentArtifactID(scope)
	if err = commit(agent.ToolIntent{CallID: id, App: app, Capability: "sources.versions", Args: encoded, Contract: contract}); err != nil {
		return agentSourceError("journal_failed", err)
	}
	receipt := s.agentSourceVersionPage(ctx, app, offset, limit)
	receipt.CallID = id
	return receipt
}

func (s *Server) agentSourceVersionPage(ctx context.Context, app string, offset, limit int) agent.ToolReceipt {
	if err := RequireStorageDir(s.multistorAppsDir()); err != nil {
		return agentSourceError("archive_unavailable", err)
	}
	// Keep active metadata and the archive index coherent with installs/deletes,
	// then release the alias before returning any observation to the model.
	_, release, err := s.moduleOps.acquire(ctx, app)
	if err != nil {
		return agentSourceError("archive_unavailable", err)
	}
	defer release()
	installed := true
	manifest, err := s.readInstalledManifest(app)
	if err != nil {
		if !os.IsNotExist(err) {
			return agentSourceError("source_unavailable", ClassifyStorageError(s.multistorAppsDir(), err))
		}
		installed = false
	} else if manifest.Name != app {
		return agentToolFailure("source_unavailable", "installed manifest does not match the requested app")
	}
	releases, err := s.store.ListReleases(app, false, "")
	if err != nil {
		return agentSourceError("archive_unavailable", ClassifyStorageError(s.multistorAppsDir(), err))
	}
	if !installed && len(releases) == 0 {
		return agentSourceError("source_unavailable", os.ErrNotExist)
	}
	// Every (version, channel) pair is selectable by sources.open. Different
	// channels can contain different bytes under the same version number.
	active := ""
	activeDigest := ""
	if installed {
		if config, configErr := s.dexus.GetModuleConfig(app); configErr == nil {
			active = config.Version
		}
		activeDigest = s.activeModulePackageDigest(app, active)
	}
	if err = ctx.Err(); err != nil {
		return agentSourceError("cancelled", err)
	}
	latest := ""
	if len(releases) != 0 {
		latest = releases[0].Version
	}
	start := min(offset, len(releases))
	end := start + min(limit, len(releases)-start)
	items := make([]map[string]interface{}, 0, end-start)
	for index, item := range releases[start:end] {
		items = append(items, map[string]interface{}{
			"version": item.Version, "based_on": item.BasedOn,
			"channel": item.Channel, "published_at": item.PublishedAt,
			"built_at": item.BuiltAt, "installed_at": s.moduleDates.installedAt(app, item.Sha256),
			"active": item.Version == active && activeDigest != "" && strings.EqualFold(item.Sha256, activeDigest), "latest": start+index == 0,
		})
	}
	result := map[string]interface{}{"app": app, "active_version": active, "latest_version": latest, "total": len(releases)}
	for {
		result["versions"] = items
		if next := start + len(items); next < len(releases) {
			result["next_offset"] = next
		}
		receipt := agentToolResult(result)
		if receipt.OK && len(receipt.Result) <= 6<<10 {
			return receipt
		}
		if len(items) <= 1 {
			return agentToolFailure("source_result_too_large", "version metadata exceeds the bounded result size")
		}
		items = items[:len(items)-1]
	}
}
