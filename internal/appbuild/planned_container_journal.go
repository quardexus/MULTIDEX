// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/quardexus/dexus/dockerclient"
	"github.com/quardexus/multidex/internal/securematerial"
)

var containerOperationPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ContainerBuildOutcomeError preserves a durable recovery handle. Retrying a
// build with an unknown outcome is not authorized by a transport interruption.
type ContainerBuildOutcomeError struct {
	OperationID string
	Unknown     bool
	Cause       error
}

func (e *ContainerBuildOutcomeError) Error() string {
	return fmt.Sprintf("container build operation %s requires reconciliation: %v", e.OperationID, e.Cause)
}
func (e *ContainerBuildOutcomeError) Unwrap() error { return e.Cause }

type ContainerBuildStatus struct {
	OperationID  string `json:"operation_id"`
	ArtifactRef  string `json:"artifact_ref"`
	PlanRef      string `json:"plan_ref"`
	PlanRevision uint64 `json:"plan_revision"`
	Target       string `json:"target"`
	State        string `json:"state"`
	ImageID      string `json:"image_id,omitempty"`
}
type containerBuildRecord struct {
	Schema string `json:"schema"`
	ContainerBuildStatus
	OwnerSHA256  string                   `json:"owner_sha256"`
	RecipeSHA256 string                   `json:"recipe_sha256"`
	Environment  dockerclient.Environment `json:"environment"`
	CreatedAt    time.Time                `json:"created_at"`
}
type containerBuildJournal struct {
	dir    string
	record containerBuildRecord
}

func newContainerBuildJournal(root, nonce string, a Artifact, e PlanExecution, recipe string) (*containerBuildJournal, error) {
	if !filepath.IsAbs(root) || !containerOperationPattern.MatchString(nonce) {
		return nil, errors.New("durable container build receipt store is required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := realDirectory(root); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	if len(entries) >= 4096 {
		return nil, errors.New("container build recovery journal requires reconciliation before more builds")
	}
	dir := filepath.Join(root, nonce)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	j := &containerBuildJournal{dir: dir, record: containerBuildRecord{
		Schema: "mdx-container-build/1", OwnerSHA256: digestBytes([]byte(a.Owner)), RecipeSHA256: digestBytes([]byte(recipe)), Environment: *e.Docker, CreatedAt: time.Now().UTC(),
		ContainerBuildStatus: ContainerBuildStatus{OperationID: nonce, ArtifactRef: a.Ref, PlanRef: e.Spec.ID, PlanRevision: e.Spec.Revision, Target: e.Spec.Targets[0], State: "building"},
	}}
	if err := j.save(); err != nil {
		return nil, err
	}
	return j, nil
}
func (j *containerBuildJournal) save() error {
	raw, err := json.Marshal(j.record)
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(filepath.Join(j.dir, "receipt.json"), raw, 32<<10)
}
func (j *containerBuildJournal) iidPath() string { return filepath.Join(j.dir, "image.id") }
func (j *containerBuildJournal) readIID() (string, error) {
	path := j.iidPath()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 256 {
		return "", errors.New("invalid container build image receipt")
	}
	raw, err := securematerial.ReadBounded(path, 256)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if !dockerclient.ImageIDPattern.MatchString(id) {
		return "", errors.New("invalid immutable image ID in build receipt")
	}
	return id, nil
}
func (j *containerBuildJournal) removeSettled() error {
	if !containerOperationPattern.MatchString(filepath.Base(j.dir)) {
		return errors.New("invalid container receipt directory")
	}
	if err := realDirectory(j.dir); err != nil {
		return err
	}
	if err := os.RemoveAll(j.dir); err != nil {
		return err
	}
	return securematerial.SyncDirectory(filepath.Dir(j.dir))
}
func readContainerBuildJournal(root, owner, operationID string) (*containerBuildJournal, error) {
	if !containerOperationPattern.MatchString(operationID) || owner == "" {
		return nil, errors.New("invalid container build operation")
	}
	dir := filepath.Join(root, operationID)
	if err := realDirectory(dir); err != nil {
		return nil, err
	}
	raw, err := readRegular(context.Background(), filepath.Join(dir, "receipt.json"), 32<<10)
	if err != nil {
		return nil, err
	}
	var record containerBuildRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("container build receipt has trailing data")
	}
	if record.Schema != "mdx-container-build/1" || record.OperationID != operationID || record.OwnerSHA256 != digestBytes([]byte(owner)) {
		return nil, errors.New("container build operation is unavailable in this workspace")
	}
	return &containerBuildJournal{dir: dir, record: record}, nil
}

// ContainerBuildStatus reads an owner's durable operation receipt and checks the
// original daemon for its exact image. No build, pull, remove or other mutation
// is repeated. Absence of an image cannot prove a cancelled daemon build failed.
func (w *Workspace) ContainerBuildStatus(ctx context.Context, owner, operationID string) (ContainerBuildStatus, error) {
	j, err := readContainerBuildJournal(filepath.Join(w.root, "container-builds"), owner, operationID)
	if err != nil {
		return ContainerBuildStatus{}, err
	}
	client, err := dockerclient.New(j.record.Environment)
	if err != nil {
		return j.record.ContainerBuildStatus, err
	}
	return reconcileContainerBuild(ctx, j, client)
}
func reconcileContainerBuild(ctx context.Context, j *containerBuildJournal, client containerBuildClient) (ContainerBuildStatus, error) {
	status := j.record.ContainerBuildStatus
	if status.State == "image_removed" {
		return status, nil
	}
	status.State = "outcome_unknown"
	id, err := j.readIID()
	if err != nil {
		return status, err
	}
	if id == "" {
		id = status.ImageID
	}
	if id == "" {
		result, err := client.Run(ctx, "image", "ls", "--no-trunc", "--filter", "label="+containerBuildLabel+"="+status.OperationID, "--format", "{{.ID}}")
		if err != nil {
			return status, err
		}
		if len(result.Stdout) > 4096 {
			return status, errors.New("container image reconciliation response exceeds bounds")
		}
		seen := map[string]bool{}
		for _, value := range strings.Fields(string(result.Stdout)) {
			if !dockerclient.ImageIDPattern.MatchString(value) {
				return status, errors.New("invalid reconciliation image ID")
			}
			seen[value] = true
		}
		if len(seen) == 0 {
			return status, nil
		}
		if len(seen) != 1 {
			return status, errors.New("multiple images match the same build operation; outcome remains unknown")
		}
		for value := range seen {
			id = value
		}
	}
	image, err := client.InspectImage(ctx, id)
	if err != nil {
		return status, err
	}
	if image.ID != id || image.Labels[containerBuildLabel] != status.OperationID || image.OS != j.record.Environment.OS || image.Arch != j.record.Environment.Arch {
		return status, errors.New("container build reconciliation identity, ownership or target differs")
	}
	status.ImageID, status.State = id, "image_verified"
	return status, nil
}
