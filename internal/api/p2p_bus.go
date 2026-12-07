// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/qsign"
)

const peerBusPath = "/api/v1/p2p/bus/call"
const peerBusRegistryPath = "/api/v1/p2p/bus/registry"

type peerBusRequest struct {
	FromApp string             `json:"from_app"`
	Call    appbus.CallRequest `json:"call"`
}

type peerBusRegistryRequest struct {
	FromApp string `json:"from_app"`
}

type remoteApp struct {
	Peer string     `json:"peer"`
	App  appbus.App `json:"app"`
}

type peerExportTool struct {
	Name        string                 `json:"name"`
	Title       string                 `json:"title"`
	Description string                 `json:"description"`
	SideEffects string                 `json:"side_effects"`
	State       appbus.PeerExportState `json:"state"`
}

type peerExportApp struct {
	App   string           `json:"app"`
	Title string           `json:"title"`
	Tools []peerExportTool `json:"tools"`
}

func (s *Server) handlePeerExports(w http.ResponseWriter, r *http.Request) {
	fingerprint := strings.TrimSpace(r.PathValue("fingerprint"))
	if s.peers == nil || s.appBus == nil || s.appRegistry == nil {
		http.NotFound(w, r)
		return
	}
	paired, err := s.peers.withPaired(fingerprint, nil)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !paired {
		jsonErr(w, "peer is not paired", http.StatusNotFound)
		return
	}
	principal := "peer:" + fingerprint
	apps := make([]peerExportApp, 0)
	for _, app := range s.appRegistry.List() {
		if app.API == nil {
			continue
		}
		tools := make([]peerExportTool, 0, len(app.API.Tools))
		for _, tool := range app.API.Tools {
			if tool.SideEffects == "destructive" {
				continue
			}
			tools = append(tools, peerExportTool{
				Name: tool.Name, Title: tool.Title, Description: tool.Description,
				SideEffects: tool.SideEffects,
				State:       s.appBus.Grants().PeerExportState(principal, app.Name, tool.Name),
			})
		}
		if len(tools) != 0 {
			apps = append(apps, peerExportApp{App: app.Name, Title: app.Title, Tools: tools})
		}
	}
	jsonOK(w, map[string]interface{}{
		"fingerprint": fingerprint, "principal": principal, "apps": apps,
	})
}

func (s *Server) handlePeerExportUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		App     string `json:"app"`
		Tool    string `json:"tool"`
		Allowed *bool  `json:"allowed"`
	}
	if err := decodeStrictJSONBody(w, r, 16<<10, &body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.App == "" || body.Tool == "" || body.Allowed == nil {
		jsonErr(w, "app, tool and allowed are required", http.StatusBadRequest)
		return
	}
	fingerprint := strings.TrimSpace(r.PathValue("fingerprint"))
	if s.peers == nil || s.appBus == nil || s.appRegistry == nil {
		http.NotFound(w, r)
		return
	}
	principal := "peer:" + fingerprint
	validationStatus := 0
	paired, err := s.peers.withPaired(fingerprint, func() error {
		view, ok := s.appRegistry.Tool(body.App, body.Tool)
		if !ok {
			validationStatus = http.StatusNotFound
			return errors.New("app or tool is not registered")
		}
		if view.Tool.SideEffects == "destructive" {
			validationStatus = http.StatusBadRequest
			return errors.New("destructive tools cannot be exported to peers")
		}
		return s.appBus.SetPeerExport(principal, body.App, body.Tool, *body.Allowed)
	})
	if !paired {
		jsonErr(w, "peer is not paired", http.StatusNotFound)
		return
	}
	if err != nil {
		if validationStatus == 0 {
			validationStatus = http.StatusInternalServerError
		}
		jsonErr(w, err.Error(), validationStatus)
		return
	}
	state := s.appBus.Grants().PeerExportState(principal, body.App, body.Tool)
	s.publishBusGrantChanged(map[string]interface{}{
		"principal": principal, "fingerprint": fingerprint,
		"app": body.App, "tool": body.Tool, "allowed": *body.Allowed, "state": state,
	})
	jsonOK(w, map[string]interface{}{"ok": true, "state": state})
}

func (s *Server) callRemoteApp(ctx context.Context, principal, peerAlias, app, tool string, args map[string]interface{}, meta appbus.CallMeta) appbus.CallResponse {
	if s.identity == nil {
		return peerFailure("node_key_unavailable", nodeKeyUnavailableMessage, false)
	}
	peer, ok := s.resolveTrustedPeer(peerAlias)
	if !ok || len(peer.URLs) == 0 {
		return peerFailure("peer_unreachable", "paired peer is unknown or has no reachable URL", false)
	}
	endpoint, endpointErr := resolvePeerAPIEndpoint(ctx, peer.URLs[0], peerBusPath)
	if endpointErr != nil {
		return peerFailure("peer_unreachable", endpointErr.Error(), false)
	}
	// Both directions sign over the path this endpoint actually carries: the
	// receiver signs and verifies r.URL.Path, which keeps whatever prefix the
	// peer is published behind, so the bare route constant would only match a
	// peer served at the root.
	path, err := urlPath(endpoint)
	if err != nil {
		return peerFailure("peer_unreachable", "paired peer URL is not a valid endpoint: "+err.Error(), false)
	}
	fromApp := "agent"
	if strings.HasPrefix(principal, "app:") {
		fromApp = strings.TrimPrefix(principal, "app:")
	}
	meta.CallDepth++
	body, _ := json.Marshal(peerBusRequest{
		FromApp: fromApp,
		Call:    appbus.CallRequest{To: app, Tool: tool, Args: args, Meta: meta},
	})
	var reqCtx context.Context
	var cancel context.CancelFunc
	client := &http.Client{Timeout: 16 * time.Second, CheckRedirect: rejectPeerRedirect}
	if app == "providers" && (tool == "agent" || tool == "infer") {
		// The signed receiver still enforces pairing, export grants and its
		// provider limits. Bound connection setup, not a valid inference wait.
		reqCtx, cancel = context.WithCancel(ctx)
		client = &http.Client{Transport: inference.ProviderTransport(), CheckRedirect: rejectPeerRedirect}
	} else {
		reqCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
	}
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return peerFailure("internal", err.Error(), true)
	}
	req.Header.Set("Content-Type", "application/json")
	pub, timestamp, signature := s.identity.SignBody(path, body, time.Now())
	req.Header.Set(qsign.HeaderPubkey, pub)
	req.Header.Set(qsign.HeaderTimestamp, timestamp)
	req.Header.Set(qsign.HeaderSignature, signature)
	response, err := client.Do(req)
	if err != nil {
		return peerFailure("peer_unreachable", "peer request failed: "+err.Error(), false)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, appbus.MaxResultBytes+1))
	if err != nil || len(raw) > appbus.MaxResultBytes {
		return peerFailure("transport_error", "peer response could not be read within limits", true)
	}
	if response.Header.Get(qsign.HeaderPubkey) != peer.Pubkey {
		// A rejected or proxy-rewritten request answers unsigned, so name the
		// status and the signed path: they are what tells an operator that the
		// peer's URL prefix never reached the receiver.
		return peerFailure("denied", "peer response signer differs from the paired key (HTTP "+
			response.Status+", signed path "+path+")", false)
	}
	if _, err := qsign.VerifyBody(peer.Pubkey, path,
		response.Header.Get(qsign.HeaderTimestamp), response.Header.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		return peerFailure("denied", "peer response signature is invalid: "+err.Error(), false)
	}
	var result appbus.CallResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return peerFailure("transport_error", "peer returned malformed JSON", true)
	}
	return result
}

func (s *Server) handlePeerBusCall(w http.ResponseWriter, r *http.Request) {
	if s.nodeKeyUnavailable(w) {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appbus.MaxArgsBytes+(32<<10)))
	if err != nil {
		jsonErr(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	fingerprint, ok := s.verifyPairedPeerRequest(w, r, raw)
	if !ok {
		return
	}
	var incoming peerBusRequest
	if err := json.Unmarshal(raw, &incoming); err != nil {
		jsonErr(w, "invalid peer call: "+err.Error(), http.StatusBadRequest)
		return
	}
	if incoming.FromApp != "agent" && !moduleNameRe.MatchString(incoming.FromApp) {
		jsonErr(w, "invalid remote caller app", http.StatusBadRequest)
		return
	}
	incoming.Call.To = strings.TrimPrefix(incoming.Call.To, "app:")
	principal := "peer:" + fingerprint + "/app:" + incoming.FromApp
	result := s.appBus.Call(r.Context(), principal, incoming.Call)
	responseBody, _ := json.Marshal(result)
	responsePub, responseTime, responseSignature := s.identity.SignBody(signedAPIPath(r), responseBody, time.Now())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(qsign.HeaderPubkey, responsePub)
	w.Header().Set(qsign.HeaderTimestamp, responseTime)
	w.Header().Set(qsign.HeaderSignature, responseSignature)
	_, _ = w.Write(responseBody)
}

func (s *Server) handlePeerBusRegistry(w http.ResponseWriter, r *http.Request) {
	if s.appRegistry == nil || s.appBus == nil {
		http.NotFound(w, r)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		jsonErr(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	fingerprint, ok := s.verifyPairedPeerRequest(w, r, raw)
	if !ok {
		return
	}
	var incoming peerBusRegistryRequest
	if json.Unmarshal(raw, &incoming) != nil ||
		incoming.FromApp != "agent" && !moduleNameRe.MatchString(incoming.FromApp) {
		jsonErr(w, "invalid remote caller app", http.StatusBadRequest)
		return
	}
	principal := "peer:" + fingerprint + "/app:" + incoming.FromApp
	apps := make([]appbus.App, 0)
	for _, app := range s.appRegistry.List() {
		if app.API == nil {
			continue
		}
		filtered := *app.API.Current()
		filtered.Tools = nil
		// mdx/1 Skills are local orchestration in the first runtime. Exporting
		// them to a peer needs a separate aggregate-grant UX, so never leak
		// their declarations through the physical-tool grant filter.
		filtered.Skills = nil
		for _, tool := range app.API.Tools {
			if s.appBus.Grants().Allowed(principal, app.Name, tool.Name) ||
				s.appBus.Grants().Allowed("peer:"+fingerprint, app.Name, tool.Name) {
				filtered.Tools = append(filtered.Tools, tool)
			}
		}
		if len(filtered.Tools) == 0 {
			continue
		}
		app.API = appcontract.NewContracts(&filtered)
		app.SkillCard = ""
		apps = append(apps, app)
	}
	s.writeSignedPeerResponse(w, signedAPIPath(r), map[string]interface{}{
		"revision": s.appRegistry.Revision(), "apps": registryApps(r, apps),
	})
}

func (s *Server) verifyPairedPeerRequest(w http.ResponseWriter, r *http.Request, raw []byte) (string, bool) {
	pub := r.Header.Get(qsign.HeaderPubkey)
	verified, err := qsign.VerifyBody(pub, signedAPIPath(r),
		r.Header.Get(qsign.HeaderTimestamp), r.Header.Get(qsign.HeaderSignature), raw, time.Now())
	if err != nil {
		jsonErr(w, "invalid peer signature: "+err.Error(), http.StatusUnauthorized)
		return "", false
	}
	fingerprint := qsign.Fingerprint(verified)
	if !s.peers.trusted(fingerprint, pub) {
		jsonErr(w, "peer is not paired", http.StatusForbidden)
		return "", false
	}
	return fingerprint, true
}

func (s *Server) writeSignedPeerResponse(w http.ResponseWriter, path string, value interface{}) {
	if s.nodeKeyUnavailable(w) {
		return
	}
	body, _ := json.Marshal(value)
	pub, timestamp, signature := s.identity.SignBody(path, body, time.Now())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(qsign.HeaderPubkey, pub)
	w.Header().Set(qsign.HeaderTimestamp, timestamp)
	w.Header().Set(qsign.HeaderSignature, signature)
	_, _ = w.Write(body)
}

func (s *Server) listRemoteApps(ctx context.Context) []remoteApp {
	out := []remoteApp{}
	for _, peer := range s.peers.list() {
		if len(peer.URLs) == 0 {
			continue
		}
		body, _ := json.Marshal(peerBusRegistryRequest{FromApp: "agent"})
		raw, ok := s.callSignedPeerEndpoint(ctx, peer, peerBusRegistryPath, body, 1<<20)
		if !ok {
			continue
		}
		var response struct {
			Apps []appbus.App `json:"apps"`
		}
		if json.Unmarshal(raw, &response) != nil {
			continue
		}
		alias := peer.Name
		if alias == "" {
			alias = peer.Fingerprint
		}
		for _, app := range response.Apps {
			if app.API != nil {
				out = append(out, remoteApp{Peer: alias, App: app})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Peer+":"+out[i].App.Name < out[j].Peer+":"+out[j].App.Name
	})
	return out
}

func (s *Server) callSignedPeerEndpoint(ctx context.Context, peer trustedPeer, path string, body []byte, limit int64) ([]byte, bool) {
	if s.identity == nil {
		return nil, false
	}
	endpoint, endpointErr := resolvePeerAPIEndpoint(ctx, peer.URLs[0], path)
	if endpointErr != nil {
		return nil, false
	}
	// The receiver verifies r.URL.Path, so a peer published behind a path prefix
	// is signed over the prefixed path, not the bare route.
	signedPath, err := urlPath(endpoint)
	if err != nil {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	pub, timestamp, signature := s.identity.SignBody(signedPath, body, time.Now())
	req.Header.Set(qsign.HeaderPubkey, pub)
	req.Header.Set(qsign.HeaderTimestamp, timestamp)
	req.Header.Set(qsign.HeaderSignature, signature)
	response, err := (&http.Client{Timeout: 6 * time.Second, CheckRedirect: rejectPeerRedirect}).Do(req)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 ||
		response.Header.Get(qsign.HeaderPubkey) != peer.Pubkey {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, false
	}
	if _, err := qsign.VerifyBody(peer.Pubkey, signedPath,
		response.Header.Get(qsign.HeaderTimestamp), response.Header.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		return nil, false
	}
	return raw, true
}

func (s *Server) resolveTrustedPeer(alias string) (trustedPeer, bool) {
	alias = strings.TrimSpace(alias)
	for _, peer := range s.peers.list() {
		if strings.EqualFold(peer.Name, alias) || peer.Fingerprint == alias {
			return peer, true
		}
	}
	return trustedPeer{}, false
}

func peerFailure(code, message string, retryable bool) appbus.CallResponse {
	return appbus.CallResponse{Error: &appbus.CallError{
		Code: code, Message: message, Retryable: retryable,
		Hint: "verify peer pairing, exposure grant and network reachability",
	}}
}
