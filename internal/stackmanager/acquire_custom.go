// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
	"github.com/quardexus/multidex/internal/strictjson"
)

const acquisitionAdapterProtocol = "mdx-stack-adapter/1"

type acquisitionAdapterOutput struct {
	bytes.Buffer
	limit int
}

func (w *acquisitionAdapterOutput) Write(data []byte) (int, error) {
	if w.Len()+len(data) > w.limit {
		return 0, errors.New("provider adapter output exceeded its bound")
	}
	return w.Buffer.Write(data)
}
func runAcquisitionAdapter(ctx context.Context, executable string, args []string, input []byte, directory string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	command := exec.Command(executable, args...)
	command.Dir = directory
	command.Stdin = bytes.NewReader(input)
	output := &acquisitionAdapterOutput{limit: 1 << 20}
	stderr := &acquisitionAdapterOutput{limit: 64 << 10}
	command.Stdout = output
	command.Stderr = stderr
	if err := processguard.Run(ctx, command); err != nil {
		return nil, &Failure{Code: "adapter_failed", Message: "The provider preparation adapter failed or exceeded its execution/output bound."}
	}
	return append([]byte(nil), output.Bytes()...), nil
}

func (a *ManagedAcquirer) resolveCustom(ctx context.Context, p Provider, version string) (acquisitionArtifact, error) {
	if p.Adapter == nil || a.options.RunAdapter == nil {
		return acquisitionArtifact{}, &Failure{Code: "adapter_unavailable", Message: "Provider preparation adapter is unavailable."}
	}
	if !filepath.IsAbs(p.Adapter.Executable) {
		return acquisitionArtifact{}, &Failure{Code: "invalid_adapter", Message: "Provider adapter executable must have an absolute path."}
	}
	before, err := fileHash(ctx, p.Adapter.Executable)
	if err != nil || before != p.Adapter.SHA256 {
		return acquisitionArtifact{}, &Failure{Code: "adapter_integrity", Message: "The registered provider adapter changed before preparation."}
	}
	bootstrap := []Environment{}
	if len(p.Bootstrap) > 0 {
		if a.options.Bootstrap == nil {
			return acquisitionArtifact{}, &Failure{Code: "bootstrap_required", Message: "Prepare this provider's declared bootstrap environments first."}
		}
		bootstrap, err = a.options.Bootstrap(ctx, p)
		if err != nil {
			return acquisitionArtifact{}, err
		}
		for _, id := range p.Bootstrap {
			found := false
			for _, e := range bootstrap {
				if e.ProviderID == id && e.Status == "ready" && e.Target == a.host.ID() {
					found = true
				}
			}
			if !found {
				return acquisitionArtifact{}, &Failure{Code: "bootstrap_required", Message: "A declared bootstrap environment is not ready: " + id}
			}
		}
	}
	input, _ := json.Marshal(map[string]any{"protocol": acquisitionAdapterProtocol, "action": "prepare", "provider_id": p.ID, "version": version, "target": a.host.ID(), "bootstrap": bootstrap})
	raw, err := a.options.RunAdapter(ctx, p.Adapter.Executable, append([]string(nil), p.Adapter.Arguments...), input, filepath.Dir(p.Adapter.Executable))
	if err != nil {
		return acquisitionArtifact{}, err
	}
	after, err := fileHash(ctx, p.Adapter.Executable)
	if err != nil || after != before {
		return acquisitionArtifact{}, &Failure{Code: "adapter_integrity", Message: "The provider adapter changed during preparation; no returned archive was installed."}
	}
	if len(raw) > 1<<20 {
		return acquisitionArtifact{}, &Failure{Code: "invalid_adapter_result", Message: "Provider adapter output exceeded its bound."}
	}
	var result struct {
		Protocol   string `json:"protocol"`
		Version    string `json:"version"`
		Executable string `json:"executable"`
		Archive    struct {
			URL       string `json:"url"`
			Algorithm string `json:"hash_algorithm"`
			Hash      string `json:"hash"`
			Format    string `json:"format"`
		} `json:"archive"`
	}
	if err := strictjson.Decode(raw, &result); err != nil || result.Protocol != acquisitionAdapterProtocol || result.Executable == "" {
		return acquisitionArtifact{}, &Failure{Code: "invalid_adapter_result", Message: "The provider must return exactly one complete mdx-stack-adapter/1 archive descriptor."}
	}
	if err := validateAcquireVersion(result.Version); err != nil || result.Version == "" || version != "" && !acquireVersionMatches(version, result.Version) {
		return acquisitionArtifact{}, &Failure{Code: "version_mismatch", Message: "The provider did not resolve the exact requested version."}
	}
	if _, err := portableArchivePath(result.Executable); err != nil {
		return acquisitionArtifact{}, &Failure{Code: "invalid_adapter_result", Message: "Provider executable must be a portable archive-relative file."}
	}
	artifact := acquisitionArtifact{Version: result.Version, URL: result.Archive.URL, Algorithm: result.Archive.Algorithm, Hash: result.Archive.Hash, Format: result.Archive.Format, Executable: result.Executable, Vendor: p.ID, Custom: true}
	return acquireMetadataIdentity(artifact, "", raw), nil
}
