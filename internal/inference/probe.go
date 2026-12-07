// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// probe.go discovers zero-config local resources: well-known local inference
// servers (native Ollama plus OpenAI-compatible runtimes) reachable without
// any saved configuration, and
// the host toolchain (go/node/php) that gates which app stacks the context
// bundle allows the model to use.
package inference

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// LocalServer is a well-known local inference endpoint.
type LocalServer struct {
	ID      string `json:"id"`   // "ollama" | "lmstudio"
	Type    string `json:"type"` // "ollama" | "openai"
	Name    string `json:"name"` // display name
	BaseURL string `json:"base_url"`
	Alive   bool   `json:"alive"`
}

var knownLocalServers = []LocalServer{
	{ID: "ollama", Type: "ollama", Name: "Ollama (local)", BaseURL: "http://127.0.0.1:11434"},
	{ID: "lmstudio", Type: "openai", Name: "LM Studio (local)", BaseURL: "http://127.0.0.1:1234/v1"},
	{ID: "jan", Type: "openai", Name: "Jan (local)", BaseURL: "http://127.0.0.1:1337/v1"},
	{ID: "llamacpp", Type: "openai", Name: "llama.cpp (local)", BaseURL: "http://127.0.0.1:8080/v1"},
}

// ProbeLocalServers checks each runtime through its native catalogue route.
func ProbeLocalServers(ctx context.Context) []LocalServer {
	out := make([]LocalServer, len(knownLocalServers))
	copy(out, knownLocalServers)
	client := &http.Client{Timeout: 900 * time.Millisecond}
	for i := range out {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, localServerProbeURL(out[i]), nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		out[i].Alive = resp.StatusCode >= 200 && resp.StatusCode < 300
	}
	return out
}

func localServerProbeURL(server LocalServer) string {
	base := strings.TrimRight(server.BaseURL, "/")
	if server.Type == "ollama" {
		return normalizeOllamaBaseURL(base) + "/api/tags"
	}
	return base + "/models"
}

// localServerByID returns a known local server definition.
func localServerByID(id string) (LocalServer, bool) {
	for _, s := range knownLocalServers {
		if s.ID == id {
			return s, true
		}
	}
	return LocalServer{}, false
}

// Toolchain reports which compilers/runtimes exist on this host. It drives the
// stack policy in the context bundle: stacks whose tooling is absent are
// forbidden outright so the model never generates something we cannot run.
type Toolchain struct {
	Go   bool `json:"go"`
	Node bool `json:"node"`
	PHP  bool `json:"php"`
}

// ProbeToolchain checks PATH for the supported stack tools.
func ProbeToolchain() Toolchain {
	has := func(bin string) bool {
		_, err := exec.LookPath(bin)
		return err == nil
	}
	return Toolchain{Go: has("go"), Node: has("node"), PHP: has("php")}
}
