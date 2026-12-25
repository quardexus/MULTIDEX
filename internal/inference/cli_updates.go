// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"log"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
)

const (
	// cliRedetectTimeout bounds one background re-probe; agentkit also gives
	// each version probe its own five-second budget.
	cliRedetectTimeout = 30 * time.Second
	// cliRedetectRetry spaces the attempts for an executable whose version
	// probe reported none: the first launch of a freshly written binary can
	// outrun that budget, and an update may still be replacing the file.
	cliRedetectRetry = 15 * time.Second
	// cliRedetectAttempts bounds those attempts for one executable.
	cliRedetectAttempts = 3
)

// cliBinaryStamps ties each agent's cached version to the executable it was
// probed from (path, size and modification time). Detection is cached for the
// whole process, but AGY updates itself by replacing its executable in place;
// without this the old version would keep keying model catalogs and selecting
// launch flags until Multidex restarts.
//
// A changed executable is probed again in the background, detached from the
// caller and at most one re-probe at a time; callers keep the cached snapshot
// meanwhile, as they did before re-detection existed. A stamp is committed only
// with a version its probe confirmed. A probe that reports none leaves the
// cached version in place and is retried; after cliRedetectAttempts the
// executable is accepted with the cached version marked unconfirmed. Model
// discovery keeps that version, since AgentKit describes AGY models only for a
// version it can parse, while a managed AGY turn treats it as unknown. When
// the cached version would refuse such a turn, it rechecks a changed
// executable first, waiting within its budget for the series' next attempt
// (Registry.recheckCLIVersion).
//
// The explicit environment refresh probes every agent again as the single
// re-probe (Registry.RefreshCLIAgents): it confirms the executables its probes
// covered, and re-arms the series of one it could not confirm.
type cliBinaryStamps struct {
	mu     sync.Mutex
	known  map[string]cliBinaryRecord
	failed map[string]cliRedetectFailure
	// running is closed when the re-probe in progress settles; nil while none runs.
	running chan struct{}
	// pending counts background re-probes, including the catalog prefetch
	// they start; only tests wait on it.
	pending sync.WaitGroup

	// Replaced only by tests.
	stat   func(string) (os.FileInfo, error)
	now    func() time.Time
	detect func(context.Context, agentkit.Definition) CLIAgent
	// sleep waits d on the clock above; false when ctx ends first.
	sleep func(ctx context.Context, d time.Duration) bool
}

type cliBinaryStamp struct {
	path    string
	size    int64
	modTime time.Time
}

// cliBinaryRecord is an executable with the version the snapshot holds for it.
// unconfirmed marks a version no probe of this executable reported. rearmed
// marks one an explicit refresh could not confirm either: a new series of
// re-probes settles it.
type cliBinaryRecord struct {
	stamp       cliBinaryStamp
	version     string
	unconfirmed bool
	rearmed     bool
}

type cliRedetectFailure struct {
	stamp    cliBinaryStamp
	attempts int
	retryAt  time.Time
}

func (b *cliBinaryStamps) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// due returns the detected agents to probe again, each with its current record
// (stamp plus the version the snapshot holds): an executable that changed, a
// cached version that no longer matches the one confirmed for it, such as an
// older detection written over a newer one, or a record an explicit refresh
// re-armed. A first sighting is the baseline unless its version is missing, an
// executable that cannot be read waits, and a failed re-probe waits for its
// retry time.
func (b *cliBinaryStamps) due(agents []CLIAgent) map[string]cliBinaryRecord {
	stat := b.stat
	if stat == nil {
		stat = os.Stat
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.known == nil {
		b.known = make(map[string]cliBinaryRecord)
	}
	now := b.clock()
	var due map[string]cliBinaryRecord
	for _, agent := range agents {
		if !agent.Detected || agent.Path == "" {
			continue
		}
		info, err := stat(agent.Path)
		if err != nil {
			continue
		}
		current := cliBinaryRecord{
			stamp:   cliBinaryStamp{path: agent.Path, size: info.Size(), modTime: info.ModTime()},
			version: agent.Version,
		}
		previous, seen := b.known[agent.ID]
		if !seen {
			current.rearmed = agent.versionMissing
			b.known[agent.ID], previous = current, current
		}
		if !previous.rearmed && previous.stamp == current.stamp && previous.version == current.version {
			continue
		}
		if failure, ok := b.failed[agent.ID]; ok && failure.stamp == current.stamp && now.Before(failure.retryAt) {
			continue
		}
		if due == nil {
			due = make(map[string]cliBinaryRecord)
		}
		due[agent.ID] = current
	}
	return due
}

// begin claims the single re-probe. It returns the channel closed when the
// re-probe in progress settles: the claimed one, or the one already running.
func (b *cliBinaryStamps) begin() (done <-chan struct{}, claimed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running != nil {
		return b.running, false
	}
	b.running = make(chan struct{})
	b.pending.Add(1)
	return b.running, true
}

// join is begin for a re-probe of one executable on demand: it joins the
// re-probe already running, or claims one for current. While that
// executable's failed series waits for its next attempt it does neither (done
// is nil) and reports when that attempt is due.
func (b *cliBinaryStamps) join(id string, current cliBinaryRecord) (done <-chan struct{}, claimed bool, retryAt time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running != nil {
		return b.running, false, time.Time{}
	}
	if failure, failed := b.failed[id]; failed && failure.stamp == current.stamp && b.clock().Before(failure.retryAt) {
		return nil, false, failure.retryAt
	}
	b.running = make(chan struct{})
	b.pending.Add(1)
	return b.running, true, time.Time{}
}

// hold claims the re-probe slot for a probe the caller runs itself, after the
// re-probe in progress settles; false when ctx ends first. release frees it.
func (b *cliBinaryStamps) hold(ctx context.Context) bool {
	for {
		b.mu.Lock()
		running := b.running
		if running == nil {
			b.running = make(chan struct{})
			b.mu.Unlock()
			return true
		}
		b.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return false
		}
	}
}

func (b *cliBinaryStamps) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releaseLocked()
}

// releaseLocked frees the re-probe slot; waiters then read the records
// committed before it.
func (b *cliBinaryStamps) releaseLocked() {
	if b.running != nil {
		close(b.running)
		b.running = nil
	}
}

// waitUntil waits for t on the stamps' clock, unless ctx ends first or would
// end before t; it reports whether t arrived.
func (b *cliBinaryStamps) waitUntil(ctx context.Context, t time.Time) bool {
	d := t.Sub(b.clock())
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		return false
	}
	if b.sleep != nil {
		return b.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// confirmedVersion reports the version recorded for agent's executable as it
// is now, "" for one no probe confirmed. ok is false when the executable
// changed since that version was recorded, the snapshot holds another version
// than the record (an older detection wrote it), or a refresh re-armed the
// record: only a probe settles which is right, and current is the record it
// starts from. An executable that cannot be read, or one with no record yet,
// keeps the snapshot's version, as re-detection does.
func (b *cliBinaryStamps) confirmedVersion(agent CLIAgent) (version string, ok bool, current cliBinaryRecord) {
	stat := b.stat
	if stat == nil {
		stat = os.Stat
	}
	info, err := stat(agent.Path)
	if err != nil {
		return agent.Version, true, cliBinaryRecord{}
	}
	current = cliBinaryRecord{
		stamp:   cliBinaryStamp{path: agent.Path, size: info.Size(), modTime: info.ModTime()},
		version: agent.Version,
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	recorded, seen := b.known[agent.ID]
	switch {
	case !seen:
		return agent.Version, true, current
	case recorded.rearmed, recorded.stamp != current.stamp, recorded.version != agent.Version:
		return "", false, current
	case recorded.unconfirmed:
		return "", true, current
	}
	return recorded.version, true, current
}

// redetect probes the due agents again under its own timeout, detached from
// the caller's cancellation, and settles their records.
func (b *cliBinaryStamps) redetect(ctx context.Context, due map[string]cliBinaryRecord) map[string]CLIAgent {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cliRedetectTimeout)
	defer cancel()
	detect := b.detect
	if detect == nil {
		detect = detectCLIAgent
	}
	confirmed := reprobeCLIAgents(ctx, slices.Sorted(maps.Keys(due)), detect)
	b.settle(due, confirmed)
	return confirmed
}

// settle commits the records whose re-probe confirmed a version and schedules
// another attempt for the rest; an executable out of attempts keeps the cached
// version, unconfirmed. It then releases the re-probe slot.
func (b *cliBinaryStamps) settle(due map[string]cliBinaryRecord, confirmed map[string]CLIAgent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed == nil {
		b.failed = make(map[string]cliRedetectFailure)
	}
	now := b.clock()
	for id, current := range due {
		if agent, ok := confirmed[id]; ok {
			b.known[id] = cliBinaryRecord{stamp: current.stamp, version: agent.Version}
			delete(b.failed, id)
			continue
		}
		failure := b.failed[id]
		if failure.stamp != current.stamp {
			failure = cliRedetectFailure{stamp: current.stamp}
		}
		failure.attempts++
		if failure.attempts < cliRedetectAttempts {
			failure.retryAt = now.Add(cliRedetectRetry)
			b.failed[id] = failure
			continue
		}
		b.known[id] = cliBinaryRecord{stamp: current.stamp, version: current.version, unconfirmed: true}
		delete(b.failed, id)
		log.Printf("CLI agent %s: no version after %d probes of its changed executable; model discovery keeps version %q, managed turns treat it as unknown", id, failure.attempts, current.version)
	}
	b.releaseLocked()
}

// refreshed settles the records an explicit detection probed, given the
// snapshot before it and the stamps its executables had then, and returns
// the agents as the snapshot is to hold them. An executable whose stamp is
// the same before and after the detection is the one its probe ran:
//   - a version that probe reported confirms the record, as a re-probe does;
//   - a probe that reported none (it timed out, or the request ended) keeps
//     the version the snapshot held for that path, so discovery keeps a
//     parsable version, and a record that version already confirms stays.
//
// Every other record of a detected executable is re-armed: a new series of
// re-probes settles it at once, without waiting for a failed series' retry.
// agy reports whether the AGY record was newly confirmed.
func (b *cliBinaryStamps) refreshed(detected []CLIAgent, previous map[string]CLIAgent, before map[string]cliBinaryStamp) (agents []CLIAgent, agy bool) {
	stat := b.stat
	if stat == nil {
		stat = os.Stat
	}
	agents = slices.Clone(detected)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.known == nil {
		b.known = make(map[string]cliBinaryRecord)
	}
	for i := range agents {
		agent := &agents[i]
		if !agent.Detected || agent.Path == "" {
			continue
		}
		reported := agent.Version != ""
		if prev := previous[agent.ID]; !reported && prev.Detected && prev.Path == agent.Path {
			agent.Version = prev.Version
		}
		info, err := stat(agent.Path)
		if err != nil {
			continue
		}
		now := cliBinaryStamp{path: agent.Path, size: info.Size(), modTime: info.ModTime()}
		record, seen := b.known[agent.ID]
		delete(b.failed, agent.ID)
		if probed, ok := before[agent.ID]; ok && probed == now && reported {
			confirmed := cliBinaryRecord{stamp: now, version: agent.Version}
			agy = agy || (agent.ID == "agy" && record != confirmed)
			b.known[agent.ID] = confirmed
			continue
		}
		if !seen {
			// Not a baseline either: this detection's version is not tied
			// to the executable it found.
			record = cliBinaryRecord{stamp: now, version: agent.Version, unconfirmed: true}
		}
		if record.stamp != now || record.version != agent.Version || record.unconfirmed {
			record.rearmed = true
			b.known[agent.ID] = record
		}
	}
	return agents, agy
}

// stampsOf reads the executables the snapshot names, before an explicit
// detection probes them again.
func (b *cliBinaryStamps) stampsOf(agents map[string]CLIAgent) map[string]cliBinaryStamp {
	stat := b.stat
	if stat == nil {
		stat = os.Stat
	}
	stamps := make(map[string]cliBinaryStamp, len(agents))
	for id, agent := range agents {
		if !agent.Detected || agent.Path == "" {
			continue
		}
		if info, err := stat(agent.Path); err == nil {
			stamps[id] = cliBinaryStamp{path: agent.Path, size: info.Size(), modTime: info.ModTime()}
		}
	}
	return stamps
}

// currentCLIAgents is the process detection snapshot: one stat per agent keeps
// the frequent callers cheap. A changed executable is probed again in the
// background (see cliBinaryStamps), and a confirmed AGY update also refreshes
// its model catalog.
func (r *Registry) currentCLIAgents(ctx context.Context) []CLIAgent {
	agents := CLIAgentsSnapshot(ctx)
	if due := r.binaries.due(agents); len(due) > 0 {
		if _, claimed := r.binaries.begin(); claimed {
			r.startCLIRedetect(ctx, due)
		}
	}
	return agents
}

// startCLIRedetect runs a claimed re-probe of due in the background, detached
// from the caller; a confirmed AGY update also refreshes its model list.
func (r *Registry) startCLIRedetect(ctx context.Context, due map[string]cliBinaryRecord) {
	go func() {
		defer r.binaries.pending.Done()
		if _, ok := r.binaries.redetect(ctx, due)["agy"]; ok {
			r.PrefetchCLIModels(context.WithoutCancel(ctx))
		}
	}()
}

// RefreshCLIAgents is the explicit environment refresh (Settings >
// Environment > Refresh): a full detection, as DetectCLIAgents runs, that
// also settles the records of the executables its probes covered
// (cliBinaryStamps.refreshed). It runs as the single re-probe, after one in
// progress, so a managed turn rechecking a version meanwhile waits for it. A
// request that ends before then keeps the snapshot as it is.
func (r *Registry) RefreshCLIAgents(ctx context.Context) []CLIAgent {
	if !r.binaries.hold(ctx) {
		return orderedCLIAgents(cliDetection())
	}
	defer r.binaries.release()
	previous := cliDetection()
	before := r.binaries.stampsOf(previous)
	detect := r.binaries.detect
	if detect == nil {
		detect = detectCLIAgent
	}
	agents, agy := r.binaries.refreshed(detectCLIAgentsWith(ctx, nil, detect), previous, before)
	storeCLIDetection(agents)
	if agy {
		r.binaries.pending.Add(1)
		go func() {
			defer r.binaries.pending.Done()
			r.PrefetchCLIModels(context.WithoutCancel(ctx))
		}()
	}
	return agents
}

// snapshotCLIAgent is agent as the detection snapshot holds it now. It reads
// the snapshot only: no stat and no probe, unlike currentCLIAgents.
func (r *Registry) snapshotCLIAgent(ctx context.Context, agent CLIAgent) CLIAgent {
	agents := CLIAgentsSnapshot
	if r.deps.CLIAgents != nil {
		agents = r.deps.CLIAgents
	}
	for _, next := range agents(ctx) {
		if next.ID == agent.ID {
			return next
		}
	}
	return agent
}

// recheckCLIVersion returns the version a managed turn judges agent by when
// the cached one would refuse it. Resolve hands out the cached snapshot, while
// AGY updates itself by replacing its executable: the re-probe of the new one
// may still run in the background, or wait for its retry, when the user sends
// the next message. An executable unchanged since its version was recorded
// keeps that version. A changed one is probed again first, within
// cliRedetectTimeout: the turn joins a re-probe already running (an explicit
// refresh included), or waits for the next attempt of a failed series rather
// than hurry it, and is judged by what that probe confirms. One no probe could
// confirm in time has an unknown version (""), which pins the turn as usual.
func (r *Registry) recheckCLIVersion(ctx context.Context, agent CLIAgent) string {
	ctx, cancel := context.WithTimeout(ctx, cliRedetectTimeout)
	defer cancel()
	// A joined re-probe may cover another executable or come back empty; this
	// one is then probed once on its own.
	own := false
	for range 5 {
		// Judge the snapshot as a settled re-probe left it, not the copy
		// Resolve took before.
		agent = r.snapshotCLIAgent(ctx, agent)
		version, ok, current := r.binaries.confirmedVersion(agent)
		if ok {
			return version
		}
		if own {
			return ""
		}
		done, claimed, retryAt := r.binaries.join(agent.ID, current)
		if done == nil {
			if !r.binaries.waitUntil(ctx, retryAt) {
				return ""
			}
			continue
		}
		if own = claimed; claimed {
			// The re-probe seen above may have settled just before the claim.
			if version, ok, _ := r.binaries.confirmedVersion(r.snapshotCLIAgent(ctx, agent)); ok {
				r.binaries.release()
				r.binaries.pending.Done()
				return version
			}
			r.startCLIRedetect(ctx, map[string]cliBinaryRecord{agent.ID: current})
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ""
		}
	}
	if version, ok, _ := r.binaries.confirmedVersion(agent); ok {
		return version
	}
	return ""
}

// PrefetchCLIModels warms the Antigravity model list in the background, at
// startup and after the CLI updates itself, so the picker lists the models at
// once. It refreshes only the list (`agy models`, 30 minutes fresh, persisted):
// the native default's details (/model and /effort) follow the user's own AGY
// configuration and stay fresh for a minute only, so warming them here would
// launch the CLI twice more for facts that are stale before anyone asks.
// Admission checks them when a turn needs them, and the picker previews the
// persisted copy while it refreshes. One prefetch runs at a time; a request
// that arrives meanwhile runs once more after it, since the CLI can update
// itself during a prefetch and change the list's key.
func (r *Registry) PrefetchCLIModels(ctx context.Context) {
	r.prefetchAgain.Store(true)
	for r.prefetching.CompareAndSwap(false, true) {
		for r.prefetchAgain.Swap(false) {
			r.prefetchCLIModelsOnce(ctx)
		}
		r.prefetching.Store(false)
		if !r.prefetchAgain.Load() {
			return
		}
	}
}

func (r *Registry) prefetchCLIModelsOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, cliModelRefreshTimeout)
	defer cancel()
	for _, agent := range r.cliAgents(ctx) {
		if agent.ID != "agy" || !agent.Detected || !agent.Supported {
			continue
		}
		if _, _, err := r.listCLIModelCatalog(ctx, agent.ID, false); err != nil && ctx.Err() == nil {
			log.Printf("Antigravity model list prefetch failed: %v", err)
		}
	}
}
