// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/dexus/plexus"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/inference"
)

// Where a rule lets a model run.
const (
	plexusHere    = "here"    // on this device
	plexusContour = "contour" // on the owner's devices
	plexusCloud   = "cloud"   // outside
	plexusAuto    = "auto"

	placeLocal = "local"
	placeCloud = "cloud"
)

const plexusToolModels = "plexus.models" // models behind one provider of the device

// plexusOffers are the models of this device and of the others. The layer asks
// for a route under its own lock, so everything is answered from memory.
type plexusOffers struct {
	layer  *plexusLayer
	source func() agentCatalogSource // tests look at no installed agents
	mu     sync.Mutex
	own    []plexus.Model
	others []deviceModel
}

type deviceModel struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Device  string        `json:"device"`
	Online  bool          `json:"online"`
	Model   plexus.Model  `json:"model"`
	contour string        // guarded with the list
	node    plexus.NodeID // guarded with the list
}

func plexusModelID(contour string, node plexus.NodeID, route string) string {
	return "device:" + contour[:min(len(contour), 8)] + "." + node.Short() + ":" + route
}

func (s *Server) agentCatalogSource() agentCatalogSource {
	return agentCatalogSource{providers: func() []inference.ProviderConfig { return s.providers.Store().Load().Providers },
		cli: inference.CLIAgentsSnapshot, local: inference.ProbeLocalServers, builtin: inference.BuiltinCombinedStatus, models: s.providers.DescribeModels}
}

// refresh looks at the models of this device and returns what it offers.
func (o *plexusOffers) refresh(ctx context.Context, node *plexus.Node) []plexus.Model {
	source, own := o.source(), []plexus.Model{}
	types := map[string]string{}
	for _, p := range source.providers() {
		types["api:"+p.ID] = p.Type
	}
	for _, kind := range []string{"builtin", "local", "cli", "api"} {
		for _, entry := range source.entries(ctx, kind) {
			m := plexus.Model{Route: entry.ID, Name: entry.Name, Place: placeCloud, Tools: true}
			if entry.Model != "" {
				m.Name += " · " + entry.Model
			}
			switch kind {
			case "builtin", "local":
				m.Place = placeLocal
				if !entry.Available {
					continue // a server that is not running is no offer
				}
			case "api":
				m.Paid = types[entry.ID] != "ollama"
			}
			own = append(own, m)
		}
	}
	slices.SortFunc(own, func(a, b plexus.Model) int { return strings.Compare(a.Route, b.Route) })
	o.mu.Lock()
	o.own = own
	o.mu.Unlock()
	o.changed()
	acts := slices.ContainsFunc(node.Contours(), func(contour string) bool { return actsFor(node, contour) })
	return slices.DeleteFunc(slices.Clone(own), func(m plexus.Model) bool {
		return !inference.CanLend(m.Route) || inference.KeepsItsTools(m.Route) && !acts
	})
}

// actsFor reports whether this device carries out the orders of a contour.
func actsFor(node *plexus.Node, contour string) bool {
	if node == nil {
		return false
	}
	view, err := node.Overview(contour)
	return err == nil && view.Accept && slices.ContainsFunc(view.Nodes, func(d plexus.NodeView) bool {
		return d.Self && slices.Contains(d.Rights, plexus.RightExecute)
	})
}

// changed reads the offers of the other devices again.
func (o *plexusOffers) changed() {
	node := o.layer.s.dexus.Plexus()
	if node == nil {
		return
	}
	others := []deviceModel{}
	for _, contour := range node.Contours() {
		devices, err := node.Devices(contour)
		if err != nil {
			continue
		}
		for _, d := range devices {
			if d.Self || d.Passport == nil || !slices.Contains(d.Rights, plexus.RightCompute) {
				continue
			}
			for _, m := range d.Passport.Models {
				if inference.KeepsItsTools(m.Route) && !slices.Contains(d.Rights, plexus.RightExecute) {
					continue
				}
				others = append(others, deviceModel{ID: plexusModelID(contour, d.ID, m.Route), Name: m.Name, Device: d.Name, Online: d.Online && m.Off == "", Model: m, contour: contour, node: d.ID})
			}
		}
	}
	o.mu.Lock()
	o.others = others
	o.mu.Unlock()
}

// clear forgets the other devices when the layer stops.
func (o *plexusOffers) clear() {
	o.mu.Lock()
	o.others = nil
	o.mu.Unlock()
}

func (o *plexusOffers) list() []deviceModel {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.others)
}

func (o *plexusOffers) find(id string) (deviceModel, error) {
	for _, m := range o.list() {
		if m.ID == id {
			return m, nil
		}
	}
	return deviceModel{}, errors.New("that device or its model is not in any contour of this device any more")
}

// route picks the model for a piece of work, the best one that all rules allow.
func (o *plexusOffers) route(rules ...plexus.Rule) (agent.FallbackRoute, bool) {
	current, _ := o.layer.s.currentProviderRoute()
	o.mu.Lock()
	defer o.mu.Unlock()
	type option struct {
		route agent.FallbackRoute
		order [4]int
	}
	var options []option
	add := func(route agent.FallbackRoute, m plexus.Model, own, online bool) {
		if !online || m.Off != "" {
			return
		}
		wish := 0
		for _, rule := range rules {
			if rule.Private && m.Place != placeLocal || rule.Free && m.Paid ||
				rule.Where == plexusHere && !own || rule.Where == plexusContour && m.Place != placeLocal || rule.Where == plexusCloud && m.Place != placeCloud {
				return
			}
			if len(rule.Models) == 0 {
				continue
			}
			at := slices.IndexFunc(rule.Models, func(w string) bool {
				w = strings.ToLower(strings.TrimSpace(w))
				return w == strings.ToLower(m.Route) || w == strings.ToLower(route.Provider) || strings.Contains(strings.ToLower(m.Name), w)
			})
			if at < 0 {
				return
			}
			wish = wish*len(rule.Models) + at // the first rule matters most
		}
		rank := func(bad bool) int {
			if bad {
				return 1
			}
			return 0
		}
		options = append(options, option{route, [4]int{wish, rank(route.Provider != current.Provider), rank(!own), rank(m.Place != placeLocal)}})
	}
	for _, m := range o.own {
		route := agent.FallbackRoute{Provider: m.Route}
		if current.Provider == m.Route {
			route.Model, route.Effort = current.Model, current.Effort // what the owner uses in the chat
		}
		add(route, m, true, true)
	}
	for _, m := range o.others {
		add(agent.FallbackRoute{Provider: m.ID}, m.Model, false, m.Online)
	}
	if len(options) == 0 {
		return agent.FallbackRoute{}, false
	}
	best := slices.MinFunc(options, func(a, b option) int {
		return cmp.Or(slices.Compare(a.order[:], b.order[:]), strings.Compare(a.route.Provider, b.route.Provider))
	})
	return best.route, true
}

type plexusModelEvent struct {
	Delta     string `json:"d,omitempty"`
	Reasoning string `json:"r,omitempty"`
}

// CompleteOnDevice implements inference.DeviceModels.
func (o *plexusOffers) CompleteOnDevice(ctx context.Context, provider string, request inference.DeviceRequest, onDelta, onReasoning func(string)) (inference.Result, error) {
	target, err := o.find(provider)
	if err != nil {
		return inference.Result{}, err
	}
	node := o.layer.s.dexus.Plexus()
	if node == nil {
		return inference.Result{}, errors.New("Plexus is off")
	}
	request.ID, request.Provider = randomSessionID(), target.Model.Route
	raw, err := json.Marshal(request)
	if err != nil {
		return inference.Result{}, err
	}
	rest := ""
	raw, err = node.Infer(ctx, target.contour, target.node, raw, func(text string) {
		lines := strings.Split(rest+text, "\n")
		rest = lines[len(lines)-1]
		for _, line := range lines[:len(lines)-1] {
			var event plexusModelEvent
			if json.Unmarshal([]byte(line), &event) != nil {
				continue
			}
			if event.Reasoning != "" {
				onReasoning(event.Reasoning)
			}
			if event.Delta != "" {
				onDelta(event.Delta)
			}
		}
	})
	if err != nil {
		return inference.Result{}, fmt.Errorf("%s: %w", target.Device, err)
	}
	var result inference.Result
	return result, json.Unmarshal(raw, &result)
}

// DeviceCatalog implements inference.DeviceModels.
func (o *plexusOffers) DeviceCatalog(ctx context.Context, provider, model string) (inference.ProviderModelCatalog, error) {
	empty := inference.ProviderModelCatalog{Models: []string{}, SelectedModel: model, Effort: inference.ModelEffortOptions{Model: model, Source: "unknown", Options: []agentkit.EffortOption{}}}
	target, err := o.find(provider)
	if err != nil {
		return empty, err
	}
	node := o.layer.s.dexus.Plexus()
	if node == nil {
		return empty, errors.New("Plexus is off")
	}
	args, _ := json.Marshal(map[string]string{"provider": target.Model.Route, "model": model})
	raw, err := node.Read(ctx, target.contour, plexus.Action{Node: target.node, Call: plexus.Call{Tool: plexusToolModels, Args: args}})
	if err != nil {
		return empty, fmt.Errorf("%s: %w", target.Device, err)
	}
	catalog := empty
	return catalog, json.Unmarshal(raw, &catalog)
}

// models answers another device about one of the offered providers.
func (o *plexusOffers) models(ctx context.Context, by plexus.Caller, call plexus.Call) plexus.Outcome {
	var a struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal(call.Args, &a); err != nil {
		return plexus.Outcome{Error: err.Error()}
	}
	if !o.offered(by.Contour, a.Provider) {
		return plexus.Outcome{Error: "this device does not offer that model"}
	}
	catalog, err := o.layer.s.providers.DescribeModelsPreview(ctx, a.Provider, a.Model)
	if err != nil {
		return plexus.Outcome{Error: "the model list is not available on that device now"}
	}
	raw, err := json.Marshal(catalog)
	if err != nil {
		return plexus.Outcome{Error: err.Error()}
	}
	return plexus.Outcome{Result: raw}
}

func (o *plexusOffers) offered(contour, provider string) bool {
	if inference.KeepsItsTools(provider) && !actsFor(o.layer.s.dexus.Plexus(), contour) {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return inference.CanLend(provider) && slices.ContainsFunc(o.own, func(m plexus.Model) bool { return m.Route == provider && m.Off == "" })
}

// answer runs a model of this device for another one.
func (o *plexusOffers) answer(ctx context.Context, by plexus.Caller, raw json.RawMessage, emit func(string)) (json.RawMessage, error) {
	var request inference.DeviceRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	if !o.offered(by.Contour, request.Provider) {
		return nil, errors.New("this device does not offer that model now")
	}
	send := func(event plexusModelEvent) {
		if line, err := json.Marshal(event); err == nil {
			emit(string(line) + "\n")
		}
	}
	ask := inference.LentRequest(request)
	ask.OnDelta = func(text string) { send(plexusModelEvent{Delta: text}) }
	ask.OnReasoning = func(text string) { send(plexusModelEvent{Reasoning: text}) }
	result, err := o.layer.s.providers.Complete(ctx, ask)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
