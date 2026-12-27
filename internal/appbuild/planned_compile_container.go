// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/dexus/dockerclient"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const containerBuildLabel = "com.multidex.build"

type containerBuildClient interface {
	Run(context.Context, ...string) (dockerclient.Result, error)
	InspectImage(context.Context, string) (dockerclient.Image, error)
	SaveImage(context.Context, string, string) error
}

func compileContainerPlanned(ctx context.Context, a *Artifact, execution PlanExecution) (plannedOutputs, []Diagnostic, error) {
	if execution.Docker == nil {
		return plannedOutputs{}, []Diagnostic{{Code: "docker_environment_unavailable", Message: "Select a discovered local Docker engine for the exact container target."}}, nil
	}
	client, err := newContainerBuildClient(*execution.Docker)
	if err != nil {
		return plannedOutputs{}, nil, err
	}
	return compileContainerPlannedWith(ctx, a, execution, client)
}

// The author controls application source, never Docker CLI arguments, host
// mounts, build secrets or a mutable install-time image reference.
func compileContainerPlannedWith(ctx context.Context, a *Artifact, e PlanExecution, client containerBuildClient) (out plannedOutputs, diagnostics []Diagnostic, resultErr error) {
	out = plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
	fail := func(code, message string) (plannedOutputs, []Diagnostic, error) {
		return out, []Diagnostic{{Code: code, Message: message}}, nil
	}
	if a == nil || !filepath.IsAbs(a.TreeDir) || e.Docker == nil || e.Docker.Status != "ready" || len(e.Spec.Targets) != 1 || e.Spec.Targets[0] != e.Docker.Target() {
		return fail("docker_target_unavailable", "The exact selected local Docker engine must be available; cross-engine emulation is not inferred.")
	}
	target := e.Spec.Targets[0]
	if err := installer.ValidateContainerModuleAPI(&a.Manifest, target); err != nil {
		return fail("container_host_api_unavailable", err.Error())
	}
	if ok, reason := stackmanager.ContainerProfileAvailable(e.Spec.ProviderID, e.Spec.ProfileID, target); !ok {
		return fail(reason, "This registered profile has no verified host-owned container recipe for the selected target.")
	}
	work, err := os.MkdirTemp("", "multidex-container-build-")
	if err != nil {
		return out, nil, err
	}
	defer discardScratch(work)
	contextRoot := filepath.Join(work, "context")
	if err = os.MkdirAll(contextRoot, 0700); err != nil {
		return out, nil, err
	}
	recipe, err := prepareContainerRecipe(ctx, *a, e, contextRoot)
	if err != nil {
		return fail("container_recipe_invalid", err.Error())
	}
	// Resolve each official base once and freeze the registry digest in FROM.
	// The resulting package contains an offline exact image, not these tags.
	for token, reference := range recipe.Bases {
		if _, err = client.Run(ctx, "image", "pull", reference); err != nil {
			return out, nil, fmt.Errorf("pull container base %s: %w", reference, err)
		}
		baseResult, inspectErr := client.Run(ctx, "image", "inspect", reference)
		if inspectErr != nil {
			return out, nil, inspectErr
		}
		var bases []dockerclient.Image
		if json.Unmarshal(baseResult.Stdout, &bases) != nil || len(bases) != 1 || !dockerclient.ImageIDPattern.MatchString(bases[0].ID) {
			return out, nil, errors.New("base image inspect response is invalid")
		}
		base := bases[0]
		if base.OS != e.Docker.OS || base.Arch != e.Docker.Arch {
			return fail("container_base_target_mismatch", "The official base image does not match the selected Docker engine.")
		}
		frozen, freezeErr := containerBaseDigest(reference, base.RepoDigests)
		if freezeErr != nil {
			return out, nil, freezeErr
		}
		recipe.Dockerfile = strings.ReplaceAll(recipe.Dockerfile, "{{"+token+"}}", frozen)
	}
	if err = os.WriteFile(filepath.Join(contextRoot, "Dockerfile"), []byte(recipe.Dockerfile), 0600); err != nil {
		return out, nil, err
	}
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return out, nil, err
	}
	owner := hex.EncodeToString(nonce)
	journal, err := newContainerBuildJournal(e.containerJournalRoot, owner, *a, e, recipe.Dockerfile)
	if err != nil {
		return out, nil, err
	}
	iidfile := journal.iidPath()
	var imageID string
	buildUnknown := false
	defer func() {
		// A failed/cancelled build may have completed in the daemon. Only an
		// exact image carrying this unguessable operation label is removable.
		clean, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		keepReceipt := buildUnknown
		defer func() {
			if keepReceipt {
				if journal.record.State == "building" {
					journal.record.State = "outcome_unknown"
				}
				journal.record.ImageID = imageID
				resultErr = &ContainerBuildOutcomeError{OperationID: owner, Unknown: true, Cause: errors.Join(resultErr, journal.save())}
			} else {
				resultErr = errors.Join(resultErr, journal.removeSettled())
			}
		}()
		if imageID == "" {
			var readErr error
			imageID, readErr = journal.readIID()
			if readErr != nil {
				keepReceipt = true
				resultErr = errors.Join(resultErr, readErr)
				return
			}
		}
		if !dockerclient.ImageIDPattern.MatchString(imageID) {
			return
		}
		image, inspectErr := client.InspectImage(clean, imageID)
		if inspectErr != nil {
			keepReceipt = true
			journal.record.State = "cleanup_unknown"
			resultErr = errors.Join(resultErr, fmt.Errorf("owned container image cleanup could not verify outcome: %w", inspectErr))
			return
		}
		if image.Labels[containerBuildLabel] != owner {
			keepReceipt = true
			journal.record.State = "cleanup_unknown"
			resultErr = errors.Join(resultErr, errors.New("refused container image cleanup: ownership label differs"))
			return
		}
		_, removeErr := client.Run(clean, "image", "rm", imageID)
		if removeErr != nil {
			keepReceipt = true
			journal.record.State = "cleanup_unknown"
			resultErr = errors.Join(resultErr, fmt.Errorf("owned container image cleanup failed: %w", removeErr))
		} else {
			journal.record.State = "image_removed"
		}
	}()
	log, err := client.Run(ctx, "build", "--iidfile", iidfile, "--label", containerBuildLabel+"="+owner, "--rm", "--force-rm", contextRoot)
	if err != nil {
		// The CLI ends with the build it reports. After Stop, and without an
		// answer of Docker, nobody knows whether the build goes on.
		var askErr error
		if imageID, askErr = containerBuildImage(ctx, client, owner); askErr != nil || ctx.Err() != nil {
			buildUnknown = true
			return out, nil, err
		}
		return fail("container_build_failed", boundedContainerBuildLog(log, err))
	}
	imageID, err = journal.readIID()
	if err != nil || imageID == "" {
		buildUnknown = true
		return out, nil, errors.New("Docker did not write a bounded image ID receipt")
	}
	image, err := client.InspectImage(ctx, imageID)
	if err != nil {
		return out, nil, err
	}
	if image.ID != imageID || image.OS != e.Docker.OS || image.Arch != e.Docker.Arch || image.Labels[containerBuildLabel] != owner {
		return out, nil, errors.New("built image identity, target or ownership differs from its receipt")
	}
	relative := plannedBuildPrefix + target + "/image.tar"
	absolute := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	if err = os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return out, nil, err
	}
	if err = client.SaveImage(ctx, imageID, absolute); err != nil {
		return out, nil, err
	}
	if _, _, err = digestRegular(ctx, absolute, maxContainerImageBytes); err != nil {
		return out, nil, err
	}
	archive, err := os.Open(absolute)
	if err != nil {
		return out, nil, err
	}
	verifyErr := qdex.VerifyContainerArchive(ctx, archive, imageID, target)
	closeErr := archive.Close()
	if err = errors.Join(verifyErr, closeErr); err != nil {
		return fail("invalid_container_archive", err.Error())
	}
	out.RuntimeFiles[relative] = true
	out.NativeFiles[relative] = []string{target}
	dataPath := "/data"
	if e.Docker.OS == "windows" {
		dataPath = "C:/data"
	}
	out.Launches = []plannedLaunch{{Target: target, Container: &qdex.ContainerLaunch{ImageArtifact: relative, ImageID: imageID, Port: 3000, DataPath: dataPath}}}
	return out, nil, nil
}

func containerBaseDigest(reference string, values []string) (string, error) {
	repository := reference
	if i := strings.LastIndex(repository, ":"); i > strings.LastIndex(repository, "/") {
		repository = repository[:i]
	}
	for _, value := range values {
		name, digest, ok := strings.Cut(value, "@")
		if ok && dockerclient.ImageIDPattern.MatchString(digest) && (name == repository || name == "docker.io/library/"+repository || name == "docker.io/"+repository) {
			return value, nil
		}
	}
	return "", fmt.Errorf("official base %s has no matching immutable registry digest", reference)
}
func boundedContainerBuildLog(log dockerclient.Result, err error) string {
	message := string(log.Stderr)
	if message == "" {
		message = string(log.Stdout)
	}
	if message == "" {
		message = err.Error()
	}
	if len(message) > 8192 {
		message = strings.ToValidUTF8(message[len(message)-8192:], "")
	}
	return "Container compilation failed:\n" + message
}
