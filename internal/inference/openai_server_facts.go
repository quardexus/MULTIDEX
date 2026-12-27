// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// openAIWireShape is the form of request one server accepts for one model.
type openAIWireShape struct {
	systemAsUser  bool // its chat template refuses a system message
	noSampling    bool // the model refuses temperature, top_p and seed
	completionCap bool // the limit is called max_completion_tokens
}

// openAIServerFacts is what earlier calls learned about one address, key and
// model. Calls share it: each of them gets a provider of its own.
type openAIServerFacts struct {
	mu             sync.Mutex
	wire           openAIWireShape
	nativeMetadata lmStudioMetadataCache

	counted   [sha256.Size]byte // the prompt LM Studio counted last
	count     *lmStudioContextCheck
	countedAt time.Time
}

func (f *openAIServerFacts) shape() openAIWireShape {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wire
}

func (f *openAIServerFacts) learned(wire openAIWireShape) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wire = wire
}

// contextCheck returns the count of the same prompt: an agent step looks at its
// size first and sends it right after.
func (f *openAIServerFacts) contextCheck(prompt [sha256.Size]byte) *lmStudioContextCheck {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count == nil || f.counted != prompt || time.Since(f.countedAt) > lmStudioMetadataTTL {
		return nil
	}
	return f.count
}

func (f *openAIServerFacts) rememberCheck(prompt [sha256.Size]byte, count *lmStudioContextCheck) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counted, f.count, f.countedAt = prompt, count, time.Now()
}

// openAIFactsCache holds the facts of the servers used lately.
type openAIFactsCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]*openAIServerFacts
	order   [][sha256.Size]byte
}

const openAIFactsLimit = 64

func (c *openAIFactsCache) of(cfg ProviderConfig) *openAIServerFacts {
	raw, _ := json.Marshal([]any{cfg.BaseURL, cfg.APIKey, cfg.ExtraHeaders, cfg.Model})
	key := sha256.Sum256(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	if facts := c.entries[key]; facts != nil {
		return facts
	}
	if c.entries == nil {
		c.entries = map[[sha256.Size]byte]*openAIServerFacts{}
	}
	if len(c.order) >= openAIFactsLimit {
		delete(c.entries, c.order[0])
		c.order = slices.Delete(c.order, 0, 1)
	}
	facts := &openAIServerFacts{}
	c.entries[key], c.order = facts, append(c.order, key)
	return facts
}

// openAIModelShape is what OpenAI documents for its own endpoint.
func openAIModelShape(cfg ProviderConfig, effort string) openAIWireShape {
	if openAIEffortDialect(cfg.BaseURL) != "openai" {
		return openAIWireShape{}
	}
	reasons := strings.HasPrefix(cfg.Model, "gpt-5") || strings.HasPrefix(cfg.Model, "gpt-6") ||
		slices.ContainsFunc([]string{"o1", "o3", "o4"}, func(family string) bool { return modelFamily(cfg.Model, family) })
	return openAIWireShape{completionCap: true, noSampling: reasons && effort != "none"}
}

// accepting returns the shape to try after a refusal that names what the server
// does not take. Such a refusal comes before any generation.
func (s openAIWireShape) accepting(status int, body []byte, systemMovable bool) (openAIWireShape, bool) {
	next := s
	if systemMovable && isSystemPlacementParserError(body) {
		next.systemAsUser = true
	}
	var refusal struct {
		Error struct {
			Param string `json:"param"`
			Code  string `json:"code"`
		} `json:"error"`
	}
	if status == http.StatusBadRequest && json.Unmarshal(body, &refusal) == nil &&
		(refusal.Error.Code == "unsupported_parameter" || refusal.Error.Code == "unsupported_value") {
		switch refusal.Error.Param {
		case "temperature", "top_p", "seed":
			next.noSampling = true
		case "max_tokens":
			next.completionCap = true
		}
	}
	return next, next != s
}

func (s openAIWireShape) apply(payload map[string]interface{}) {
	if limit, exists := payload["max_tokens"]; exists && s.completionCap {
		payload["max_completion_tokens"] = limit
		delete(payload, "max_tokens")
	}
	if s.noSampling {
		delete(payload, "temperature")
		delete(payload, "top_p")
		delete(payload, "seed")
	}
}
