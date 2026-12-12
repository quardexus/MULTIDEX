// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"unicode"
)

const (
	modelLoopRepeats         = 3
	maxLoopPeriodTokens      = 8192
	maxLoopDetectorTokens    = modelLoopRepeats*maxLoopPeriodTokens + 32
	maxLoopCredibilityWork   = 4 * maxLoopPeriodTokens
	maxLoopWordRunes         = 16_384
	loopCheckFullScanTokens  = 512
	loopCheckStride          = 32
	minLoopCycleDisplayRunes = 16
	loopHashBase             = uint64(0x9e3779b185ebca87)

	// Degenerate cycles — a few distinct tokens looping ("12 22 12 22…",
	// endless dashes, "]}}]}}…") — never pass the ≥3-distinct-words credibility gate of
	// the semantic level, so they get their own strict-period tracker. Both
	// bounds must hold before a trip: enough completed copies to rule out a
	// stutter, and enough visible mass to rule out legitimate short runs —
	// separator rules, ellipses, small zero-filled literals. A model that
	// legitimately needs half a kilobyte of one repeating pair is effectively
	// unheard of; a looping one produces it within seconds.
	degenerateLoopMinRepeats = 24
	degenerateLoopMinRunes   = 512
	// Periods from 3 up to this count only cycles without words, such as an endless "]}}".
	degenerateLoopMaxPeriod = 16
)

type modelLoop struct {
	PeriodTokens int
}

// semanticLoopDetector tokenizes incrementally so provider delta boundaries
// cannot hide a cycle. Case and whitespace are ignored, while identifiers and
// punctuation remain distinct. Every possible suffix period up to the bounded
// safety tail is considered; the period is not hard-coded to a line or phrase
// length. A cycle trips only after exactly modelLoopRepeats completed copies.
type semanticLoopDetector struct {
	tokens      []string
	hashPrefix  []uint64
	hashPowers  []uint64
	tokenCounts map[string]int
	word        []rune
	loop        *modelLoop

	// A letter/digit run is not tokenized until a separator arrives. Track an
	// identical-rune suffix independently so an endless unbroken literal (the
	// live failure was 16K consecutive zeroes) cannot hide in word until EOF.
	wordRune  rune
	wordRunes int

	// Strict-period suffix lengths for the degenerate level. runTokens[p-1]
	// is the length (in tokens) of the current suffix satisfying
	// token[i] == token[i-p]; runRunes carries its display mass. Independent
	// of the bounded token window, so a rebuild never resets them.
	seenTokens  int
	recentTok   [degenerateLoopMaxPeriod]string
	recentRunes [degenerateLoopMaxPeriod]int
	runTokens   [degenerateLoopMaxPeriod]int
	runRunes    [degenerateLoopMaxPeriod]int
}

func (d *semanticLoopDetector) Write(text string) *modelLoop {
	if d.loop != nil {
		copy := *d.loop
		return &copy
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			folded := unicode.ToLower(r)
			if folded == d.wordRune {
				d.wordRunes++
			} else {
				d.wordRune = folded
				d.wordRunes = 1
			}
			if d.wordRunes >= degenerateLoopMinRunes {
				d.loop = &modelLoop{PeriodTokens: 1}
				copy := *d.loop
				return &copy
			}
			if len(d.word) < maxLoopWordRunes {
				d.word = append(d.word, unicode.ToLower(r))
			}
			continue
		}
		d.wordRune = 0
		d.wordRunes = 0
		if found := d.flushWord(); found != nil {
			return found
		}
		if !unicode.IsSpace(r) {
			if found := d.appendToken(string(r)); found != nil {
				return found
			}
		}
	}
	return nil
}

func (d *semanticLoopDetector) Finish() *modelLoop {
	if d.loop != nil {
		copy := *d.loop
		return &copy
	}
	if found := d.flushWord(); found != nil {
		return found
	}
	return d.detectLoop()
}

func (d *semanticLoopDetector) flushWord() *modelLoop {
	if len(d.word) == 0 {
		return nil
	}
	word := string(d.word)
	d.word = d.word[:0]
	return d.appendToken(word)
}

// observeDegenerate maintains the strict-period suffix counters and trips on
// vocabulary-poor cycles the semantic level deliberately ignores. A cycle also
// satisfies the recurrences of its multiples, so the tightest period trips
// first. O(degenerateLoopMaxPeriod) per token.
func (d *semanticLoopDetector) observeDegenerate(token string) *modelLoop {
	runes := len([]rune(token))
	for period := 1; period <= degenerateLoopMaxPeriod; period++ {
		if d.seenTokens >= period && token == d.recentTok[(d.seenTokens-period)%degenerateLoopMaxPeriod] {
			d.runTokens[period-1]++
			d.runRunes[period-1] += runes
			continue
		}
		// The newest period tokens are trivially periodic; the run restarts there.
		tail := min(d.seenTokens, period-1)
		d.runTokens[period-1] = tail + 1
		d.runRunes[period-1] = runes
		for back := 1; back <= tail; back++ {
			d.runRunes[period-1] += d.recentRunes[(d.seenTokens-back)%degenerateLoopMaxPeriod]
		}
	}
	d.recentTok[d.seenTokens%degenerateLoopMaxPeriod] = token
	d.recentRunes[d.seenTokens%degenerateLoopMaxPeriod] = runes
	d.seenTokens++
	for period := 1; period <= degenerateLoopMaxPeriod; period++ {
		if d.runTokens[period-1] >= period*degenerateLoopMinRepeats && d.runRunes[period-1] >= degenerateLoopMinRunes && (period <= 2 || d.wordlessCycle(period)) {
			d.loop = &modelLoop{PeriodTokens: period}
			copy := *d.loop
			return &copy
		}
	}
	return nil
}

func (d *semanticLoopDetector) wordlessCycle(period int) bool {
	for back := 1; back <= period; back++ {
		if tokenHasLetterOrDigit(d.recentTok[(d.seenTokens-back)%degenerateLoopMaxPeriod]) {
			return false
		}
	}
	return true
}

func (d *semanticLoopDetector) appendToken(token string) *modelLoop {
	if found := d.observeDegenerate(token); found != nil {
		return found
	}
	d.tokens = append(d.tokens, token)
	if d.tokenCounts == nil {
		d.tokenCounts = map[string]int{}
	}
	d.tokenCounts[token]++
	if len(d.tokens) > maxLoopDetectorTokens {
		outside := d.tokens[len(d.tokens)-maxLoopDetectorTokens-1]
		d.tokenCounts[outside]--
		if d.tokenCounts[outside] == 0 {
			delete(d.tokenCounts, outside)
		}
	}
	if len(d.hashPrefix) == 0 {
		d.hashPrefix = []uint64{0}
		d.hashPowers = []uint64{1}
	}
	d.hashPrefix = append(d.hashPrefix, d.hashPrefix[len(d.hashPrefix)-1]*loopHashBase+semanticTokenHash(token))
	d.hashPowers = append(d.hashPowers, d.hashPowers[len(d.hashPowers)-1]*loopHashBase)
	// Rebuild only after an entire extra detector window accumulates. Copying
	// the 24K-token tail on every delta would itself become a denial of service.
	if len(d.tokens) > 2*maxLoopDetectorTokens {
		d.tokens = append([]string(nil), d.tokens[len(d.tokens)-maxLoopDetectorTokens:]...)
		d.rebuildHashes()
	}
	if len(d.tokenCounts) < 3 || (len(d.tokens) > loopCheckFullScanTokens && len(d.tokens)%loopCheckStride != 0 && token != "." && token != "!" && token != "?") {
		return nil
	}
	return d.detectLoop()
}

func (d *semanticLoopDetector) detectLoop() *modelLoop {
	if d.loop != nil || len(d.tokenCounts) < 3 {
		return d.loop
	}
	if found, ok := d.repeatedSuffix(modelLoopRepeats); ok {
		d.loop = &found
		copy := found
		return &copy
	}
	return nil
}

func (d *semanticLoopDetector) repeatedSuffix(repeats int) (modelLoop, bool) {
	tokens := d.tokens
	if repeats < 2 || len(tokens) < repeats {
		return modelLoop{}, false
	}
	windowStart := len(tokens) - maxLoopDetectorTokens
	if windowStart < 0 {
		windowStart = 0
	}
	maxPeriod := len(tokens) / repeats
	if maxPeriod > maxLoopPeriodTokens {
		maxPeriod = maxLoopPeriodTokens
	}
	end := len(tokens)
	credibilityWork := 0
	for period := 3; period <= maxPeriod; period++ {
		start := end - repeats*period
		if start < windowStart {
			continue
		}
		// Nearly every candidate is rejected by its final token, avoiding a
		// rolling-hash calculation during ordinary generation.
		last := tokens[end-1]
		if tokens[end-period-1] != last || tokens[end-2*period-1] != last {
			continue
		}
		expectedHash := d.rangeHash(start, start+period)
		matches := true
		for copyIndex := 1; copyIndex < repeats; copyIndex++ {
			if d.rangeHash(start+copyIndex*period, start+(copyIndex+1)*period) != expectedHash {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		credible, work := credibleLoopCycleBounded(tokens[start:start+period], maxLoopCredibilityWork-credibilityWork)
		credibilityWork += work
		// The hash is only a fast candidate filter. Exact equality keeps a
		// collision from ever becoming a false emergency stop.
		if !credible {
			if credibilityWork >= maxLoopCredibilityWork {
				return modelLoop{}, false
			}
			continue
		}
		if !equalRepeatedTokenBlocks(tokens[start:end], period, repeats) {
			continue
		}
		// A punctuation-heavy cycle — markup, a CSS rule, a repeated call —
		// is ordinary generated code, not an attractor. Three copies of
		// `<span class="dot"></span>` are a legitimate row of dots; demand
		// that such a cycle first accumulate the same visible mass a
		// degenerate loop must, so an honest build is never quarantined.
		if need := requiredCycleRepeats(tokens[start : start+period]); need > repeats {
			wide := end - need*period
			if wide < windowStart || !equalRepeatedTokenBlocks(tokens[wide:end], period, need) {
				continue
			}
		}
		return modelLoop{PeriodTokens: period}, true
	}
	return modelLoop{}, false
}

func (d *semanticLoopDetector) rebuildHashes() {
	d.hashPrefix = make([]uint64, 1, len(d.tokens)+1)
	d.hashPowers = make([]uint64, 1, len(d.tokens)+1)
	d.hashPowers[0] = 1
	d.tokenCounts = map[string]int{}
	countFrom := len(d.tokens) - maxLoopDetectorTokens
	if countFrom < 0 {
		countFrom = 0
	}
	for index, token := range d.tokens {
		d.hashPrefix = append(d.hashPrefix, d.hashPrefix[len(d.hashPrefix)-1]*loopHashBase+semanticTokenHash(token))
		d.hashPowers = append(d.hashPowers, d.hashPowers[len(d.hashPowers)-1]*loopHashBase)
		if index >= countFrom {
			d.tokenCounts[token]++
		}
	}
}

func (d *semanticLoopDetector) rangeHash(start, end int) uint64 {
	return d.hashPrefix[end] - d.hashPrefix[start]*d.hashPowers[end-start]
}

func semanticTokenHash(token string) uint64 {
	const (
		offset = uint64(1469598103934665603)
		prime  = uint64(1099511628211)
	)
	hash := offset
	for index := 0; index < len(token); index++ {
		hash ^= uint64(token[index])
		hash *= prime
	}
	return hash
}

func equalRepeatedTokenBlocks(tokens []string, period, repeats int) bool {
	if len(tokens) != period*repeats {
		return false
	}
	for offset := 0; offset < period; offset++ {
		for copyIndex := 1; copyIndex < repeats; copyIndex++ {
			if tokens[offset] != tokens[copyIndex*period+offset] {
				return false
			}
		}
	}
	return true
}

// markupLoopMinRunes is the visible mass a punctuation-heavy cycle must reach
// before it counts as a loop: the same bar the degenerate level uses.
const markupLoopMinRunes = degenerateLoopMinRunes

// cycleWordHeavy reports prose-shaped cycles — mostly word tokens. Those keep
// the ordinary three-repeat threshold; markup-shaped cycles do not.
func cycleWordHeavy(cycle []string) bool {
	words := 0
	for _, token := range cycle {
		if tokenHasLetterOrDigit(token) {
			words++
		}
	}
	return words*2 > len(cycle)
}

// requiredCycleRepeats returns how many copies of this cycle make a loop.
func requiredCycleRepeats(cycle []string) int {
	if cycleWordHeavy(cycle) {
		return modelLoopRepeats
	}
	display := 0
	for _, token := range cycle {
		if display > 0 {
			display++
		}
		display += len([]rune(token))
	}
	if display <= 0 {
		return modelLoopRepeats
	}
	need := (markupLoopMinRunes + display - 1) / display
	if need < modelLoopRepeats {
		need = modelLoopRepeats
	}
	return need
}

func credibleLoopCycleBounded(tokens []string, budget int) (bool, int) {
	if len(tokens) == 0 || budget <= 0 {
		return false, 0
	}
	words := map[string]struct{}{}
	displayRunes := 0
	work := 0
	for _, token := range tokens {
		if work >= budget {
			return false, work
		}
		work++
		if displayRunes > 0 {
			displayRunes++
		}
		displayRunes += len([]rune(token))
		if tokenHasLetterOrDigit(token) {
			words[token] = struct{}{}
		}
		if len(words) >= 3 && displayRunes >= minLoopCycleDisplayRunes {
			return true, work
		}
	}
	return false, work
}

func tokenHasLetterOrDigit(token string) bool {
	for _, r := range token {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
