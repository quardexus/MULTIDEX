// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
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
	answerPath := s.signPeerRequest(req, peer, path, body)
	response, err := client.Do(req)
	if err != nil {
		return peerFailure("peer_unreachable", "peer request failed: "+err.Error(), false)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, appbus.MaxResultBytes+1))
	if err != nil || len(raw) > appbus.MaxResultBytes {
		return peerFailure("transport_error", "peer response could not be read within limits", true)
	}
	if response.StatusCode == http.StatusUnauthorized {
		return peerFailure("denied", "the paired device refused the signature of this request (signed path "+path+
			"); both devices need the same version of Multidex", false)
	}
	if response.Header.Get(qsign.HeaderPubkey) != peer.Pubkey {
		// A rejected or proxy-rewritten request answers unsigned, so name the
		// status and the signed path: they are what tells an operator that the
		// peer's URL prefix never reached the receiver.
		return peerFailure("denied", "peer response signer differs from the paired key (HTTP "+
			response.Status+", signed path "+path+")", false)
	}
	if _, err := qsign.VerifyBody(peer.Pubkey, answerPath,
		response.Header.Get(qsign.HeaderTimestamp), response.Header.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		return peerFailure("denied", "peer response signature is invalid: "+err.Error(), false)
	}
	var result appbus.CallResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return peerFailure("transport_error", "peer returned malformed JSON", true)
	}
	return result
}

// signPeerRequest signs a request for one device and returns what its answer
// must be signed over.
func (s *Server) signPeerRequest(req *http.Request, peer trustedPeer, path string, body []byte) string {
	request := rand.Text()
	pub, timestamp, signature := s.identity.SignBody(qsign.CallPath(path, peer.Pubkey, request), body, time.Now())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(qsign.HeaderPubkey, pub)
	req.Header.Set(qsign.HeaderTimestamp, timestamp)
	req.Header.Set(qsign.HeaderSignature, signature)
	req.Header.Set(qsign.HeaderRequest, request)
	return qsign.AnswerPath(path, request)
}

// peerRequests remembers the signed requests of the last minutes, so that one
// of them is not carried out twice.
type peerRequests struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (p *peerRequests) first(request string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for old, at := range p.seen {
		if now.Sub(at) > 2*qsign.MaxClockSkew {
			delete(p.seen, old)
		}
	}
	if _, again := p.seen[request]; again {
		return false
	}
	if p.seen == nil {
		p.seen = map[string]time.Time{}
	}
	p.seen[request] = now
	return true
}

func (s *Server) handlePeerBusCall(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appbus.MaxArgsBytes+(32<<10)))
	if err != nil {
		jsonErr(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	fingerprint, answerPath, ok := s.verifyPairedPeerRequest(w, r, raw)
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
	s.writeSignedPeerResponse(w, answerPath, s.appBus.Call(r.Context(), principal, incoming.Call))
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
	fingerprint, answerPath, ok := s.verifyPairedPeerRequest(w, r, raw)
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
	s.writeSignedPeerResponse(w, answerPath, map[string]interface{}{
		"revision": s.appRegistry.Revision(), "apps": registryApps(r, apps),
	})
}

// verifyPairedPeerRequest returns the paired sender and what the answer to this
// request is signed over.
func (s *Server) verifyPairedPeerRequest(w http.ResponseWriter, r *http.Request, raw []byte) (fingerprint, answerPath string, ok bool) {
	if s.nodeKeyUnavailable(w) {
		return "", "", false
	}
	pub, request, path := r.Header.Get(qsign.HeaderPubkey), r.Header.Get(qsign.HeaderRequest), signedAPIPath(r)
	if request == "" || len(request) > 64 {
		jsonErr(w, "invalid peer signature: the request has no id; both devices need the same version of Multidex", http.StatusUnauthorized)
		return "", "", false
	}
	verified, err := qsign.VerifyBody(pub, qsign.CallPath(path, s.identity.PublicString(), request),
		r.Header.Get(qsign.HeaderTimestamp), r.Header.Get(qsign.HeaderSignature), raw, time.Now())
	if err != nil {
		jsonErr(w, "invalid peer signature: "+err.Error(), http.StatusUnauthorized)
		return "", "", false
	}
	fingerprint = qsign.Fingerprint(verified)
	if !s.peers.trusted(fingerprint, pub) {
		jsonErr(w, "peer is not paired", http.StatusForbidden)
		return "", "", false
	}
	if !s.peerRequests.first(fingerprint+" "+request, time.Now()) {
		jsonErr(w, "this request was already received", http.StatusConflict)
		return "", "", false
	}
	return fingerprint, qsign.AnswerPath(path, request), true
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
