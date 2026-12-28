// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/quardexus/multidex/internal/strictjson"
)

// VerifyContainerArchive accepts a single untagged docker-save image. Layer
// hashes bind config diff_ids, preventing a config-only image identity claim.
// No archive paths are extracted and no Docker daemon is contacted.
func VerifyContainerArchive(ctx context.Context, r io.Reader, imageID, target string) error {
	if !ContainerTarget(target) || !strings.HasPrefix(imageID, "sha256:") || !packageHash.MatchString(strings.TrimPrefix(imageID, "sha256:")) {
		return errors.New("invalid container archive identity")
	}
	tr := tar.NewReader(r)
	hashes := map[string]string{}
	diffHashes := map[string]string{}
	sizes := map[string]int64{}
	jsonFiles := map[string][]byte{}
	seen := map[string]bool{}
	var total, saved, expanded int64
	for count := 0; ; count++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if count >= MaxArchiveEntries || !SafePackagePath(name) || seen[name] || h.Size < 0 || h.Size > MaxContainerImageBytes {
			return errors.New("unsafe or oversized image archive")
		}
		seen[name] = true
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
			return errors.New("image archive must contain regular data only")
		}
		total += h.Size
		if total > MaxContainerImageBytes {
			return errors.New("image archive exceeds size limit")
		}
		hash := sha256.New()
		var data bytes.Buffer
		destination := io.Writer(hash)
		// Config names can be OCI blob paths without .json. Only bounded JSON
		// candidates are retained; large layers are hashed in constant memory.
		if h.Size <= MaxManifestBytes && saved+h.Size <= 8<<20 {
			destination = io.MultiWriter(hash, &data)
		}
		buffered := bufio.NewReader(io.TeeReader(tr, destination))
		magic, _ := buffered.Peek(2)
		if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
			gz, err := gzip.NewReader(buffered)
			if err != nil {
				return err
			}
			diff := sha256.New()
			n, err := copyContext(ctx, diff, io.LimitReader(gz, MaxContainerImageBytes-expanded+1))
			gz.Close()
			if err != nil {
				return err
			}
			expanded += n
			if expanded > MaxContainerImageBytes {
				return errors.New("image expanded layers exceed bound")
			}
			diffHashes[name] = hex.EncodeToString(diff.Sum(nil))
			if _, err = copyContext(ctx, io.Discard, buffered); err != nil {
				return err
			}
		} else {
			if _, err = copyContext(ctx, io.Discard, buffered); err != nil {
				return err
			}
			expanded += h.Size
			if expanded > MaxContainerImageBytes {
				return errors.New("image expanded layers exceed bound")
			}
		}
		hashes[name] = hex.EncodeToString(hash.Sum(nil))
		if diffHashes[name] == "" {
			diffHashes[name] = hashes[name]
		}
		sizes[name] = h.Size
		if data.Len() > 0 && json.Valid(data.Bytes()) {
			if err := strictjson.Check(data.Bytes()); err != nil {
				return fmt.Errorf("ambiguous image metadata %q: %w", name, err)
			}
			jsonFiles[name] = data.Bytes()
			saved += h.Size
		}
	}
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(jsonFiles["manifest.json"], &manifest); err != nil || len(manifest) != 1 || len(manifest[0].RepoTags) != 0 {
		return errors.New("image archive must contain one untagged image")
	}
	m := manifest[0]
	if seen["repositories"] {
		raw := jsonFiles["repositories"]
		var repositories map[string]json.RawMessage
		if err := json.Unmarshal(raw, &repositories); err != nil || len(repositories) != 0 {
			return errors.New("image archive contains mutable repository names")
		}
	}
	configID := "sha256:" + hashes[m.Config]
	if configID != imageID || seen["index.json"] {
		if err := verifyOCIImageChain(ctx, imageID, configID, target, m.Layers, hashes, sizes, jsonFiles); err != nil {
			return err
		}
	}
	var config struct {
		OS     string `json:"os"`
		Arch   string `json:"architecture"`
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(jsonFiles[m.Config], &config); err != nil {
		return err
	}
	if "docker-"+config.OS+"-"+config.Arch != target {
		return errors.New("image target differs from declared target")
	}
	if len(m.Layers) != len(config.RootFS.DiffIDs) {
		return errors.New("image layer identity list differs")
	}
	for i, name := range m.Layers {
		digest, ok := diffHashes[name]
		if !ok || "sha256:"+digest != config.RootFS.DiffIDs[i] {
			return fmt.Errorf("image layer %d digest differs", i)
		}
	}
	return nil
}

type imageDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS   string `json:"os"`
		Arch string `json:"architecture"`
	} `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}
type imageManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Manifests     []imageDescriptor `json:"manifests"`
	Config        imageDescriptor   `json:"config"`
	Layers        []imageDescriptor `json:"layers"`
}

func imageBlobPath(digest string) string {
	if !strings.HasPrefix(digest, "sha256:") || !packageHash.MatchString(strings.TrimPrefix(digest, "sha256:")) {
		return ""
	}
	return "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
}

const maxOCIManifestVisits = 1024

func verifyOCIImageChain(ctx context.Context, imageID, configID, target string, layers []string, hashes map[string]string, sizes map[string]int64, jsonFiles map[string][]byte) error {
	var index imageManifest
	if err := json.Unmarshal(jsonFiles["index.json"], &index); err != nil || index.SchemaVersion != 2 || len(index.Manifests) != 1 {
		return errors.New("OCI image index does not select the immutable image ID")
	}
	// Classic Docker store identifies images by config digest; containerd store uses the index manifest digest.
	if configID != imageID && index.Manifests[0].Digest != imageID {
		return errors.New("OCI image index does not select the immutable image ID")
	}
	for key, value := range index.Manifests[0].Annotations {
		if (key == "org.opencontainers.image.ref.name" || key == "io.containerd.image.name") && value != "" && value != imageID && value != strings.TrimPrefix(imageID, "sha256:") {
			return errors.New("OCI image archive contains a mutable name")
		}
	}
	visited := make(map[string]bool)
	visits := 0
	var walk func(imageDescriptor, int) (*imageManifest, error)
	walk = func(d imageDescriptor, depth int) (*imageManifest, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		visits++
		if visits > maxOCIManifestVisits {
			return nil, errors.New("OCI manifest graph exceeds visit limit")
		}
		name := imageBlobPath(d.Digest)
		if depth > 8 || name == "" || "sha256:"+hashes[name] != d.Digest || sizes[name] != d.Size {
			return nil, errors.New("OCI descriptor digest/size differs")
		}
		if visited[d.Digest] {
			return nil, nil
		}
		visited[d.Digest] = true
		var node imageManifest
		if err := json.Unmarshal(jsonFiles[name], &node); err != nil || node.SchemaVersion != 2 {
			return nil, errors.New("invalid OCI manifest")
		}
		if node.Config.Digest != "" {
			if node.Config.Digest != configID {
				return nil, nil
			}
			configName := imageBlobPath(configID)
			if "sha256:"+hashes[configName] != configID || sizes[configName] != node.Config.Size {
				return nil, errors.New("OCI config descriptor differs")
			}
			return &node, nil
		}
		if len(node.Manifests) == 0 || len(node.Manifests) > 256 {
			return nil, errors.New("invalid OCI manifest list")
		}
		var selected *imageManifest
		for _, child := range node.Manifests {
			if child.Platform != nil && "docker-"+child.Platform.OS+"-"+child.Platform.Arch != target {
				continue
			}
			result, err := walk(child, depth+1)
			if err != nil {
				return nil, err
			}
			if result != nil {
				if selected != nil {
					return nil, errors.New("ambiguous OCI target")
				}
				selected = result
			}
		}
		return selected, nil
	}
	selected, err := walk(index.Manifests[0], 0)
	if err != nil {
		return err
	}
	if selected == nil || len(selected.Layers) != len(layers) {
		return errors.New("OCI image does not bind selected target/config/layers")
	}
	for i, layer := range selected.Layers {
		if imageBlobPath(layer.Digest) != layers[i] || "sha256:"+hashes[layers[i]] != layer.Digest || sizes[layers[i]] != layer.Size {
			return errors.New("OCI layer descriptor differs")
		}
	}
	return nil
}
