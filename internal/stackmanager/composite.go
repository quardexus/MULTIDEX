// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const compositeSchema = "mdx-composite-tooling/1"
const compositeReceiptName = ".multidex-tooling.json"
const composerProfile = "multidex.php/composer-http"

// CompositeAcquirer installs only profile tools next to a separately recorded
// environment. Ordinary managed SDK acquisition retains its containment rule.
type CompositeAcquirer interface {
	AcquireComposite(context.Context, Provider, Environment, string, string, func(string, Progress)) (Environment, error)
}

type compositeReceipt struct {
	Schema      string                    `json:"schema"`
	Key         string                    `json:"key"`
	Base        Environment               `json:"base"`
	ProfileID   string                    `json:"profile_id"`
	Tools       map[string]ToolExecutable `json:"tools"` // relative to this receipt
	InstalledAt time.Time                 `json:"installed_at"`
}

func compositeBaseSnapshot(e Environment) Environment {
	e = cloneEnvironment(e)
	e.InstalledAt = time.Time{}
	e.Status, e.ReasonCode, e.Message = "", "", ""
	e.UsedBy, e.AllowedActions = nil, nil
	if len(e.Tools) == 0 {
		e.Tools = nil
	}
	return e
}

func compositeEnvironment(base Environment, profile, root string, tools map[string]ToolExecutable, raw []byte, installed time.Time) Environment {
	e := cloneEnvironment(base)
	e.Source, e.BaseEnvironmentID = "composite", base.ID
	e.Tools = maps.Clone(base.Tools)
	if e.Tools == nil {
		e.Tools = map[string]ToolExecutable{}
	}
	for name, tool := range tools {
		e.Tools[name] = tool
	}
	sum := sha256.Sum256(raw)
	e.Tooling = &OwnedTooling{ProfileID: profile, Root: root, ReceiptSHA256: hex.EncodeToString(sum[:])}
	e.ID = "env-" + digestJSON([]any{compositeSchema, compositeBaseSnapshot(base), profile, root, tools})[:32]
	e.Status, e.ReasonCode, e.Message = "ready", "", ""
	e.InstalledAt, e.UsedBy, e.AllowedActions = installed, nil, nil
	return e
}

func validateCompositeState(root string, e Environment, environments map[string]Environment) error {
	if e.Source != "composite" {
		if e.BaseEnvironmentID != "" || e.Tooling != nil {
			return fmt.Errorf("ordinary environment has composite ownership")
		}
		return nil
	}
	base, ok := environments[e.BaseEnvironmentID]
	if !ok || base.Source == "composite" || base.ID == e.ID || base.ProviderID != "multidex.php" || e.ProviderID != base.ProviderID || e.Target != base.Target || e.Version != base.Version || e.Executable != base.Executable || e.SHA256 != base.SHA256 || e.Tooling == nil || e.Tooling.ProfileID != composerProfile || !sha256Pattern.MatchString(e.Tooling.ReceiptSHA256) {
		return fmt.Errorf("invalid composite environment base or profile")
	}
	owned := filepath.Join(root, "tooling")
	rel, err := filepath.Rel(owned, e.Tooling.Root)
	if err != nil || !filepath.IsAbs(e.Tooling.Root) || filepath.Dir(e.Tooling.Root) != owned || !strings.HasPrefix(rel, "tools-") || !sha256Pattern.MatchString(strings.TrimPrefix(rel, "tools-")) {
		return fmt.Errorf("composite tooling escapes managed storage")
	}
	return nil
}

func readCompositeReceipt(e Environment) (compositeReceipt, error) {
	var receipt compositeReceipt
	if e.Source != "composite" || e.Tooling == nil {
		return receipt, fmt.Errorf("composite tooling receipt is missing")
	}
	if err := acquireRealDirectory(e.Tooling.Root); err != nil {
		return receipt, err
	}
	if err := acquireRealDirectory(filepath.Dir(e.Tooling.Root)); err != nil {
		return receipt, err
	}
	raw, err := securematerial.ReadRecord(filepath.Join(e.Tooling.Root, compositeReceiptName), managedReceiptLimit)
	if err != nil {
		return receipt, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != e.Tooling.ReceiptSHA256 || json.Unmarshal(raw, &receipt) != nil || receipt.Schema != compositeSchema || receipt.Base.ID != e.BaseEnvironmentID || receipt.Base.Source == "composite" || receipt.ProfileID != e.Tooling.ProfileID || filepath.Base(e.Tooling.Root) != "tools-"+receipt.Key {
		return receipt, &Failure{Code: "invalid_ownership", Message: "Composite tooling ownership receipt differs."}
	}
	tools, err := compositeReceiptTools(e.Tooling.Root, receipt.Tools)
	if err != nil {
		return receipt, err
	}
	expected := compositeEnvironment(receipt.Base, receipt.ProfileID, e.Tooling.Root, tools, raw, receipt.InstalledAt)
	if expected.ID != e.ID || expected.Executable != e.Executable || expected.SHA256 != e.SHA256 || expected.Version != e.Version || expected.ProviderID != e.ProviderID || expected.Target != e.Target || !reflect.DeepEqual(expected.Tools, e.Tools) || !reflect.DeepEqual(expected.NativeSDK, e.NativeSDK) {
		return receipt, &Failure{Code: "invalid_ownership", Message: "Composite environment differs from its immutable tooling receipt."}
	}
	return receipt, nil
}

func compositeReceiptTools(root string, saved map[string]ToolExecutable) (map[string]ToolExecutable, error) {
	tools := map[string]ToolExecutable{}
	for name, tool := range saved {
		if filepath.IsAbs(tool.Path) || tool.Path == "" || !sha256Pattern.MatchString(tool.SHA256) {
			return nil, fmt.Errorf("invalid composite tool path or digest")
		}
		tool.Path = filepath.Join(root, filepath.FromSlash(tool.Path))
		if !acquireContained(root, tool.Path) {
			return nil, fmt.Errorf("composite tool escaped its root")
		}
		tools[name] = tool
	}
	if err := validateStoredTools(tools); err != nil {
		return nil, err
	}
	if len(tools) == 0 || tools["composer_phar"].Path == "" {
		return nil, fmt.Errorf("composite Composer evidence is missing")
	}
	return tools, nil
}

func (m *Manager) prepareComposite(ctx context.Context, rec operationRecord, p Provider) (result *Environment, committed bool, runErr error) {
	r := rec.Request
	acquirer, ok := m.options.Acquirer.(CompositeAcquirer)
	if !ok || r.ProfileID != composerProfile || p.ID != "multidex.php" {
		return nil, false, &Failure{Code: "profile_preparation_unavailable", Message: "This profile cannot prepare tools for an existing environment."}
	}
	leaseID := "tooling-" + rec.View.ID
	base, err := m.Pin(rec.Owner, leaseID, r.EnvironmentID)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if err := m.Release(rec.Owner, leaseID); err != nil {
			runErr = &Failure{Code: "outcome_unknown", Message: "The base-environment preparation lease could not be released: " + err.Error()}
		}
	}()
	if base.Source == "composite" || base.ProviderID != p.ID || base.Target != m.options.Host.ID() || (r.Version != "" && r.Version != base.Version) {
		return nil, false, &Failure{Code: "invalid_base_environment", Message: "Select an exact ready PHP environment before preparing Composer."}
	}
	if err := verifyEnvironment(ctx, base); err != nil {
		return nil, false, err
	}
	e, err := acquirer.AcquireComposite(ctx, p, base, r.ProfileID, filepath.Join(m.root, "tooling"), func(phase string, progress Progress) { _ = m.progress(rec.View.ID, phase, &progress) })
	if err != nil {
		return nil, false, err
	}
	if e.Source != "composite" || e.Status != "ready" {
		return nil, false, &Failure{Code: "invalid_environment", Message: "Tooling preparation did not return a ready composite environment."}
	}
	// A verified acquisition has already committed its immutable tool root.
	// Complete registration instead of reporting cancellation with live files.
	commitCtx := context.WithoutCancel(ctx)
	unknown := func(err error) (*Environment, bool, error) {
		return &e, true, &Failure{Code: "acquisition_outcome_unknown", Message: "Tooling exists but environment registration could not be confirmed: " + err.Error()}
	}
	if err := verifyEnvironment(commitCtx, base); err != nil {
		return unknown(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneState(m.state)
	current, exists := next.Environments[base.ID]
	if !exists || current.Status != "ready" || !reflect.DeepEqual(compositeBaseSnapshot(current), compositeBaseSnapshot(base)) {
		return unknown(&Failure{Code: "environment_changed", Message: "The selected base environment changed during tooling preparation."})
	}
	if err = validateCompositeState(m.root, e, next.Environments); err != nil {
		return unknown(err)
	}
	if err = verifyEnvironment(commitCtx, e); err != nil {
		return unknown(err)
	}
	if prior, ok := next.Environments[e.ID]; ok {
		e.InstalledAt = prior.InstalledAt
	}
	next.Environments[e.ID] = e
	// Preparation does not silently change an existing project/runtime default.
	err = m.commitPreparedLocked(rec, next)
	if err != nil {
		return unknown(err)
	}
	return &e, true, nil
}

func compositeDependents(environments map[string]Environment, id string) []string {
	var result []string
	for _, e := range environments {
		if e.Source == "composite" && e.BaseEnvironmentID == id {
			result = append(result, "environment:"+e.ID)
		}
	}
	return result
}

func refreshCompositeStatus(environments map[string]Environment) {
	for id, e := range environments {
		if e.Source != "composite" {
			continue
		}
		base, exists := environments[e.BaseEnvironmentID]
		if !exists || base.Status != "ready" || base.Executable != e.Executable || base.SHA256 != e.SHA256 {
			e.Status, e.ReasonCode, e.Message = "unavailable", "base_environment_unavailable", "The exact PHP environment used by this tooling is unavailable; select a new base explicitly."
		} else if e.ReasonCode == "base_environment_unavailable" {
			e.Status, e.ReasonCode, e.Message = "ready", "", ""
		}
		environments[id] = e
	}
}

// Runtime resolution excludes build-only tools. An installed PHP application
// retains the original runtime even after an unused Composer layer is removed.
func (m *Manager) ResolveRuntime(ctx context.Context, provider, version string) (Environment, error) {
	m.mu.Lock()
	if _, err := m.providerLocked(provider); err != nil {
		m.mu.Unlock()
		return Environment{}, err
	}
	preferred := m.state.Preferences.Defaults[provider]
	if e, ok := m.state.Environments[preferred]; ok && e.Source == "composite" {
		preferred = e.BaseEnvironmentID
	}
	candidates := []Environment{}
	for _, e := range m.state.Environments {
		if e.Source != "composite" && e.ProviderID == provider && runtimeEnvironmentEligible(e) && e.Target == m.options.Host.ID() && (version == "" || e.Version == version) {
			candidates = append(candidates, cloneEnvironment(e))
		}
	}
	m.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		if (candidates[i].ID == preferred) != (candidates[j].ID == preferred) {
			return candidates[i].ID == preferred
		}
		return candidates[i].ID < candidates[j].ID
	})
	var last error
	for _, e := range candidates {
		e = projectRuntimeEnvironment(e)
		if err := verifyEnvironment(ctx, e); err == nil {
			e.Status, e.ReasonCode, e.Message = "ready", "", ""
			return e, nil
		} else {
			last = err
		}
		if ctx.Err() != nil {
			return Environment{}, ctx.Err()
		}
	}
	if last != nil {
		return Environment{}, last
	}
	return Environment{}, &Failure{Code: "runtime_missing", Message: "No recorded runtime matches the requested provider and exact version."}
}

func (m *Manager) ResolveRuntimeByID(ctx context.Context, id string) (Environment, error) {
	m.mu.Lock()
	e, ok := m.state.Environments[id]
	if ok && e.Source == "composite" {
		e, ok = m.state.Environments[e.BaseEnvironmentID]
	}
	e = cloneEnvironment(e)
	m.mu.Unlock()
	if !ok || !runtimeEnvironmentEligible(e) || e.Target != m.options.Host.ID() {
		return Environment{}, &Failure{Code: "environment_unavailable", Message: "The selected runtime is not available on this host."}
	}
	e = projectRuntimeEnvironment(e)
	if err := verifyEnvironment(ctx, e); err != nil {
		return Environment{}, err
	}
	e.Status, e.ReasonCode, e.Message = "ready", "", ""
	return e, nil
}

// A discovery can retire a full PHP build identity solely because Composer
// changed. An installed application still validates its exact PHP executable
// and extensions; this exception never admits an unchecked runtime or a build.
func runtimeEnvironmentEligible(e Environment) bool {
	return e.Status == "ready" || (e.ProviderID == "multidex.php" && e.Source != "composite" && e.Status == "unavailable" && e.ReasonCode == "executable_unavailable")
}

func projectRuntimeEnvironment(e Environment) Environment {
	e = cloneEnvironment(e)
	if e.ProviderID == "multidex.php" {
		for name := range e.Tools {
			if name == "composer_phar" || strings.HasPrefix(name, "tooling/composer/") {
				delete(e.Tools, name)
			}
		}
	}
	return e
}

func compositeOwnedRoot(root string, e Environment, environments map[string]Environment) (string, error) {
	if err := validateCompositeState(root, e, environments); err != nil {
		return "", err
	}
	if _, err := readCompositeReceipt(e); err != nil {
		return "", err
	}
	return e.Tooling.Root, nil
}
