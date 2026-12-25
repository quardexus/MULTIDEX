// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// probe.go discovers the well-known local inference servers, native Ollama and
// OpenAI-compatible runtimes, which need no saved configuration.
package inference

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// LocalServer is a well-known local inference endpoint.
type LocalServer struct {
	ID      string `json:"id"`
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

// localState is the last answer of the local servers. Asking them takes up to
// a second: Windows needs that long to see that nobody listens on a port.
var localState struct {
	sync.Mutex
	found  []LocalServer
	at     time.Time
	asking chan struct{} // closed when the answers are in
}

const localStateFresh = 3 * time.Second

// A closed port is given up soon. A program that took the connection gets
// longer: on a busy computer a running Ollama needs a second for its list.
const localAnswerTimeout = 3 * time.Second

var localServerClient = &http.Client{
	Timeout: localAnswerTimeout,
	Transport: &http.Transport{
		DialContext:     (&net.Dialer{Timeout: 900 * time.Millisecond}).DialContext,
		IdleConnTimeout: 30 * time.Second,
	},
}

// askLocalServers is called with localState locked.
func askLocalServers() chan struct{} {
	if localState.asking == nil {
		done := make(chan struct{})
		localState.asking = done
		servers := slices.Clone(knownLocalServers)
		go func() {
			defer close(done)
			var probes sync.WaitGroup
			for i := range servers {
				probes.Go(func() { servers[i].Alive = listsModels(context.Background(), localServerClient, servers[i]) })
			}
			probes.Wait()
			localState.Lock()
			defer localState.Unlock()
			localState.found, localState.at, localState.asking = servers, time.Now(), nil
		}()
	}
	return localState.asking
}

// ProbeLocalServers checks each runtime through its native catalogue route.
func ProbeLocalServers(ctx context.Context) []LocalServer {
	localState.Lock()
	done := askLocalServers()
	localState.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return slices.Clone(knownLocalServers)
	}
	localState.Lock()
	defer localState.Unlock()
	return slices.Clone(localState.found)
}

// LocalServersFound returns the last known state at once, nil before the first
// one. When it is no longer fresh a new check starts, and complete is false
// until its answers are in.
func LocalServersFound() (servers []LocalServer, complete bool) {
	localState.Lock()
	defer localState.Unlock()
	complete = localState.found != nil && time.Since(localState.at) < localStateFresh
	if !complete {
		askLocalServers()
	}
	return slices.Clone(localState.found), complete
}

// listsModels: other programs use these ports too and answer any path.
func listsModels(ctx context.Context, client *http.Client, server LocalServer) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, localServerProbeURL(server), nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var list map[string]json.RawMessage
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list) != nil {
		return false
	}
	field := "data"
	if server.Type == "ollama" {
		field = "models"
	}
	_, listed := list[field]
	return listed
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
