// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
	"github.com/quardexus/multidex/internal/securematerial"
)

func (a *ManagedAcquirer) AcquireComposite(ctx context.Context, p Provider, base Environment, profile, root string, progress func(string, Progress)) (Environment, error) {
	if a == nil || p.ID != "multidex.php" || profile != composerProfile || base.ProviderID != p.ID || (base.Source != "system" && base.Source != "managed") || base.Status != "ready" || base.Target != a.host.ID() || !filepath.IsAbs(root) {
		return Environment{}, &Failure{Code: "invalid_base_environment", Message: "Composer tooling requires an explicitly selected PHP environment on this host."}
	}
	ctx = context.WithValue(ctx, acquisitionProfileKey{}, profile)
	tools, err := a.resolveProfileTooling(ctx, p)
	if err != nil {
		return Environment{}, err
	}
	return a.acquireComposite(ctx, p, base, profile, root, tools, progress, a.installProfileTooling, probeComposerTooling)
}

type compositeToolInstaller func(context.Context, string, *Environment, []profileTooling, func(string, Progress)) error
type compositeToolProbe func(context.Context, Environment) error

// A complete immutable receipt is renamed with the tool tree. Reuse verifies
// that receipt and every byte before consulting the network or executing code.
func (a *ManagedAcquirer) acquireComposite(ctx context.Context, p Provider, base Environment, profile, root string, tools []profileTooling, progress func(string, Progress), install compositeToolInstaller, probe compositeToolProbe) (result Environment, resultErr error) {
	if progress == nil {
		progress = func(string, Progress) {}
	}
	if err := verifyEnvironment(ctx, base); err != nil {
		return Environment{}, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return Environment{}, err
	}
	if err := acquireRealDirectory(root); err != nil {
		return Environment{}, err
	}
	key := digestJSON([]any{compositeSchema, compositeBaseSnapshot(base), p.ID, p.Version, profile, tools})
	final := filepath.Join(root, "tools-"+key)
	if cached, err := existingComposite(ctx, final, key, base, profile); err == nil {
		return cached, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Environment{}, err
	}
	stage, err := os.MkdirTemp(root, ".staging-")
	if err != nil {
		return Environment{}, err
	}
	defer func() {
		if stage != "" {
			if err := acquireRemoveStage(root, stage); err != nil {
				resultErr = &Failure{Code: "acquisition_outcome_unknown", Message: "Tooling staging cleanup could not be confirmed: " + errors.Join(resultErr, err).Error()}
			}
		}
	}()
	// This discovery anchor is never executed or placed beside system PHP.
	owned := Environment{Executable: filepath.Join(stage, "tooling-anchor")}
	if err := install(ctx, stage, &owned, tools, progress); err != nil {
		return Environment{}, err
	}
	if owned.Tools["composer_phar"].Path == "" {
		return Environment{}, fmt.Errorf("prepared tooling does not contain Composer")
	}
	probeEnv := cloneEnvironment(base)
	if probeEnv.Tools == nil {
		probeEnv.Tools = map[string]ToolExecutable{}
	}
	for name, tool := range owned.Tools {
		probeEnv.Tools[name] = tool
	}
	if err := verifyEnvironment(ctx, probeEnv); err != nil {
		return Environment{}, err
	}
	progress("verifying", Progress{})
	if err := probe(ctx, probeEnv); err != nil {
		return Environment{}, err
	}
	if err := verifyEnvironment(ctx, base); err != nil {
		return Environment{}, err
	}
	receipt := compositeReceipt{Schema: compositeSchema, Key: key, Base: compositeBaseSnapshot(base), ProfileID: profile, Tools: map[string]ToolExecutable{}, InstalledAt: time.Now().UTC()}
	for name, tool := range owned.Tools {
		if !acquireContained(stage, tool.Path) {
			return Environment{}, fmt.Errorf("profile tooling escaped its owned staging directory")
		}
		rel, err := filepath.Rel(stage, tool.Path)
		if err != nil {
			return Environment{}, err
		}
		tool.Path = filepath.ToSlash(rel)
		receipt.Tools[name] = tool
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return Environment{}, err
	}
	if err = securematerial.WriteRecord(filepath.Join(stage, compositeReceiptName), raw, managedReceiptLimit); err != nil {
		return Environment{}, err
	}
	if err := ctx.Err(); err != nil {
		return Environment{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if cached, err := existingComposite(ctx, final, key, base, profile); err == nil {
		return cached, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Environment{}, err
	}
	progress("activating", Progress{})
	if err := ctx.Err(); err != nil {
		return Environment{}, err
	}
	if err := os.Rename(stage, final); err != nil {
		return Environment{}, err
	}
	// The staging name no longer exists. Clear it so cleanup cannot mistake
	// another concurrent preparation's tree for ours.
	stage = ""
	if err := securematerial.SyncDirectory(root); err != nil {
		return Environment{}, &Failure{Code: "acquisition_outcome_unknown", Message: "Tooling was activated but durable storage could not be confirmed: " + err.Error()}
	}
	activated, err := existingComposite(context.WithoutCancel(ctx), final, key, base, profile)
	if err != nil {
		return Environment{}, &Failure{Code: "acquisition_outcome_unknown", Message: "Tooling was activated but its final receipt could not be verified: " + err.Error()}
	}
	return activated, nil
}

func existingComposite(ctx context.Context, root, key string, base Environment, profile string) (Environment, error) {
	if err := acquireRealDirectory(root); err != nil {
		return Environment{}, err
	}
	raw, err := securematerial.ReadRecord(filepath.Join(root, compositeReceiptName), managedReceiptLimit)
	if err != nil {
		return Environment{}, &Failure{Code: "invalid_ownership", Message: "Existing profile tools lack a valid ownership receipt."}
	}
	var receipt compositeReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.Schema != compositeSchema || receipt.Key != key || receipt.ProfileID != profile || digestJSON(receipt.Base) != digestJSON(compositeBaseSnapshot(base)) {
		return Environment{}, &Failure{Code: "invalid_ownership", Message: "Existing profile tools belong to a different base environment or profile."}
	}
	tools, err := compositeReceiptTools(root, receipt.Tools)
	if err != nil {
		return Environment{}, err
	}
	e := compositeEnvironment(base, profile, root, tools, raw, receipt.InstalledAt)
	if err := verifyEnvironment(ctx, e); err != nil {
		return Environment{}, err
	}
	return e, nil
}

func probeComposerTooling(ctx context.Context, e Environment) (resultErr error) {
	args, err := PHPComposerArguments(e)
	if err != nil {
		return err
	}
	tool := e.Tools["composer_phar"]
	if tool.Path == "" {
		return fmt.Errorf("Composer PHAR is missing")
	}
	work, err := os.MkdirTemp("", "mdx-composer-probe-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			resultErr = &Failure{Code: "acquisition_outcome_unknown", Message: "Composer probe cleanup could not be confirmed: " + errors.Join(resultErr, err).Error()}
		}
	}()
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	capabilityArgs, err := PHPComposerCapabilityArguments(e)
	if err != nil {
		return err
	}
	capabilityCmd := exec.Command(e.Executable, capabilityArgs...)
	capabilityCmd.Dir = work
	capabilityOutput := &boundedOutput{limit: 4096}
	capabilityCmd.Stdout, capabilityCmd.Stderr = capabilityOutput, &boundedOutput{limit: probeOutputLimit}
	capabilityCmd.WaitDelay = time.Second
	if err := processguard.Run(probeCtx, capabilityCmd); err != nil {
		return &Failure{Code: "php_extensions_required", Message: "The selected PHP could not verify its OpenSSL/ZipArchive prerequisites: " + err.Error()}
	}
	if err := ValidatePHPComposerCapabilities(capabilityOutput.Bytes()); err != nil {
		return err
	}
	cmd := exec.Command(e.Executable, append(args, tool.Path, "--version", "--no-interaction", "--no-plugins", "--no-scripts")...)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "COMPOSER_HOME="+work, "COMPOSER_CACHE_DIR="+filepath.Join(work, "cache"), "COMPOSER_DISABLE_NETWORK=1", "COMPOSER_NO_INTERACTION=1")
	output := &boundedOutput{limit: probeOutputLimit}
	cmd.Stdout, cmd.Stderr = output, output
	cmd.WaitDelay = time.Second
	if err := processguard.Run(probeCtx, cmd); err != nil {
		return &Failure{Code: "profile_tooling_incompatible", Message: "The selected PHP could not run the verified Composer PHAR: " + err.Error()}
	}
	if !strings.Contains(output.String(), "Composer version ") {
		return &Failure{Code: "profile_tooling_incompatible", Message: "The selected PHP did not report a Composer version."}
	}
	return verifyEnvironment(ctx, e)
}
