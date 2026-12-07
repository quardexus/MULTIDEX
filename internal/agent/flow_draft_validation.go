// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"unicode/utf8"

	floweditor "github.com/quardexus/multidex/flow-editor"
)

const maxFlowDraftBytes = 1 << 20

var flowNodeID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`)

type flowDraftPort struct {
	ID    string          `json:"id"`
	Type  json.RawMessage `json:"t"`
	Multi bool            `json:"multi,omitempty"`
}

type flowDraftParam struct {
	Key     string   `json:"k"`
	Kind    string   `json:"kind"`
	Options []string `json:"opts,omitempty"`
}

type flowDraftNodeContract struct {
	ID      string           `json:"id"`
	Inputs  []flowDraftPort  `json:"ins"`
	Outputs []flowDraftPort  `json:"outs"`
	Params  []flowDraftParam `json:"params"`
	HasSub  bool             `json:"hasSub,omitempty"`
}

type flowDraftNode struct {
	ID     string                     `json:"id"`
	Type   string                     `json:"type"`
	X      *float64                   `json:"x"`
	Y      *float64                   `json:"y"`
	Params map[string]json.RawMessage `json:"params"`
}

type flowDraftWire struct {
	From []string `json:"from"`
	To   []string `json:"to"`
}
type flowDraftGraph struct {
	Nodes []flowDraftNode `json:"nodes"`
	Wires []flowDraftWire `json:"wires"`
}
type flowDraftSubflow struct {
	Name  string          `json:"name"`
	Graph *flowDraftGraph `json:"graph"`
}
type flowDraftDocument struct {
	Version  int                         `json:"version"`
	Name     string                      `json:"name"`
	Policies json.RawMessage             `json:"policies,omitempty"`
	Graph    *flowDraftGraph             `json:"graph"`
	Subflows map[string]flowDraftSubflow `json:"subflows"`
}

type FlowDraftCounts struct {
	Nodes    int `json:"nodes"`
	Wires    int `json:"wires"`
	Subflows int `json:"subflows"`
}

func flowDraftContracts() (map[string]flowDraftNodeContract, error) {
	var source struct {
		Schema string `json:"schema"`
		Limits struct {
			Depth int `json:"max_depth"`
			Nodes int `json:"max_nodes"`
			Wires int `json:"max_wires"`
			Bytes int `json:"max_document_bytes"`
		} `json:"limits"`
		Types []flowDraftNodeContract `json:"types"`
	}
	if err := json.Unmarshal(floweditor.NodeContracts, &source); err != nil {
		return nil, err
	}
	if source.Schema != "mdx-flow-editor-nodes/1" || source.Limits.Depth != 8 || source.Limits.Nodes != 512 || source.Limits.Wires != 2048 || source.Limits.Bytes != maxFlowDraftBytes {
		return nil, fmt.Errorf("flow editor node contract bounds differ")
	}
	contracts := map[string]flowDraftNodeContract{}
	for _, node := range source.Types {
		if node.ID == "" || contracts[node.ID].ID != "" {
			return nil, fmt.Errorf("flow editor node contract identity differs")
		}
		contracts[node.ID] = node
	}
	return contracts, nil
}

func validFlowDraftString(value string, limit int) bool {
	return utf8.ValidString(value) && len(value) <= limit
}

func flowPortTypes(raw json.RawMessage) []string {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return []string{single}
	}
	var multiple []string
	_ = json.Unmarshal(raw, &multiple)
	return multiple
}

func findFlowPort(ports []flowDraftPort, id string) (flowDraftPort, bool) {
	for _, port := range ports {
		if port.ID == id {
			return port, true
		}
	}
	return flowDraftPort{}, false
}

func compatibleFlowPorts(input, output flowDraftPort) bool {
	for _, left := range flowPortTypes(input.Type) {
		for _, right := range flowPortTypes(output.Type) {
			if left == right {
				return true
			}
		}
	}
	return false
}

func validateFlowNodeParams(node flowDraftNode, contract flowDraftNodeContract) error {
	if node.Params == nil {
		return fmt.Errorf("flow node params must be an object")
	}
	for key, raw := range node.Params {
		var found *flowDraftParam
		for i := range contract.Params {
			if contract.Params[i].Key == key {
				found = &contract.Params[i]
				break
			}
		}
		if found == nil {
			return fmt.Errorf("flow node %s has unknown parameter %s", node.ID, key)
		}
		switch found.Kind {
		case "text", "textarea", "select":
			var value string
			if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil || !validFlowDraftString(value, 65536) {
				return fmt.Errorf("flow node %s has invalid text parameter", node.ID)
			}
			if found.Kind == "select" {
				valid := false
				for _, option := range found.Options {
					valid = valid || option == value
				}
				if !valid {
					return fmt.Errorf("flow node %s has an unknown parameter choice", node.ID)
				}
			}
		case "number":
			var value float64
			if bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &value) != nil || math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > 1e9 {
				return fmt.Errorf("flow node %s has invalid number parameter", node.ID)
			}
		default:
			return fmt.Errorf("unsupported flow node parameter contract")
		}
	}
	return nil
}

// ValidateFlowDraft checks the entire detached presentation document. It never
// changes runtime policy or repairs an invalid imported graph.
func ValidateFlowDraft(raw []byte) (FlowDraftCounts, error) {
	invalid := func(err error) (FlowDraftCounts, error) {
		return FlowDraftCounts{}, &Error{Code: "invalid", Detail: err.Error()}
	}
	if len(raw) == 0 || len(raw) > maxFlowDraftBytes || !utf8.Valid(raw) {
		return invalid(fmt.Errorf("flow draft exceeds its UTF-8 byte bounds"))
	}
	var document flowDraftDocument
	if err := decodeMemoryJSON(raw, &document); err != nil {
		return invalid(err)
	}
	var names struct {
		Name     *string `json:"name"`
		Subflows map[string]struct {
			Name *string `json:"name"`
		} `json:"subflows"`
	}
	if err := json.Unmarshal(raw, &names); err != nil || names.Name == nil {
		return invalid(fmt.Errorf("flow draft name must be a string"))
	}
	for _, sub := range names.Subflows {
		if sub.Name == nil {
			return invalid(fmt.Errorf("flow subtask name must be a string"))
		}
	}
	if document.Version != 1 || !validFlowDraftString(document.Name, 512) || document.Graph == nil || document.Subflows == nil {
		return invalid(fmt.Errorf("flow draft document shape differs"))
	}
	if len(document.Policies) > 0 && (len(document.Policies) > 65536 || document.Policies[0] != '{') {
		return invalid(fmt.Errorf("flow draft policies must be a bounded presentation object"))
	}
	contracts, err := flowDraftContracts()
	if err != nil {
		return FlowDraftCounts{}, &Error{Code: "storage", Detail: err.Error()}
	}
	seenNodes, seenSubflows := map[string]bool{}, map[string]bool{}
	counts := FlowDraftCounts{}
	var walk func(*flowDraftGraph, int, bool) error
	walk = func(graph *flowDraftGraph, depth int, nested bool) error {
		if graph == nil || graph.Nodes == nil || graph.Wires == nil || depth > 8 {
			return fmt.Errorf("flow graph shape or depth differs")
		}
		counts.Nodes += len(graph.Nodes)
		counts.Wires += len(graph.Wires)
		if counts.Nodes > 512 || counts.Wires > 2048 {
			return fmt.Errorf("flow graph exceeds aggregate bounds")
		}
		local := map[string]flowDraftNodeContract{}
		inputs, outputs := 0, 0
		for _, node := range graph.Nodes {
			contract, known := contracts[node.Type]
			if !flowNodeID.MatchString(node.ID) || seenNodes[node.ID] || !known || node.X == nil || node.Y == nil || math.Abs(*node.X) > 1e6 || math.Abs(*node.Y) > 1e6 {
				return fmt.Errorf("flow node identity, type or coordinates differ")
			}
			seenNodes[node.ID] = true
			local[node.ID] = contract
			if err := validateFlowNodeParams(node, contract); err != nil {
				return err
			}
			if node.Type == "sub.input" {
				inputs++
			}
			if node.Type == "sub.output" {
				outputs++
			}
		}
		if nested && (inputs != 1 || outputs != 1) || !nested && (inputs != 0 || outputs != 0) {
			return fmt.Errorf("flow subtask boundary nodes differ")
		}
		seenWires, usedInputs := map[string]bool{}, map[string]bool{}
		for _, wire := range graph.Wires {
			if len(wire.From) != 2 || len(wire.To) != 2 || wire.From[0] == wire.To[0] {
				return fmt.Errorf("flow wire endpoint shape differs")
			}
			from, hasFrom := local[wire.From[0]]
			to, hasTo := local[wire.To[0]]
			output, hasOutput := findFlowPort(from.Outputs, wire.From[1])
			input, hasInput := findFlowPort(to.Inputs, wire.To[1])
			key := wire.From[0] + "/" + wire.From[1] + "/" + wire.To[0] + "/" + wire.To[1]
			inputKey := wire.To[0] + "/" + wire.To[1]
			if !hasFrom || !hasTo || !hasOutput || !hasInput || !compatibleFlowPorts(input, output) || seenWires[key] || !input.Multi && usedInputs[inputKey] {
				return fmt.Errorf("flow wire is unknown, duplicated or incompatible")
			}
			seenWires[key], usedInputs[inputKey] = true, true
		}
		for _, node := range graph.Nodes {
			if !local[node.ID].HasSub {
				continue
			}
			sub, found := document.Subflows[node.ID]
			if !found || seenSubflows[node.ID] || !validFlowDraftString(sub.Name, 512) {
				return fmt.Errorf("flow subtask ownership differs")
			}
			seenSubflows[node.ID] = true
			counts.Subflows++
			if err := walk(sub.Graph, depth+1, true); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(document.Graph, 0, false); err != nil {
		return invalid(err)
	}
	if len(seenSubflows) != len(document.Subflows) {
		return invalid(fmt.Errorf("flow draft contains an orphan subflow"))
	}
	return counts, nil
}
