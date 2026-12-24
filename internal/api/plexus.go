// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quardexus/dexus/plexus"
	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	plexusKeyKind   = "plexus-device"
	plexusKeyBytes  = 64 << 10
	plexusRefresh   = 30 * time.Second
	plexusHTTPMount = "/api/v1/plexus"

	plexusDefaultPort = 8017
)

// plexusLayer is this Multidex as a device of the owner's contours. The
// protocol lives in Dexus; this side gives it the agent, its tools and models.
type plexusLayer struct {
	s    *Server
	mu   sync.Mutex // starting and stopping
	node atomic.Pointer[plexus.Node]
	end  context.CancelFunc
	fail string // why it is not running although it is on
	shut bool   // the host is going down

	reviewMu sync.Mutex
	begun    bool        // the modules are verified, Plexus may start
	shown    atomic.Bool // what the open pages were told last

	tools func() agent.ToolHost

	choiceMu sync.Mutex
	chosen   *plexusChoice

	offers   plexusOffers
	exports  plexusExports
	carriers plexusCarriers
}

func newPlexusLayer(s *Server) *plexusLayer {
	l := &plexusLayer{s: s}
	l.offers.layer, l.exports.layer, l.carriers.layer = l, l, l
	l.offers.source = s.agentCatalogSource
	l.tools = sync.OnceValue(func() agent.ToolHost { return newAgentDevelopmentToolHost(s) })
	return l
}

// running takes no lock: stopping waits for calls that ask for the node.
func (l *plexusLayer) running() *plexus.Node {
	if l == nil {
		return nil
	}
	return l.node.Load()
}

func (l *plexusLayer) dir() string { return filepath.Join(l.s.securityDir, "plexus") }

func (l *plexusLayer) signer() (plexus.Signer, error) {
	path := filepath.Join(l.dir(), "device.key")
	seed, _, err := securematerial.ReadSecretFile(path, plexusKeyKind, plexusKeyBytes)
	switch {
	case err == nil && len(seed) == ed25519.SeedSize:
		return plexus.NewSigner(ed25519.NewKeyFromSeed(seed)), nil
	case err == nil:
		return nil, errors.New("the key of this device is damaged")
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("the key of this device cannot be opened on this computer: %w", err)
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(l.dir(), 0o700); err != nil {
		return nil, err
	}
	info := securematerial.SecretFileInfo{Kind: plexusKeyKind, PublicKey: base64.RawURLEncoding.EncodeToString(public),
		Fingerprint: plexus.IDOf(public).Short(), CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	return plexus.NewSigner(key), securematerial.WriteSecretFile(path, info, key.Seed(), plexusKeyBytes)
}

// apply starts or stops the layer as the settings say.
func (l *plexusLayer) apply() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	choice := l.chooses()
	l.stop()
	l.fail = ""
	if !choice.Enabled || l.shut || !l.allowed() {
		return nil
	}
	if err := l.start(choice.Host, choice.Port); err != nil {
		l.fail = err.Error()
		return err
	}
	return nil
}

func (l *plexusLayer) start(host string, port int) error {
	if l.s.securityDir == "" {
		return errors.New("protected storage is not configured")
	}
	signer, err := l.signer()
	if err != nil {
		return err
	}
	if l.s.cfg.DebugIdentity() != "" {
		host = "127.0.0.1" // a managed test installation stays on this computer
	}
	h := &plexusHost{plexusLayer: l, self: plexus.IDOf(signer.Public()), ready: make(chan struct{})}
	node, err := l.s.dexus.OpenPlexus(dexussrv.PlexusOptions{Listen: net.JoinHostPort(host, strconv.Itoa(port)), Options: plexus.Options{
		Dir: l.dir(), MarkDir: plexus.MarkDir(l.dir()), Signer: signer, Host: h, Log: log.Printf,
		Protect: func(plain []byte) ([]byte, error) {
			sealed, err := securematerial.SealValue(plain)
			return []byte(sealed), err
		},
		Reveal: func(sealed []byte) ([]byte, error) { return securematerial.Open(string(sealed)) },
	}})
	if err != nil {
		return err
	}
	ctx, end := context.WithCancel(context.Background())
	l.end = end
	l.node.Store(node)
	close(h.ready)
	l.s.providers.SetDeviceModels(&l.offers)
	l.s.appRegistry.RegisterVirtual("plexus", "Devices of the owner", "1.0", plexusDeclaration())
	l.s.appRegistry.SetSigned("plexus", true)
	l.announce()
	go l.refreshLoop(ctx, node) // a probe of installed agents may outlive the node; nobody waits for it
	return nil
}

// stop is called with the layer locked.
func (l *plexusLayer) stop() {
	if l.running() == nil {
		return
	}
	l.s.appRegistry.RemoveVirtual("plexus")
	l.s.providers.SetDeviceModels(nil)
	l.end()
	l.s.dexus.ClosePlexus()
	l.node.Store(nil)
	l.exports.clear()
	l.offers.clear()
	if !l.shut {
		l.announce()
	}
}

// announce tells agents, modules and MCP clients that the application came or went.
func (l *plexusLayer) announce() {
	l.s.bus.Publish("bus_registry_changed", map[string]any{"name": "plexus", "revision": l.s.appRegistry.Revision()})
	l.s.bus.Publish("plexus_changed", map[string]string{})
	l.s.notifyMCPListChanged()
}

func (l *plexusLayer) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.shut = true
	l.stop()
}

// refreshLoop keeps what the other devices know about this one up to date.
func (l *plexusLayer) refreshLoop(ctx context.Context, node *plexus.Node) {
	tick := time.NewTicker(plexusRefresh)
	defer tick.Stop()
	for {
		models := l.offers.refresh(ctx, node)
		if ctx.Err() != nil {
			return
		}
		l.reportFaults(node)
		name, _ := os.Hostname()
		node.SetPassport(plexus.Passport{Name: name, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: l.s.cfg.Version, Models: models, Schedule: l.s.plexusSchedule()})
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// reportFaults shows the other devices what is broken here and takes it back
// once it works again.
func (l *plexusLayer) reportFaults(node *plexus.Node) {
	now := map[string]string{}
	for _, m := range l.s.dexus.ListModules() {
		if m.Status == "error" {
			now["module:"+m.Name] = cmp.Or(m.LastError, "stopped with an error")
		}
	}
	for _, item := range l.s.plexusSchedules() {
		if item.LastState == "failed" && item.Enabled {
			now["schedule:"+item.ID] = item.name() + ": the last run failed"
		}
	}
	for _, contour := range node.Contours() {
		o, err := node.Overview(contour)
		if err != nil {
			continue
		}
		for _, f := range o.Faults {
			kind, _, _ := strings.Cut(f.Source, ":")
			if f.Node == node.ID() && (kind == "module" || kind == "schedule") && now[f.Source] == "" {
				now[f.Source] = ""
			}
		}
	}
	for _, source := range slices.Sorted(maps.Keys(now)) {
		node.Report(source, clipPlexus(now[source], 500))
	}
}

type plexusScheduled struct {
	Title    string     `json:"title"`
	Schedule string     `json:"schedule"`
	Enabled  bool       `json:"enabled"`
	Last     string     `json:"last,omitempty"`
	Next     *time.Time `json:"next,omitempty"`
}

const maxPlexusScheduled = 40

func (s *Server) plexusSchedules() []scheduleOverviewItem {
	receipt := mcpNativeHandler(context.Background(), http.MethodGet, s.handleScheduleOverview, map[string]any{}, nil, nil)
	var overview struct {
		Schedules []scheduleOverviewItem `json:"schedules"`
	}
	if !receipt.OK || json.Unmarshal(receipt.Result, &overview) != nil {
		return nil
	}
	return overview.Schedules
}

func (item scheduleOverviewItem) name() string {
	return cmp.Or(item.Title, item.Owner.ID+": "+item.To+"."+item.Tool)
}

// plexusSchedule is the planned work of this device as the others see it. The
// next run of frequent jobs is left out: it would rewrite the journal all day.
func (s *Server) plexusSchedule() json.RawMessage {
	items := s.plexusSchedules()
	if len(items) == 0 {
		return nil
	}
	out := []plexusScheduled{}
	for _, item := range items[:min(len(items), maxPlexusScheduled)] {
		job := plexusScheduled{Title: item.name(), Schedule: item.Schedule, Enabled: item.Enabled, Last: item.LastState}
		if item.NextRun != nil && time.Until(*item.NextRun) > time.Hour {
			next := item.NextRun.Truncate(time.Hour)
			job.Next = &next
		}
		out = append(out, job)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return raw
}

// plexusRule limits the models of one kind of work.
type plexusRule struct {
	Where   string   `json:"where,omitempty"` // auto, here, contour, cloud
	Private bool     `json:"private,omitempty"`
	Free    bool     `json:"free,omitempty"`
	Models  []string `json:"models,omitempty"`
}

// plexusChoice is what the owner decided. It has its own file: an older
// Multidex refuses settings with names it does not know.
type plexusChoice struct {
	Enabled    bool       `json:"enabled"`
	Allowed    bool       `json:"allowed,omitempty"` // what the titles of the account said last
	Port       int        `json:"port,omitempty"`
	Host       string     `json:"host,omitempty"` // listen on this address only, for example inside a VPN
	Current    plexusRule `json:"current,omitzero"`
	Background plexusRule `json:"background,omitzero"`
}

type plexusSettings struct {
	plexusChoice
	Allowed bool   `json:"allowed"` // now
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
	Device  string `json:"device"` // the name this computer has now
}

func (l *plexusLayer) choicePath() string { return filepath.Join(l.dir(), "settings.json") }

// choice is called with the layer's settings locked.
func (l *plexusLayer) choice() plexusChoice {
	if l.chosen == nil {
		c := plexusChoice{}
		if raw, err := securematerial.ReadBounded(l.choicePath(), 64<<10); err == nil {
			if err := json.Unmarshal(raw, &c); err != nil {
				log.Printf("Plexus: settings are unreadable, it stays off: %v", err)
				c = plexusChoice{}
			}
		}
		if c.Port == 0 {
			c.Port = plexusDefaultPort
		}
		l.chosen = &c
	}
	return *l.chosen
}

func (l *plexusLayer) chooses() plexusChoice {
	l.choiceMu.Lock()
	defer l.choiceMu.Unlock()
	return l.choice()
}

func (l *plexusLayer) settings() plexusSettings {
	out := plexusSettings{plexusChoice: l.chooses(), Allowed: l.allowed()}
	out.Device, _ = os.Hostname()
	l.mu.Lock()
	defer l.mu.Unlock()
	out.Running, out.Error = l.running() != nil, l.fail
	return out
}

// choose saves a changed decision of the owner.
func (l *plexusLayer) choose(change func(*plexusChoice)) error {
	l.choiceMu.Lock()
	defer l.choiceMu.Unlock()
	next := l.choice()
	change(&next)
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(l.dir(), 0o700); err != nil {
		return err
	}
	if err := securematerial.AtomicWrite(l.choicePath(), raw, 64<<10); err != nil {
		return err
	}
	l.chosen = &next
	return nil
}

func (s *Server) handleGetPlexusSettings(w http.ResponseWriter, _ *http.Request) {
	if !s.plexus.allowed() {
		jsonOK(w, map[string]bool{"allowed": false})
		return
	}
	jsonOK(w, s.plexus.settings())
}

// handlePlexusTool lets the Plexus page do what the agent can.
func (s *Server) handlePlexusTool(w http.ResponseWriter, r *http.Request) {
	args := map[string]any{}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&args); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	response := s.callPlexusTool(r.Context(), "owner", r.PathValue("tool"), args)
	if response.Error != nil {
		jsonErr(w, response.Error.Message, http.StatusConflict)
		return
	}
	jsonOK(w, response.Result)
}

func (s *Server) handlePutPlexusSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled    *bool       `json:"enabled"`
		Port       *int        `json:"port"`
		Host       *string     `json:"host"`
		Current    *plexusRule `json:"current"`
		Background *plexusRule `json:"background"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Port != nil && (*body.Port < 1 || *body.Port > 65535) {
		jsonErr(w, "the port must be from 1 to 65535", http.StatusBadRequest)
		return
	}
	if body.Host != nil && *body.Host != "" && net.ParseIP(*body.Host) == nil {
		jsonErr(w, "the address to listen on must be an IP address of this computer", http.StatusBadRequest)
		return
	}
	for _, rule := range []*plexusRule{body.Current, body.Background} {
		if rule != nil && (!slices.Contains([]string{"", plexusAuto, plexusHere, plexusContour, plexusCloud}, rule.Where) || len(rule.Models) > 32) {
			jsonErr(w, "unknown model rule", http.StatusBadRequest)
			return
		}
	}
	before := s.plexus.chooses()
	err := s.plexus.choose(func(c *plexusChoice) {
		c.Allowed = true
		if body.Enabled != nil {
			c.Enabled = *body.Enabled
		}
		if body.Port != nil {
			c.Port = *body.Port
		}
		if body.Host != nil {
			c.Host = *body.Host
		}
		if body.Current != nil {
			c.Current = *body.Current
		}
		if body.Background != nil {
			c.Background = *body.Background
		}
	})
	if err != nil {
		jsonErr(w, "save settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// A failed start is shown with its reason; the decision stays.
	if now := s.plexus.settings(); now.Enabled != before.Enabled || now.Port != before.Port || now.Host != before.Host || now.Enabled != now.Running {
		if err := s.plexus.apply(); err != nil {
			log.Printf("Plexus: %v", err)
		}
	}
	s.plexus.tell()
	jsonOK(w, s.plexus.settings())
}

func (s *Server) registerPlexusRoutes() {
	s.mux.HandleFunc("GET "+plexusHTTPMount+"/settings", s.handleGetPlexusSettings)
	s.mux.HandleFunc("PUT "+plexusHTTPMount+"/settings", s.plexus.gate(s.handlePutPlexusSettings))
	s.mux.HandleFunc("POST "+plexusHTTPMount+"/tools/{tool}", s.plexus.gate(s.handlePlexusTool))
	s.mux.HandleFunc(plexusHTTPMount+"/", s.plexus.gate(s.dexus.PlexusHandler(plexusHTTPMount).ServeHTTP))
}
