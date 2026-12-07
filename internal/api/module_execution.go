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
	"runtime"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
)

type moduleExecutionOption struct {
	Target     string `json:"target"`
	Available  bool   `json:"available"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}
type moduleExecutionView struct {
	Target   string                  `json:"target"`
	Revision string                  `json:"revision"`
	Managed  bool                    `json:"managed"`
	Options  []moduleExecutionOption `json:"options"`
}

func executionRevision(receipt moduleLineage) string {
	raw, _ := json.Marshal(receipt)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func selectedExecutionTarget(receipt moduleLineage) string {
	if receipt.ExecutionTarget != "" {
		return receipt.ExecutionTarget
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

func (s *Server) handleGetModuleExecution(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) || s.moduleLineages == nil {
		jsonErr(w, "managed module not found", http.StatusNotFound)
		return
	}
	_, release, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer release()
	receipt, ok := s.moduleLineages.entry(name)
	if !ok || receipt.Tombstoned {
		jsonOK(w, moduleExecutionView{Options: []moduleExecutionOption{}})
		return
	}
	manifest, err := s.readInstalledManifest(name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	view := moduleExecutionView{Target: selectedExecutionTarget(receipt), Revision: executionRevision(receipt), Managed: true, Options: []moduleExecutionOption{}}
	if manifest.Package == nil {
		view.Options = append(view.Options, moduleExecutionOption{Target: view.Target, Available: true})
		jsonOK(w, view)
		return
	}
	view.Options = s.moduleExecutionOptions(r.Context(), manifest)
	jsonOK(w, view)
}

// Switching execution reuses the signed package install transaction. It never
// edits executable/daemon fields in a live module config independently of its
// protected lineage or assumes cancellation means the old process recovered.
func (s *Server) handlePutModuleExecution(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var request struct {
		Target   string `json:"target"`
		Revision string `json:"expected_revision"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		jsonErr(w, "one execution choice is required", http.StatusBadRequest)
		return
	}
	if !moduleNameRe.MatchString(name) || !qdex.ValidTarget(request.Target) || request.Revision == "" {
		jsonErr(w, "an exact target and current execution revision are required", http.StatusBadRequest)
		return
	}
	if s.moduleLineages == nil || s.store == nil {
		jsonErr(w, "managed package archive is unavailable", http.StatusServiceUnavailable)
		return
	}
	_, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()
	receipt, ok := s.moduleLineages.entry(name)
	if !ok || receipt.Tombstoned {
		jsonErr(w, "managed module not found", http.StatusNotFound)
		return
	}
	if executionRevision(receipt) != request.Revision {
		jsonErr(w, "execution choice changed; refresh the module settings", http.StatusConflict)
		return
	}
	manifest, err := s.readInstalledManifest(name)
	if err != nil || manifest.Package == nil {
		jsonErr(w, "execution variants require a QBOX 2 package", http.StatusBadRequest)
		return
	}
	if selectedExecutionTarget(receipt) == request.Target {
		if err := s.validateManagedModulePayload(name); err == nil {
			jsonOK(w, map[string]any{"target": request.Target, "unchanged": true, "revision": executionRevision(receipt)})
			return
		}
		// Explicitly selecting again may rebind a changed SDK or Docker engine.
		// Full signed-package admission below remains mandatory.
	}
	found := false
	for _, target := range manifest.Package.Targets {
		found = found || target.ID == request.Target
	}
	if !found {
		jsonErr(w, "the signed package does not contain this delivery target", http.StatusBadRequest)
		return
	}
	path, archived, cleanup, err := s.copyArchivedRelease(name, receipt.Version)
	if err != nil {
		jsonErr(w, "the exact installed package must be present in local history: "+err.Error(), http.StatusConflict)
		return
	}
	defer cleanup()
	if !strings.EqualFold(archived.Sha256, receipt.PackageDigest) {
		jsonErr(w, "archived package differs from the installed package", http.StatusConflict)
		return
	}
	version, err := installer.ReadManifestFromDex(path)
	if err != nil || version.Name != name || version.Version != receipt.Version {
		jsonErr(w, "archived package identity changed", http.StatusConflict)
		return
	}
	// The protected receipt CAS above is still under the same module lock.
	// Its signature digest is not the editable source-tree revision used by
	// agent edit expectations; passing it there would reject every switch.
	out, err := s.installExecutionPackageUnderOperation(r.Context(), path, receipt, request.Target)
	if err != nil {
		if writeModuleMutationUnknown(w, err) {
			return
		}
		jsonErr(w, fmt.Sprintf("execution change failed: %v", err), http.StatusBadRequest)
		return
	}
	s.observeVersionActivationStart(r.Context(), &out)
	s.publishInstallUnderOperation(out)
	updated, _ := s.moduleLineages.entry(name)
	response := installResponse(out)
	response["target"] = request.Target
	response["revision"] = executionRevision(updated)
	jsonOK(w, response)
}

// Source install_once already authorized these exact signed bytes. Reusing
// their protected receipt for a delivery change does not trust the publisher
// globally or approve a different version, signer or archive.
func (s *Server) installExecutionPackageUnderOperation(ctx context.Context, path string, receipt moduleLineage, target string) (installOutcome, error) {
	snapshot, err := s.snapshotDexPackage(path)
	if err != nil {
		return installOutcome{}, err
	}
	defer snapshot.Close()
	digest := hex.EncodeToString(snapshot.SHA256[:])
	if !strings.EqualFold(digest, receipt.PackageDigest) {
		return installOutcome{}, fmt.Errorf("execution archive differs from its protected approval")
	}
	sig, err := verifyRequiredPackageSignature(snapshot.Path)
	if err != nil {
		return installOutcome{}, err
	}
	if sig.AuthorKey != receipt.AuthorKey || sig.Fingerprint != receipt.Publisher {
		return installOutcome{}, fmt.Errorf("execution archive publisher differs from its protected approval")
	}
	manifest, err := installer.ReadManifestFromDex(snapshot.Path)
	if err != nil {
		return installOutcome{}, err
	}
	if manifest.Name != receipt.Alias || manifest.Version != receipt.Version {
		return installOutcome{}, fmt.Errorf("execution archive identity differs from its protected approval")
	}
	return s.installVerifiedDexPackageLockedContext(ctx, snapshot.Path, digest, sig, manifest, moduleInstallExpectation{executionTarget: target, expectedPackageDigest: receipt.PackageDigest})
}
