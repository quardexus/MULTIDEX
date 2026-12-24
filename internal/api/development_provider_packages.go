// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

func (s *Server) handleProviderPackageUpload(w http.ResponseWriter, r *http.Request) {
	steadyUpload(w, r)
	r.Body = http.MaxBytesReader(w, r.Body, stackmanager.MaxProviderPackageBytes+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		jsonErr(w, "Invalid provider package upload", http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("package")
	if err != nil || !qdex.IsPackage(header.Filename) {
		jsonErr(w, "Select a provider QBOX package", http.StatusBadRequest)
		return
	}
	defer file.Close()
	tmp, err := os.CreateTemp("", "multidex-provider-*.qbox")
	if err != nil {
		stackError(w, err)
		return
	}
	defer os.Remove(tmp.Name())
	_, copyErr := io.Copy(tmp, file)
	closeErr := tmp.Close()
	if err = errors.Join(copyErr, closeErr); err != nil {
		stackError(w, err)
		return
	}
	s.respondProviderPackageImport(w, r, tmp.Name())
}

func (s *Server) agentInstallProviderPackage(ctx context.Context, scope agent.CallScope, callID, path, expected string, manifest *installer.Manifest) agent.ToolReceipt {
	m, err := s.developmentStackManager()
	if err != nil {
		return agentToolFailure("host_unavailable", err.Error())
	}
	hash := sha256.Sum256([]byte(callID))
	requestID := "provider-build-" + hex.EncodeToString(hash[:])
	origin := "main_agent"
	if len(scope.SessionID) > 4 && scope.SessionID[:4] == "mcp/" {
		origin = "external_agent"
	}
	op, err := startProviderPackageImport(ctx, m, scope.SessionID, requestID, path, expected, origin)
	if err != nil {
		receipt := agentToolFailure("provider_install_failed", err.Error())
		receipt.CallID = callID
		return receipt
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for op.State == "queued" || op.State == "running" || op.State == "cancelling" {
		select {
		case <-ctx.Done():
			observed, cancelErr := m.Cancel(scope.SessionID, op.ID)
			receipt := agentToolFailure("provider_install_interrupted", "Read stacks.status for this original provider operation before retrying.")
			receipt.CallID = callID
			receipt.MayHaveExecuted = cancelErr != nil || observed.State != "cancelled"
			receipt.Result, _ = json.Marshal(map[string]any{"operation_id": op.ID, "provider_installed": false})
			return receipt
		case <-ticker.C:
		}
		op, err = m.Operation(scope.SessionID, op.ID)
		if err != nil {
			receipt := agentToolFailure("provider_install_unknown", err.Error())
			receipt.CallID = callID
			receipt.MayHaveExecuted = true
			return receipt
		}
	}
	if op.State != "completed" {
		code, message := "provider_install_failed", "Provider installation did not complete."
		if op.Error != nil {
			code, message = op.Error.Code, op.Error.Message
		}
		receipt := agentToolFailure(code, message)
		receipt.CallID = callID
		receipt.MayHaveExecuted = op.SideEffect == "unknown"
		receipt.Result, _ = json.Marshal(map[string]any{"operation_id": op.ID, "provider_installed": false})
		return receipt
	}
	var descriptor stackmanager.ProviderPackageDescriptor
	_ = json.Unmarshal(manifest.Package.Extensions[stackmanager.ProviderPackageExtension], &descriptor)
	return agentBuildReceipt(callID, map[string]any{"provider_installed": true, "module_installed": false, "provider_id": descriptor.Provider.ID, "version": descriptor.Provider.Version, "operation_id": op.ID, "type": "tool", "verified": false})
}

func (s *Server) respondProviderPackageImport(w http.ResponseWriter, r *http.Request, path string) {
	// Existing trust UI grants the same publisher capability as ordinary QBOX
	// installation. Registration is not a bypass for executable provider code.
	_, err := s.enforcePackagePolicy(path)
	if err != nil {
		var trust *authorTrustRequiredError
		if errors.As(err, &trust) {
			sig := trust.Signature
			jsonStatus(w, 428, map[string]any{"error": "This provider publisher is not trusted on this device", "code": "author_trust_required", "author": authorTrustDetailsWithToken(sig, trust.Account, trust.Attestation), "actions": []string{"cancel", "trust_and_install"}})
			return
		}
		stackError(w, err)
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	manifest, err := installer.ReadManifestFromDex(path)
	if err != nil || !stackmanager.IsProviderPackage(manifest) {
		stackError(w, &stackmanager.Failure{Code: "invalid_provider_package", Message: "Select a QBOX stack-provider package."})
		return
	}
	var descriptor stackmanager.ProviderPackageDescriptor
	if json.Unmarshal(manifest.Package.Extensions[stackmanager.ProviderPackageExtension], &descriptor) != nil {
		stackError(w, &stackmanager.Failure{Code: "invalid_provider_package", Message: "Invalid provider descriptor."})
		return
	}
	expected := r.FormValue("expected_provider_version")
	if current, err := m.Provider(descriptor.Provider.ID); err == nil && current.Version != descriptor.Provider.Version && expected == "" {
		jsonStatus(w, 428, map[string]any{"code": "provider_update_required", "error": "Confirm the provider version update; existing project pins will be retained.", "provider_id": current.ID, "current_version": current.Version, "version": descriptor.Provider.Version})
		return
	}
	op, err := startProviderPackageImport(r.Context(), m, shellStackOwner, r.FormValue("request_id"), path, expected, "settings")
	if err != nil {
		stackError(w, err)
		return
	}
	jsonStatus(w, http.StatusAccepted, map[string]any{"provider_operation": op, "provider_id": descriptor.Provider.ID, "version": descriptor.Provider.Version})
}

func startProviderPackageImport(ctx context.Context, m *stackmanager.Manager, owner, requestID, path, expected, origin string) (stackmanager.Operation, error) {
	retained, digest, err := m.RetainProviderPackage(ctx, path)
	if err != nil {
		return stackmanager.Operation{}, err
	}
	if requestID == "" {
		// Only an import that still runs is joined; a finished one says nothing about now.
		base := "provider-import-" + digest
		requestID = base
		for attempt := 2; ; attempt++ {
			existing, err := m.RequestOperation(owner, requestID)
			if err != nil {
				break
			}
			if existing.State == "queued" || existing.State == "running" || existing.State == "cancelling" {
				return existing, nil
			}
			requestID = fmt.Sprintf("%s-%d", base, attempt)
		}
	}
	return m.Start(ctx, owner, stackmanager.Request{RequestID: requestID, Action: "import_provider", PackagePath: retained, PackageSHA256: digest, ExpectedVersion: expected, Origin: origin})
}

// Remote Store/peer callers enter the same trusted registry transaction before
// taking any ordinary module lease or stopping a process. Their explicit
// package-install request selects this version; CAS freezes the observed old
// adapter and preserves every previous project/runtime pin.
func (s *Server) installProviderPackageOutcome(ctx context.Context, path, digest string, signature installer.SigResult, manifest *installer.Manifest) (installOutcome, error) {
	m, err := s.developmentStackManager()
	if err != nil {
		return installOutcome{}, err
	}
	if err = m.AuthorizeProviderPackage(digest, signature); err != nil {
		return installOutcome{}, err
	}
	var descriptor stackmanager.ProviderPackageDescriptor
	if json.Unmarshal(manifest.Package.Extensions[stackmanager.ProviderPackageExtension], &descriptor) != nil {
		return installOutcome{}, errors.New("invalid provider descriptor")
	}
	expected := ""
	if current, lookupErr := m.Provider(descriptor.Provider.ID); lookupErr == nil && current.Version != descriptor.Provider.Version {
		expected = current.Version
	}
	op, err := startProviderPackageImport(ctx, m, "host:provider-store", "", path, expected, "store")
	if err != nil {
		return installOutcome{}, err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for op.State == "queued" || op.State == "running" || op.State == "cancelling" {
		select {
		case <-ctx.Done():
			return installOutcome{}, &installMutationError{cause: ctx.Err(), MayHaveExecuted: true}
		case <-ticker.C:
		}
		op, err = m.Operation("host:provider-store", op.ID)
		if err != nil {
			return installOutcome{}, &installMutationError{cause: err, MayHaveExecuted: true}
		}
	}
	if op.State != "completed" {
		var err error = &stackmanager.Failure{Code: "provider_install_failed", Message: "Provider registration did not complete."}
		if op.Error != nil {
			err = op.Error
		}
		if op.SideEffect == "unknown" {
			err = &installMutationError{cause: err, MayHaveExecuted: true}
		}
		return installOutcome{}, err
	}
	return installOutcome{ProviderOperation: &op, ProviderID: descriptor.Provider.ID, Committed: true, Result: &installer.Result{Manifest: *manifest}, PackageDigest: digest, Signature: signature}, nil
}

func (s *Server) handleProviderResource(w http.ResponseWriter, r *http.Request) {
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	raw, err := m.ProviderResource(r.Context(), r.PathValue("provider"), r.PathValue("version"), r.PathValue("kind"), r.URL.Query().Get("profile_id"))
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, map[string]any{"provider_id": r.PathValue("provider"), "provider_version": r.PathValue("version"), "profile_id": r.URL.Query().Get("profile_id"), "kind": r.PathValue("kind"), "content": string(raw)})
}
