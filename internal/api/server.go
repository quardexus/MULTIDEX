// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package api is the HTTP application server for Multidex.
// It embeds the Dexus engine in-process and serves both the management UI and
// the full Dexus HTTP API on a single port.
package api

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/events"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/modulegroup"
	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/qsign"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/stackmanager"
)

// Package transfers stream to disk; declared container images have separate
// expanded limits in installer. Ordinary network responses stay bounded.
const maxDexSize = installer.MaxDexArchiveBytes
const maxHTTPResponseBytes = 100 << 20

// Server is the Multidex application server.
type Server struct {
	cfg                        *config.Config
	developmentCheck           developmentCheck
	installedRevisions         sync.Map // module name -> installedRevision
	dexus                      *dexussrv.Server
	store                      *qboxstore.Store
	identity                   *qsign.Identity
	peers                      *peerRegistry
	peerRequests               peerRequests
	authors                    *authorRegistry
	sources                    *sourceRegistry
	conversations              *agent.Service
	conversationDirectory      string
	archiveMaintenanceReady    <-chan struct{}
	conversationError          error
	defaultAgentInstance       string
	agentSchedules             *agentSchedules
	conversationPresentationMu sync.Mutex
	conversationPresentation   *conversationPresentation
	currentProviderMu          sync.Mutex
	currentProviderLoaded      bool
	currentProvider            agent.ComposerRoute
	providers                  *inference.Registry
	publisherKey               ed25519.PrivateKey
	appRegistry                *appbus.Registry
	appBus                     *appbus.Bus
	uiLanguagesFS              fs.FS
	mcpMu                      sync.Mutex
	mcpSessions                map[string]*mcpSession
	mcpModern                  *mcpModernRuntime
	mcpDevelopmentMu           sync.Mutex
	mcpWorkspaceCreateMu       sync.Mutex
	mcpDevelopment             *mcpDevelopmentRuntime
	mcpDevelopmentClosed       bool
	mcpListenerMu              sync.Mutex
	mcpListener                net.Listener
	mcpHTTPServer              *http.Server
	mcpPort                    int
	mcpHost                    string
	mcpSettingsMu              sync.Mutex
	networkSettingsMu          sync.Mutex
	groups                     *modulegroup.Store
	baseDir                    string
	providerWorkDir            string
	portableAppsRoot           string
	legacySourcesAuthoritative bool
	builtinEngineStartGate     func() error
	securityDir                string
	userSecurityDir            string
	secrets                    *secretStorage // generation, private keys and migration of the secrets
	moduleSecrets              *moduleSecretStore
	dexusP2PDir                string
	providerStorePath          string
	bus                        *events.Bus
	mux                        *http.ServeMux
	httpSrv                    *http.Server
	listener                   net.Listener
	listenAddr                 string
	httpStopping               bool
	httpStopDone               chan struct{}
	httpStoppedPort            int
	httpStopErr                error
	rebindCh                   chan rebindRequest
	serveDone                  chan struct{}
	serveOnce                  sync.Once
	prevState                  map[string]observedModuleStatus
	pollDone                   chan struct{} // closed on Shutdown; stops pollModuleStatus
	pollOnce                   sync.Once
	appBuildMigration          appBuildMigration
	stackManagerMu             sync.Mutex
	stackManager               *stackmanager.Manager
	stackManagerClosed         bool
	maintenance                dataMaintenance
	mu                         sync.Mutex
	adminToken                 string

	// appSecret signs the per-app identity tokens (see appscope.go). It is
	// generated per process and never leaves it: only app documents Multidex
	// itself serves receive a token derived from it.
	appSecret        []byte
	busTokenMu       sync.RWMutex
	busTokens        map[string]string
	frameMu          sync.Mutex
	frameTokens      map[string]frameCapability
	frameGenerations map[string]uint64
	frameOwners      frameOwnership
	// Native window admission is separate from frameMu so closing a native
	// window never waits for expensive module launch verification.
	nativeWindowMu         sync.Mutex
	nativeWindows          map[string]*nativeModuleWindow
	nativeWindowBeforeMint func() // deterministic admission race barrier; nil in production
	frameReloadMu          sync.Mutex
	frameReloadAt          map[string]time.Time
	providerQuotaMu        sync.Mutex
	providerQuotas         map[string]*providerAppQuota
	providerQuotaPath      string
	uiPreferencesMu        sync.Mutex
	cron                   *moduleCron
	plexus                 *plexusLayer
	providerAdmissionMu    sync.Mutex
	providerAdmissions     map[string]int
	// frameMutationAfterCredentialCheck is a deterministic security-test
	// barrier between frame credential validation and the final token-bound
	// readiness/close mutation. Production leaves it nil.
	frameMutationAfterCredentialCheck func()
	// providerBeforeTransport is a deterministic security-test barrier between
	// handler admission and the transport-bound final identity/grant verdict.
	providerBeforeTransport func()
	moduleLineages          *moduleLineageStore
	moduleNamespaces        *moduleNamespaces
	moduleDates             *moduleDateStore
	standaloneApprovals     *standaloneApprovalStore
	staticServeMu           sync.Mutex
	staticServeTotal        int
	staticServeByApp        map[string]int
	staticServePaused       map[string]*staticServePause
	staticServeWaiters      []*staticServeWaiter
	// staticServeBeforeRead is a deterministic security-test barrier for the
	// receipt-check/root-open race. Production leaves it nil.
	staticServeBeforeRead func()

	// cfgMu guards every runtime access to s.cfg that has a writer — the
	// SharedApps map, the mutable scalar settings, and every cfg.Save()
	// (Save marshals all fields and rewrites multidex.json). It may be taken
	// while holding s.mu. Under it only the frame locks (frameMu and
	// nativeWindowMu) are taken, which never wait for it.
	cfgMu sync.RWMutex

	// adminSessions maps issued browser session ids to their creation time.
	// The session cookie carries one of these random ids — never the admin
	// token itself — so a leaked cookie exposes a revocable session, not the
	// long-lived secret. Sessions live until logout or process exit.
	sessionMu      sync.Mutex
	adminSessions  map[string]time.Time
	adminCSRF      map[string]string
	adminAuthFails map[string][]time.Time

	// Archived-products cache: /api/v1/status is polled every ~2s by the UI and
	// the readiness probe, and a full qboxstore directory scan per request can
	// exceed the probe timeout on slow disks or under antivirus pressure.
	productsMu         sync.Mutex
	productsCache      []qboxstore.Product
	productsCacheAt    time.Time
	productsRefreshing bool
	productsGen        int
	// productsScanned is closed when a scan commits a list, and replaced by a
	// fresh channel whenever the list is dropped, so a caller can wait out a
	// bounded grace for the pending scan instead of reading a hole.
	productsScanned chan struct{}
	// Per-module archived version list cache for /api/v1/self (frame auth oracle).
	// Cleared on invalidateProductsCache and keyed by store.ChangeSeq + TTL so
	// every native module's per-request /api/self check stays sub-millisecond.
	selfVersionsCache map[string]archivedVersionsCacheEntry

	moduleTypesMu sync.RWMutex
	moduleTypes   map[string]string

	// verifyRunning reports the background startup signature pass (see
	// runStartupVerification): true from construction until every installed
	// module's payload has been re-hashed. /api/v1/status and the startup_verify
	// event expose progress without disabling or dimming module controls.
	// verifiedNames records every module the startup pass has already covered.
	// A user-clicked start can claim its alias first (see ensureModuleVerified),
	// so the background walk does not repeat that foreground verification.
	// Guarded by verifyMu and dropped once the pass ends.
	verifyMu        sync.Mutex
	verifyRunning   bool
	verifyAutostart bool // startup intent, unchanged by settings edits during the pass
	verifiedNames   map[string]bool

	// launchVerified carries a single-use short-lived pass from
	// startModuleContext/ensureModuleRunningValidatedContext (which already
	// ran the full foreground verification under the alias lock) into the
	// immediate Dexus launchValidator callback, preventing a redundant second
	// full-tree hash right before cmd.Start(). Direct Dexus starts and any
	// intervening stop/install/uninstall/activation always revalidate fully.
	launchVerifiedMu sync.Mutex
	launchVerified   map[string]launchVerificationPass

	// moduleOps is the single in-process admission queue for every lifecycle
	// mutation. It is keyed by module alias: operations on the same installed
	// tree serialize, while unrelated package preparation remains concurrent.
	moduleOps               moduleOperationCoordinator
	packageDependenciesMu   sync.Mutex
	packageDependencyAlerts map[string]*packageDependencyReport

	// portableBootstrapMu serializes read-modify-write updates to the protected
	// one-time compatibility record across otherwise independent app aliases.
	portableBootstrapMu sync.Mutex

	// Diagnostic debug port (see debug.go). Off unless cfg.DebugPort is set;
	// opens a second, unauthenticated listener with full agent control and the
	// in-RAM flow trace. debugUpdater is the host's verified self-update trigger;
	// debugStopper asks the desktop host to leave through its normal shutdown
	// path after /api/v1/debug/shutdown has flushed its acknowledgement.
	debugMu              sync.Mutex
	debugListener        net.Listener
	debugSrv             *http.Server
	debugPort            int
	debugHost            string
	debugStartedAt       time.Time
	debugUpdater         debugUpdater
	debugObservedUpdater debugObservedUpdater
	debugUpdates         map[string]debugUpdateOperation
	debugUpdateAccepted  func() bool
	debugStopper         debugStopper
	debugStopSent        bool
	debugDownloads       debugDownloadStore
	selfUpdateCancel     func() string
	selfUpdateState      map[string]interface{}
	selfUpdatePackage    string

	// debugOpen mirrors debugPort != 0 without debugMu. The agent reads it
	// under its own locks to decide whether a new internal service session is
	// written to disk.
	debugOpen atomic.Bool

	// debugUI is the selector-action broker bound to live /api/v1/events browser
	// windows. Initialization is lazy because headless and console hosts never
	// need it; debugUIMu protects only pointer creation/teardown.
	debugUIMu sync.Mutex
	debugUI   *debugUIBroker

	// IAM profile authentication (see profile_auth.go).
	authServiceURL string
	authTestMode   bool
	profileAuth    *profileAuthManager
	// The publisher key as the account sees it (publisher_attestation.go);
	// created with the author key in initProviders, nil in bare test servers.
	publisherAttestation *publisherAttestationManager

	// moduleRuntime replaces the embedded Dexus engine as the source of the
	// module process records, output and launch settings that start diagnosis
	// reads (module_start_failure.go). Production leaves it nil.
	moduleRuntime moduleRuntimeReader
}

// ServerOption is a narrowly-scoped startup option. Normal launches need no
// options; the authenticated self-update handoff uses them to preserve the
// old version's rollback inputs until the replacement reports healthy.
type ServerOption func(*Server)

// WithPreserveLegacySources selects executable-adjacent compatibility state as
// the source of truth while an updater is still inside its rollback window.
// Legacy files are always preserved; after exact acceptance only multistor is
// active and later changes there are never overwritten from the inert copy.
func WithPreserveLegacySources(legacySourcesAuthoritative bool) ServerOption {
	return func(options *Server) {
		options.legacySourcesAuthoritative = legacySourcesAuthoritative
	}
}

// WithBuiltinEngineStartGate installs a desktop-only fail-closed boundary that
// runs before the built-in WaveCut engine process can open its browser cache.
func WithBuiltinEngineStartGate(gate func() error) ServerOption {
	return func(options *Server) {
		options.builtinEngineStartGate = gate
	}
}

// DexusEngine exposes the embedded public Dexus facade to alternate host
// frontends such as the shared pseudographic console. Internal Multidex state
// remains encapsulated behind the API server.
func (s *Server) DexusEngine() *dexussrv.Server { return s.dexus }

// productsCacheTTL bounds how stale /api/v1/status module metadata may be; any
// .qbox install invalidates the cache immediately.
const productsCacheTTL = 10 * time.Second

// productsFirstScanGrace bounds how long a reader waits for a list that is not
// there yet. It is sized to cover a local store comfortably and to be invisible
// next to the seconds a network share needs.
const productsFirstScanGrace = 400 * time.Millisecond

// cachedProducts returns the archived product list, refreshing it at most once
// per TTL. The full scan walks every product's channels and releases — on a
// network share that is ten seconds, not milliseconds — so an expired list is
// always served as it stands and the rescan runs behind the request.
//
// Only a *missing* list is waited for, and only for productsFirstScanGrace: a
// local store answers well inside it, so a caller that just installed or
// archived something reads its own write, while a slow share falls through to an
// undecorated answer and decorates on a later poll.
func (s *Server) cachedProducts() ([]qboxstore.Product, error) {
	s.productsMu.Lock()
	missing := s.productsCache == nil
	if missing || time.Since(s.productsCacheAt) >= productsCacheTTL {
		if !s.productsRefreshing {
			s.productsRefreshing = true
			gen := s.productsGen
			s.startProductsRefreshLocked(gen)
		}
	}
	scanned := s.scannedSignalLocked()
	s.productsMu.Unlock()

	if missing {
		select {
		case <-scanned:
		case <-time.After(productsFirstScanGrace):
		}
	}

	s.productsMu.Lock()
	defer s.productsMu.Unlock()
	return s.productsCache, nil
}

// warmProductsCache starts the same refresh as cachedProducts without waiting
// for its first-scan grace period. NewServer uses it to overlap slow shared-
// store metadata I/O with the rest of startup.
func (s *Server) warmProductsCache() {
	s.productsMu.Lock()
	defer s.productsMu.Unlock()
	if s.productsCache == nil && !s.productsRefreshing {
		s.productsRefreshing = true
		gen := s.productsGen
		_ = s.scannedSignalLocked()
		s.startProductsRefreshLocked(gen)
	}
}

// scannedSignalLocked returns the channel closed by the next committed scan.
func (s *Server) scannedSignalLocked() chan struct{} {
	if s.productsScanned == nil {
		s.productsScanned = make(chan struct{})
	}
	return s.productsScanned
}

// Called with productsMu held. Shutdown must join the scan, including a
// rescan scheduled after an invalidation, before the store can be removed.
func (s *Server) startProductsRefreshLocked(gen int) {
	s.maintenance.mu.Lock()
	defer s.maintenance.mu.Unlock()
	if !s.maintenance.spawn(func(context.Context) { s.refreshProductsCache(gen) }) {
		s.productsRefreshing = false
	}
}

func (s *Server) refreshProductsCache(gen int) {
	products, err := s.store.ListProducts(false)
	s.productsMu.Lock()
	defer s.productsMu.Unlock()
	if gen != s.productsGen {
		// An install invalidated the snapshot while it was being scanned. Keep
		// ownership of the single refresh slot and immediately scan the current
		// generation; otherwise the first post-install reader sees a hole and
		// only the second reader starts recovery.
		s.startProductsRefreshLocked(s.productsGen)
		return
	}
	s.productsRefreshing = false
	if err != nil {
		log.Printf("Warning: background dex metadata refresh failed: %v", err)
		return
	}
	s.productsCache = products
	s.productsCacheAt = time.Now()
	scanned := s.scannedSignalLocked()
	select {
	case <-scanned:
	default:
		close(scanned)
	}
}

// invalidateProductsCache drops the list so the next reader rescans instead of
// reporting pre-mutation state: an install, activation or uninstall must be
// visible to the request that follows it. The reader's grace keeps that bounded.
func (s *Server) invalidateProductsCache() {
	s.productsMu.Lock()
	s.productsGen++
	s.productsCache = nil
	s.productsCacheAt = time.Time{}
	s.productsScanned = make(chan struct{})
	s.selfVersionsCache = nil
	s.productsMu.Unlock()
}

// invalidateProductCache invalidates the aggregate products snapshot and only
// the named product's /api/v1/self archived-version cache entry, avoiding
// cross-app disk rescans when unrelated modules are archived or pruned.
func (s *Server) invalidateProductCache(name string) {
	s.productsMu.Lock()
	s.productsGen++
	s.productsCache = nil
	s.productsCacheAt = time.Time{}
	s.productsScanned = make(chan struct{})
	if s.selfVersionsCache != nil {
		delete(s.selfVersionsCache, name)
	}
	s.productsMu.Unlock()
}

type archivedVersionsCacheEntry struct {
	versions []string
	storeSeq uint64
	cachedAt time.Time
}

func (s *Server) cachedArchivedVersions(name string) ([]string, error) {
	if s.store == nil {
		return nil, fmt.Errorf("package store unavailable")
	}
	storeSeq := s.store.ProductChangeSeq(name)
	s.productsMu.Lock()
	gen := s.productsGen
	if entry, ok := s.selfVersionsCache[name]; ok &&
		entry.storeSeq == storeSeq && time.Since(entry.cachedAt) < productsCacheTTL {
		versions := append([]string(nil), entry.versions...)
		s.productsMu.Unlock()
		return versions, nil
	}
	s.productsMu.Unlock()

	versions, err := s.store.ListArchivedVersions(name)
	if err != nil {
		return nil, err
	}
	s.productsMu.Lock()
	if s.productsGen == gen && s.store.ProductChangeSeq(name) == storeSeq {
		if s.selfVersionsCache == nil {
			s.selfVersionsCache = make(map[string]archivedVersionsCacheEntry)
		}
		s.selfVersionsCache[name] = archivedVersionsCacheEntry{
			versions: append([]string(nil), versions...),
			storeSeq: storeSeq,
			cachedAt: time.Now(),
		}
	}
	s.productsMu.Unlock()
	return versions, nil
}

func (s *Server) isMainAgentSession(sessionID string) bool {
	return s != nil && s.conversations != nil && s.conversations.IsMainAgentSession(sessionID)
}

type appBusPersistencePaths struct {
	grants, consents, permissions, seed, journal string
}

func protectedAppBusPersistencePaths(securityDir string, journalEnabled bool) appBusPersistencePaths {
	paths := appBusPersistencePaths{
		grants:      filepath.Join(securityDir, "bus-grants.json"),
		consents:    filepath.Join(securityDir, "bus-consents.json"),
		permissions: filepath.Join(securityDir, "bus-permissions.json"),
		seed:        filepath.Join(securityDir, "bus-seed.json"),
	}
	if journalEnabled {
		paths.journal = filepath.Join(securityDir, "bus-journal.jsonl")
	}
	return paths
}

func noticeIgnoredLegacyAppBusState(baseDir string) {
	for _, legacy := range []string{"bus-grants.json", "bus-consents.json", "bus-seed.json", "bus-journal.jsonl"} {
		legacyPath := filepath.Join(baseDir, legacy)
		if _, legacyErr := os.Lstat(legacyPath); legacyErr == nil {
			log.Printf("Security notice: ignored executable-adjacent app-bus state %q; re-authorize it in this installation", legacyPath)
		}
	}
}

// NewServer creates a Server, starts the embedded Dexus engine, and wires all routes.
func NewServer(cfg *config.Config, webFS fs.FS, options ...ServerOption) (*Server, error) {
	var dexus *dexussrv.Server
	var err error
	startupOptions := &Server{}
	for _, option := range options {
		if option != nil {
			option(startupOptions)
		}
	}
	if err := cfg.ValidateExposure(); err != nil {
		return nil, fmt.Errorf("invalid API exposure configuration: %w", err)
	}
	if cfg.ExposureIsUnauthenticated() {
		log.Print("SECURITY WARNING: only_localhost=false exposes the Multidex API to the local network without MULTIDEX_ADMIN_TOKEN")
	}
	if cfg.DexArchivePath == "" {
		cfg.DexArchivePath = config.DefaultDexArchivePath
	}
	if cfg.DefaultStoreURL == "" {
		cfg.DefaultStoreURL = "https://multidex.quardexus.com"
	}
	if cfg.SharedApps == nil {
		cfg.SharedApps = map[string]bool{}
	}
	baseDir := executableDir()
	providerWorkDir := baseDir
	portableSecurityRoot := ""
	portableMultistorRoot := ""
	portableAppsRoot := ""
	if portableSecurity := strings.TrimSpace(os.Getenv(securematerial.RootDirectoryEnv)); portableSecurity != "" {
		if !filepath.IsAbs(portableSecurity) {
			return nil, fmt.Errorf("portable security directory must be absolute")
		}
		portableSecurityRoot = filepath.Clean(portableSecurity)
		portableMultistorRoot = filepath.Dir(portableSecurityRoot)
		portableAppsRoot = filepath.Join(portableMultistorRoot, "apps")
		cfg.SecurityDir = portableSecurityRoot
		cfg.ProviderStorePath = filepath.Join(portableSecurityRoot, "agent-providers.json")
		cfg.DexArchivePath = portableAppsRoot
		providerWorkDir = filepath.Join(portableMultistorRoot, "runtime", "agent-workspace")
		if err := portableruntime.EnsureDirectory(providerWorkDir, 0o700); err != nil {
			return nil, fmt.Errorf("create portable agent workspace: %w", err)
		}
	}
	userSecurityDir, err := securityDirectory(cfg.SecurityDir)
	if err != nil {
		return nil, fmt.Errorf("locate protected security directory: %w", err)
	}
	securityDir, err := installationSecurityDirectory(userSecurityDir, baseDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		return nil, fmt.Errorf("create protected installation directory: %w", err)
	}
	if err := os.Chmod(securityDir, 0o700); err != nil {
		return nil, fmt.Errorf("protect installation directory: %w", err)
	}
	if cfg.PersistencePath() != filepath.Clean(filepath.Join(securityDir, "multidex-config.protected.json")) {
		cfg.SetProtectedPersistencePath(filepath.Join(securityDir, "multidex-config.protected.json"))
	}
	if cfg.ProviderStorePath == "" && cfg.SecurityDir != "" {
		cfg.ProviderStorePath = filepath.Join(userSecurityDir, "agent-providers.json")
	}
	// The storage generation is decided before any secret file is read.
	secrets := openSecretStorage(securityDir)
	dexusP2PDir := ""
	var finishDexusP2P func(*dexussrv.Server)

	// Native built-in inference host (optional): registers when a built engine
	// dist is discoverable; the panel falls back to the HTTP bridge otherwise.
	if err := inference.InitBuiltinHost(cfg.BuiltinEngineDir, cfg.BuiltinContextSize); err != nil {
		log.Printf("builtin engine host unavailable: %v", err)
	} else if host := inference.GetBuiltinHost(); host != nil {
		host.SetEngineStartGate(startupOptions.builtinEngineStartGate)
	}

	// Runtime configuration is executable authority, so it stays in the
	// per-install protected namespace. An executable-adjacent legacy registry
	// is never used directly; the bounded compatibility bootstrap below imports
	// only sanitized package-derived launch profiles.
	protectedDexusConfig := filepath.Join(securityDir, "dexus.yml")
	moduleSecrets := openModuleSecretStore(filepath.Join(securityDir, "dexus.secrets.json"))
	if portableSecurityRoot != "" {
		portableDexusDataDir := filepath.Join(securityDir, "dexus-p2p")
		dexusP2PDir = portableDexusDataDir
		if err := os.MkdirAll(portableDexusDataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create portable Dexus P2P state: %w", err)
		}
		finishDexusP2P = secrets.prepareDexusP2PIdentity(portableDexusDataDir)
		// The migration copies into new files under this root, which inherit
		// its boundary. Only the root is checked here: walking the whole
		// security tree (app builds included) at every start is what made the
		// launch slow, and existing entries are checked once per policy
		// version by portableruntime.RepairPrivateState in the background.
		if err := portableruntime.ProtectPrivateDirectoryRoot(portableSecurityRoot); err != nil {
			return nil, fmt.Errorf("protect portable Dexus P2P state: %w", err)
		}
		dexus, err = dexussrv.NewFromFileWithRuntimePaths(protectedDexusConfig, dexussrv.RuntimePaths{
			P2PDataDir:     portableDexusDataDir,
			ModuleLeaseDir: filepath.Join(portableMultistorRoot, "runtime", "dexus", "locks"),
			Secrets:        moduleSecrets,
		})
	} else {
		dexus, err = dexussrv.NewFromFileWithSecrets(protectedDexusConfig, moduleSecrets)
	}
	if err != nil {
		if finishDexusP2P != nil {
			finishDexusP2P(nil)
		}
		return nil, fmt.Errorf("load protected Dexus configuration: %w", err)
	}
	if finishDexusP2P != nil {
		finishDexusP2P(dexus)
	}
	// Whoever holds this token controls Multidex.
	dexus.HideEnvironment("MULTIDEX_ADMIN_TOKEN")
	legacyDexusConfig := resolveAppPath(baseDir, cfg.DexusConfigPath)
	legacyBootstrapAliases, err := bootstrapLegacyDexusLibrary(
		dexus,
		legacyDexusConfig,
		filepath.Join(resolveAppPath(baseDir, cfg.DexArchivePath), "installed"),
		filepath.Join(securityDir, "portable-library-bootstrap-v1.json"),
	)
	if err != nil {
		return nil, fmt.Errorf("bootstrap legacy Library: %w", err)
	}

	// Route shortcut-style --<alias>-<flag> args to their apps before any
	// module starts, so autostarted modules already see them.
	if len(cfg.SessionCLIArgs) > 0 {
		applySessionCLIArgs(dexus, cfg.SessionCLIArgs)
	}

	// <installation>/multistor/apps
	installer.SetInstallationRoot(filepath.Dir(filepath.Dir(resolveAppPath(baseDir, cfg.DexArchivePath))))
	store, err := qboxstore.New(filepath.Join(resolveAppPath(baseDir, cfg.DexArchivePath), "packages"))
	if err != nil {
		return nil, fmt.Errorf("create QBOX store: %w", err)
	}
	if err := store.Ensure(); err != nil {
		return nil, fmt.Errorf("init QBOX store: %w", err)
	}
	// A sharing flag the store refuses must never be fatal: the config is
	// sealed, so an unbootable app would leave the user with no way to repair
	// it by hand. Drop the offending keys, say so in the log, and start.
	if err := store.SetSharedBulk(cfg.SharedApps); err != nil {
		log.Printf("sync dex sharing flags: %v — retrying with the accepted names only", err)
		accepted := make(map[string]bool, len(cfg.SharedApps))
		for name, shared := range cfg.SharedApps {
			if !moduleNameRe.MatchString(name) {
				log.Printf("dropping unusable sharing flag %q from the configuration", name)
				continue
			}
			accepted[name] = shared
		}
		if err := store.SetSharedBulk(accepted); err != nil {
			return nil, fmt.Errorf("sync dex sharing flags: %w", err)
		}
		cfg.SharedApps = accepted
		if err := cfg.Save(); err != nil {
			log.Printf("could not persist the cleaned sharing flags: %v", err)
		}
	}

	legacyProtectedIdentity := filepath.Join(userSecurityDir, "node-identity.protected.json")
	if err := migrateBoundedFile(filepath.Join(securityDir, "node-identity.protected.json"), legacyProtectedIdentity,
		maxPrivateIdentityBytes, func(path string) error {
			// A key that is locked here is handled by the loader below.
			if _, err := securematerial.Read(path, maxPrivateIdentityBytes); err != nil && !securematerial.IsLocked(err) {
				return err
			}
			return nil
		}); err != nil {
		// Never fatal: the node key below is reported as it is.
		log.Printf("Protected material: the node key was not moved into this installation's namespace: %v", err)
	}
	// A node key that cannot be opened never stops the start: one sealed on
	// another computer is replaced (the old file kept aside), one that is
	// locked now or damaged leaves sharing off and is reported.
	identity, nodeState := loadNodeIdentity(securityDir)
	secrets.setKey(nodeState)
	groups, err := openStateFile(filepath.Join(resolveAppPath(baseDir, cfg.DexArchivePath), "module-groups.json"), modulegroup.Open)
	if err != nil {
		return nil, fmt.Errorf("load module groups: %w", err)
	}

	bus := events.New()
	providerQuotaPath := filepath.Join(securityDir, "provider-app-quotas.json")
	providerQuotas, err := openStateFile(providerQuotaPath, loadProviderQuotaStore)
	if err != nil {
		return nil, fmt.Errorf("load provider app quotas: %w", err)
	}
	moduleLineages, err := openModuleLineageStore(filepath.Join(securityDir, "module-origin-lineages.json"))
	if err != nil {
		return nil, fmt.Errorf("load module origin lineages: %w", err)
	}
	namespaces, err := openStateFile(filepath.Join(securityDir, "module-namespaces.json"), openModuleNamespaces)
	if err != nil {
		log.Printf("Warning: apps cannot be installed until the next start: %v", err)
	}
	standaloneApprovals, err := openStandaloneApprovalStore(filepath.Join(securityDir, "standalone-module-approvals.json"))
	if err != nil {
		return nil, fmt.Errorf("load standalone module approvals: %w", err)
	}
	s := &Server{
		cfg:                        cfg,
		dexus:                      dexus,
		store:                      store,
		identity:                   identity,
		peers:                      newPeerRegistry(filepath.Join(securityDir, "trusted-peers.json")),
		authors:                    newAuthorRegistry(filepath.Join(userSecurityDir, "trusted-authors.json")),
		sources:                    newSourceRegistry(filepath.Join(securityDir, "trusted-sources.json")),
		groups:                     groups,
		baseDir:                    baseDir,
		providerWorkDir:            providerWorkDir,
		portableAppsRoot:           portableAppsRoot,
		legacySourcesAuthoritative: startupOptions.legacySourcesAuthoritative,
		conversationDirectory:      startupOptions.conversationDirectory,
		archiveMaintenanceReady:    startupOptions.archiveMaintenanceReady,
		securityDir:                securityDir,
		userSecurityDir:            userSecurityDir,
		secrets:                    secrets,
		moduleSecrets:              moduleSecrets,
		dexusP2PDir:                dexusP2PDir,
		providerStorePath:          cfg.ProviderStorePath,
		bus:                        bus,
		rebindCh:                   make(chan rebindRequest),
		serveDone:                  make(chan struct{}),
		prevState:                  make(map[string]observedModuleStatus),
		pollDone:                   make(chan struct{}),
		adminToken:                 cfg.AdminToken,
		appSecret:                  newAppIdentitySecret(),
		busTokens:                  make(map[string]string),
		frameTokens:                make(map[string]frameCapability),
		frameGenerations:           make(map[string]uint64),
		providerQuotas:             providerQuotas,
		providerQuotaPath:          providerQuotaPath,
		moduleLineages:             moduleLineages,
		moduleNamespaces:           namespaces,
		moduleDates:                openModuleDateStore(filepath.Join(securityDir, "module-install-dates.json")),
		standaloneApprovals:        standaloneApprovals,
		mcpSessions:                make(map[string]*mcpSession),
		moduleTypes:                make(map[string]string),
		// Report verification as in flight from the first /api/v1/status, before
		// the background pass itself gets scheduled.
		verifyRunning:   true,
		verifyAutostart: cfg.AutostartModules,
		verifiedNames:   map[string]bool{},
		authServiceURL:  startupOptions.authServiceURL,
		authTestMode:    startupOptions.authTestMode,
	}
	s.profileAuth = newProfileAuthManager(
		startupOptions.authServiceURL,
		startupOptions.authTestMode,
		securityDir,
		func(name string, payload interface{}) { s.bus.Publish(name, payload) },
	)
	s.profileAuth.warmTitlesOnSignIn = true
	if err := reconcileStagedModuleRemovals(s.installedAppsDir(), s.securityDir, s.dexus.ListModules(), func(alias string, module dexussrv.ModuleInfo) (string, error) {
		current, err := s.dexus.GetModuleConfig(alias)
		if err != nil {
			return "", err
		}
		return moduleRegistrationDigest(alias, current, module)
	}); err != nil {
		// Recovery ambiguity is isolated to the affected alias. Retaining every
		// candidate fails that app closed without letting an unauthenticated
		// directory name prevent the whole service from starting.
		log.Printf("Warning: could not fully restore interrupted module removals: %v", err)
	}
	s.restoreInterruptedInstalls()
	s.appRegistry = appbus.NewRegistry(func(app, transport string) (bool, string) {
		if app == "providers" || app == "cron" || app == "mdx" || app == "plexus" {
			return true, ""
		}
		if transport != "http" {
			return false, "app_not_open"
		}
		for _, module := range s.dexus.ListModules() {
			if module.Name != app {
				continue
			}
			if module.Status == "running" {
				return true, ""
			}
			return false, "not_running"
		}
		return false, "not_installed"
	})
	if err := s.appRegistry.Scan(s.installedAppsDir()); err != nil {
		log.Printf("Warning: app capability registry scan failed: %v", err)
	}
	// Installed-module signature verification happens in the background (see
	// runStartupVerification at the end of construction): the loop re-hashes
	// every module file and over a network share it held startup — and the
	// window — for tens of seconds. Until it finishes every scanned entry
	// stays unsigned, so the bus fails closed exactly as for a tampered
	// package, and any manual launch is still gated by the launch validator.
	s.appRegistry.RegisterVirtual("providers", "Platform AI providers", "1", providersDeclaration())
	s.appRegistry.SetSigned("providers", true)
	s.appRegistry.RegisterVirtual("cron", "Platform scheduler", "1", cronDeclaration())
	s.appRegistry.SetSigned("cron", true)
	s.appRegistry.RegisterVirtual("mdx", "Multidex UI languages", "1.0", uiLanguagesDeclaration())
	s.appRegistry.SetSigned("mdx", true)
	s.dexus.SetLaunchValidator(s.validateNativeModuleLaunch)
	// Dexus re-checks each module image archive with the QBOX rule right
	// before docker load; without it container modules refuse to start.
	s.dexus.SetContainerArchiveVerifier(qdex.VerifyContainerArchive)
	s.dexus.SetHostEnv(func(name string, generation uint64) map[string]string {
		busToken := s.BusToken(name, generation)
		s.busTokenMu.Lock()
		s.busTokens[name] = busToken
		s.busTokenMu.Unlock()
		environment := s.moduleStorageEnvironment(name)
		environment["MULTIDEX_URL"] = fmt.Sprintf("http://127.0.0.1:%d", s.apiPort())
		environment["MULTIDEX_APP_NAME"] = name
		environment["MULTIDEX_APP_TOKEN"] = s.AppToken(name)
		environment["MULTIDEX_BUS_TOKEN"] = busToken
		return environment
	})
	if cfg.BusEnabled() {
		busPaths := protectedAppBusPersistencePaths(securityDir, cfg.Bus.JournalFile)
		// Grants, consents and seeds are authorization state. Executable-adjacent
		// files may be writable by another SMB user, so first upgrade never
		// promotes them merely because their JSON schema parses. They remain in
		// place for an eventual explicit, fingerprinted import flow.
		noticeIgnoredLegacyAppBusState(baseDir)
		s.appBus, err = appbus.New(appbus.Options{
			Registry: s.appRegistry, PolicyMode: cfg.Bus.PolicyMode,
			GrantFile:      busPaths.grants,
			ConsentFile:    busPaths.consents,
			PermissionFile: busPaths.permissions,
			SeedFile:       busPaths.seed,
			JournalFile:    busPaths.journal, JournalPayloads: cfg.Bus.JournalPayloads,
			Secret: s.appSecret,
			NativeTarget: func(name string) (int, string, bool) {
				for _, module := range s.dexus.ListModules() {
					if module.Name == name && module.Status == "running" && module.Port > 0 {
						token := s.currentBusToken(name)
						return module.Port, token, token != ""
					}
				}
				return 0, "", false
			},
			VirtualCall:                s.callVirtualApp,
			RemoteCall:                 s.callRemoteApp,
			Notify:                     func(name string, payload interface{}) { s.bus.Publish(name, payload) },
			AppLineage:                 s.appAuthorizationLineage,
			PermissionIdentitySnapshot: s.permissionIdentitySnapshot,
			MainAgentSession:           s.isMainAgentSession,
			PrepareTarget:              s.prepareAppCallTarget,
		})
		if err != nil {
			return nil, fmt.Errorf("initialize app bus: %w", err)
		}
	}
	legacyBootstrapAliases, err = s.extendPortableRuntimeCompatibilitySet(legacyBootstrapAliases)
	if err != nil {
		return nil, fmt.Errorf("extend protected-runtime compatibility set: %w", err)
	}
	if err := s.initProviders(); err != nil {
		return nil, err
	}
	if s.providerStorePath == "" && s.providers != nil {
		s.providerStorePath = s.providers.Store().Path()
	}
	s.cron, err = openStateFile(filepath.Join(securityDir, "module-cron.json"), func(path string) (*moduleCron, error) { return openModuleCron(path, s) })
	if err != nil {
		log.Printf("Warning: schedules of modules are off until the next start: %v", err)
	}

	s.initConversations()
	// Schedules and conversations are part of what an uninstall removes.
	if err := finalizeStagedModuleRemovals(s.installedAppsDir(), s.securityDir, s.dexus.ListModules(), s.finalizeModuleUninstallState); err != nil {
		// The marker stays and keeps its module closed; a reinstall or the next
		// start tries again.
		log.Printf("Warning: an interrupted uninstall is not finished: %v", err)
	}
	// Warm the archived-products cache only after interrupted uninstalls have
	// removed stale sharing state; no deleted archive can enter the first cache.
	s.warmProductsCache()
	s.plexus = newPlexusLayer(s)
	s.profileAuth.onTitles = s.plexus.review
	s.mux = http.NewServeMux()
	s.setupRoutes(webFS)
	s.startAppBuildMigration()

	// Autostart is chained onto the verification pass instead of firing here:
	// module launches must observe fresh trust bits, never the pre-verify
	// default.
	// Establish the transition baseline synchronously: once NewServer returns,
	// the listener/UI may observe status. A delayed poll goroutine must never
	// absorb a real change as its first baseline and suppress the only event.
	s.seedModuleStatuses(s.listModuleStatuses())
	autostartModules := s.verifyAutostart
	go func() {
		// Receipt compatibility is deliberately coupled to the sealed,
		// sanitized registry import. It may hash portable files and archives,
		// so keep it off the listener/window path; verification and autostart
		// remain sequenced behind it and every launch boundary still fails
		// closed until its protected receipt exists.
		if len(legacyBootstrapAliases) > 0 {
			s.bootstrapPortableRuntimeReceipts(legacyBootstrapAliases)
		}
		s.runStartupVerification(autostartModules)
		// Orders of other devices wait until the modules here are verified.
		s.plexus.begin()
	}()
	go s.pollModuleStatus()

	return s, nil
}

// runStartupVerification re-hashes every installed module's signed payload off
// the startup path, in two phases. Phase 1 walks the AUTOSTART modules first
// and launches each one as soon as its foreground admission check completes;
// the user's working set comes up without waiting for the rest of the tree.
// Phase 2 then verifies everything else. Both phases serialize per alias with
// normal lifecycle operations, and verifiedNames prevents the background pass
// from repeating a foreground start's verification. It owns verifyRunning and
// publishes "startup_verify" once both phases are done.
func (s *Server) runStartupVerification(autostart bool) {
	started := time.Now()
	verified := 0
	shuttingDown := func() bool {
		select {
		case <-s.pollDone:
			return true
		default:
			return false
		}
	}

	// Phase 1: autostart modules, verify-then-launch one by one. A module
	// without an installed tree (standalone command) has nothing to hash and
	// starts right away; a tampered package comes out unsigned and its start
	// is refused by the launch validator exactly like a manual start.
	if autostart {
		for _, module := range s.dexus.ListModules() {
			if !module.Autostart {
				continue
			}
			if shuttingDown() {
				s.finishStartupVerification()
				return
			}
			log.Printf("[INFO] Autostarting module: %s", module.Name)
			claimed, err := s.startModuleContext(context.Background(), module.Name)
			if claimed {
				if _, statErr := os.Stat(filepath.Join(s.installedAppsDir(), module.Name)); statErr == nil {
					verified++
				}
			}
			if err != nil {
				if errors.Is(err, errModuleLaunchValidation) {
					log.Printf("[ERROR] Refusing to autostart module %s: %v", module.Name, err)
				} else {
					log.Printf("[ERROR] Failed to autostart module %s: %v", module.Name, err)
				}
			}
		}
	}

	// Phase 2: the rest of the installed tree. The registry listing only
	// carries API-declaring apps, so walk the tree itself: trust bits must be
	// fresh for every installed module.
	entries, err := os.ReadDir(s.installedAppsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Startup signature verification: cannot read installed tree: %v", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if shuttingDown() {
			// Shutdown mid-pass: leave the remaining entries unsigned (fail
			// closed).
			s.finishStartupVerification()
			return
		}
		_, release, acquireErr := s.moduleOps.acquire(context.Background(), entry.Name())
		if acquireErr != nil {
			log.Printf("Startup signature verification: cannot queue %s: %v", entry.Name(), acquireErr)
			continue
		}
		if !s.claimStartupVerification(entry.Name()) {
			release()
			continue
		}
		_ = s.checkManagedModulePayload(entry.Name(), installer.VerifyInstalledIdentityBehind)
		release()
		verified++
	}
	s.finishStartupVerification()
	log.Printf("Startup signature verification: %d modules in %s (autostart launched in phase 1)", verified, time.Since(started).Round(time.Millisecond))
}

// claimStartupVerification marks name as covered by the startup pass. False
// means the pass is already over or another serialized path already claimed
// the alias. Callers still validate at an executable boundary; the claim only
// suppresses redundant work by the background pass.
func (s *Server) claimStartupVerification(name string) bool {
	s.verifyMu.Lock()
	defer s.verifyMu.Unlock()
	if !s.verifyRunning || s.verifiedNames[name] {
		return false
	}
	s.verifiedNames[name] = true
	return true
}

// ensureModuleVerified performs the single foreground admission check while
// the caller holds the alias lifecycle lock. The returned claim only tells the
// startup pass to skip this alias; validation itself is never skipped because
// an install may have replaced the payload since an earlier check.
func (s *Server) ensureModuleVerified(name string) (bool, error) {
	claimed := s.claimStartupVerification(name)
	return claimed, s.validateModuleLaunch(name)
}

// finishStartupVerification clears the in-flight flag exactly once and tells
// every open UI about it. The claim set dies with the pass; executable-boundary
// validation remains active independently of the startup bookkeeping.
func (s *Server) finishStartupVerification() {
	s.verifyMu.Lock()
	finished := s.verifyRunning
	s.verifyRunning = false
	s.verifiedNames = nil
	state := startupVerificationState{Running: false, Autostart: s.verifyAutostart}
	s.verifyMu.Unlock()
	if finished {
		s.bus.Publish("startup_verify", state)
	}
}

type startupVerificationState struct {
	Running   bool `json:"running"`
	Autostart bool `json:"autostart"`
}

func (s *Server) startupVerificationState() startupVerificationState {
	s.verifyMu.Lock()
	defer s.verifyMu.Unlock()
	return startupVerificationState{Running: s.verifyRunning, Autostart: s.verifyAutostart}
}

// validateManagedModulePayload refreshes signed-package identity at every
// executable boundary, including web-only modules for which Dexus starts no
// native process. Unsigned standalone commands retain their existing behavior,
// while a managed package cannot silently run modified supplier payload bytes.
func (s *Server) validateManagedModulePayload(name string) error {
	return s.checkManagedModulePayload(name, installer.VerifyInstalledIdentity)
}

func (s *Server) checkManagedModulePayload(name string, verify func(string) (installer.SigResult, error)) error {
	pendingRemoval, err := protectedModuleRemovalPending(s.securityDir, name)
	if err != nil {
		return fmt.Errorf("verify pending uninstall state for %s before launch: %w", name, err)
	}
	if pendingRemoval {
		if s.appRegistry != nil {
			s.appRegistry.SetSigned(name, false)
		}
		return fmt.Errorf("module %s has a protected uninstall recovery marker; complete recovery or reinstall before launch", name)
	}
	installDir := filepath.Join(s.installedAppsDir(), name)
	info, statErr := os.Stat(installDir)
	if errors.Is(statErr, os.ErrNotExist) {
		if s.appRegistry != nil {
			s.appRegistry.SetSigned(name, false)
		}
		// An alias that has ever been admitted as a managed package must never
		// downgrade to standalone merely because its local runtime disappeared.
		if s.moduleLineages != nil {
			if lineage, ok := s.moduleLineages.entry(name); ok && !lineage.Tombstoned {
				return fmt.Errorf("verify module %s before launch: protected managed runtime is missing; reinstall the approved package", name)
			}
		}
		if s.standaloneApprovals == nil {
			return fmt.Errorf("verify module %s before launch: no protected standalone approval store", name)
		}
		snapshot, err := s.captureModuleRuntime(name)
		if err != nil {
			return fmt.Errorf("verify standalone module %s configuration before launch: %w", name, err)
		}
		if snapshot == nil {
			return fmt.Errorf("verify standalone module %s configuration before launch: module is not registered", name)
		}
		if strings.TrimSpace(snapshot.config.Command) != "" {
			if err := validatePortableStandaloneWorkDir(s.portableAppsRoot, snapshot.config.WorkDir); err != nil {
				return fmt.Errorf("verify standalone module %s workdir before launch: %w", name, err)
			}
		}
		return s.standaloneApprovals.validate(name, snapshot)
	}
	if statErr != nil {
		return fmt.Errorf("inspect module %s managed package before launch: %w", name, statErr)
	}
	if !info.IsDir() {
		return fmt.Errorf("module %s managed package is not a directory", name)
	}
	identity, err := verify(installDir)
	if err != nil {
		if s.appRegistry != nil {
			s.appRegistry.SetSigned(name, false)
		}
		return fmt.Errorf("verify module %s before launch: %w", name, err)
	}
	if !identity.Valid {
		if s.appRegistry != nil {
			s.appRegistry.SetSigned(name, false)
		}
		return fmt.Errorf("module %s signed payload is not intact: %s", name, identity.Reason)
	}
	if s.moduleLineages != nil {
		lineage, ok := s.moduleLineages.entry(name)
		if !ok || lineage.Tombstoned || lineage.Publisher == "" || lineage.AuthorKey == "" ||
			lineage.Publisher != identity.Fingerprint || subtle.ConstantTimeCompare([]byte(lineage.AuthorKey), []byte(identity.AuthorKey)) != 1 {
			if s.appRegistry != nil {
				s.appRegistry.SetSigned(name, false)
			}
			return fmt.Errorf("module %s has no matching protected activation lineage; reinstall from an approved package", name)
		}
		if err := s.validateModuleActivationReceipt(name); err != nil {
			if s.appRegistry != nil {
				s.appRegistry.SetSigned(name, false)
			}
			return err
		}
		if err := s.validateModuleLaunchProfile(name, lineage); err != nil {
			if s.appRegistry != nil {
				s.appRegistry.SetSigned(name, false)
			}
			return err
		}
	}
	if s.appRegistry != nil {
		s.appRegistry.SetSigned(name, true)
	}
	return nil
}

// validatePortableStandaloneWorkDir prevents a portable Multidex process from
// executing an externally registered native module. Older Dexus releases use
// a workdir-adjacent lease, which cannot coordinate safely with the portable
// lease namespace. Keeping native standalone workdirs physically below the
// installation's apps root both closes that mixed-version gap and preserves
// the installation-local storage contract. Web-only modules never call this
// helper because they launch no local process.
func validatePortableStandaloneWorkDir(appsRoot, workDir string) error {
	if strings.TrimSpace(appsRoot) == "" {
		return nil
	}
	if strings.TrimSpace(workDir) == "" {
		return errors.New("portable native module workdir is empty")
	}

	root, err := canonicalExistingDirectory(appsRoot)
	if err != nil {
		return fmt.Errorf("resolve portable apps root: %w", err)
	}
	work, err := canonicalExistingDirectory(workDir)
	if err != nil {
		return fmt.Errorf("resolve module workdir: %w", err)
	}

	relative, err := filepath.Rel(root, work)
	if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("portable native module workdir %q must be inside the Multidex Library at %q", workDir, appsRoot)
	}
	return nil
}

func (s *Server) validateModuleLaunchProfile(name string, receipt moduleLineage) error {
	if s.dexus == nil {
		return fmt.Errorf("module %s runtime manager is unavailable", name)
	}
	configured, err := s.dexus.GetModuleConfig(name)
	if err != nil || configured == nil {
		return fmt.Errorf("module %s has no protected runtime configuration", name)
	}
	launchDir := receipt.WorkDir
	if receipt.LaunchWorkDir != "" {
		launchDir = receipt.LaunchWorkDir
	}
	wantDir, err := filepath.Abs(launchDir)
	if err != nil {
		return fmt.Errorf("module %s activation workdir is invalid", name)
	}
	gotDir, err := filepath.Abs(configured.WorkDir)
	if err != nil || filepath.Clean(gotDir) != filepath.Clean(wantDir) {
		return fmt.Errorf("module %s runtime workdir differs from its activation receipt", name)
	}
	if subtle.ConstantTimeCompare([]byte(configured.Command), []byte(receipt.Command)) != 1 {
		return fmt.Errorf("module %s runtime command differs from its activation receipt", name)
	}
	return s.validateQBOX2LaunchProfile(name, receipt, configured)
}

func (s *Server) validateModuleActivationReceipt(name string) error {
	_, _, err := s.validatedModuleActivationReceipt(name)
	return err
}

// validatedModuleActivationReceipt returns the immutable expectation a file
// reader must compare against from the same opened os.Root snapshot. Merely
// validating and then reopening by path would allow an activation swap in the
// gap.
func (s *Server) validatedModuleActivationReceipt(name string) (moduleLineage, bool, error) {
	if s.moduleLineages == nil {
		return moduleLineage{}, false, nil
	}
	receipt, ok := s.moduleLineages.entry(name)
	if !ok || receipt.Tombstoned || receipt.Publisher == "" || receipt.Revision == "" {
		return moduleLineage{}, false, fmt.Errorf("module %s has no protected activation receipt; reinstall from an approved package", name)
	}
	digest, err := installer.InstalledSignatureDigest(filepath.Join(s.installedAppsDir(), name))
	if err != nil {
		return moduleLineage{}, false, fmt.Errorf("verify module %s activation receipt: %w", name, err)
	}
	if got := base64.RawURLEncoding.EncodeToString(digest[:]); subtle.ConstantTimeCompare([]byte(got), []byte(receipt.Revision)) != 1 {
		return moduleLineage{}, false, fmt.Errorf("module %s installed revision differs from its protected activation receipt", name)
	}
	return receipt, true, nil
}

// validateNativeModuleLaunch is the Dexus callback; Multidex also invokes the
// same backend verdict before web starts, autostarts and document serving.
func (s *Server) validateNativeModuleLaunch(name string) error {
	if s.consumeLaunchVerificationPass(name) {
		return nil
	}
	return s.validateModuleLaunch(name)
}

type launchVerificationPass struct {
	revision string
	command  string
	workDir  string
	expires  time.Time
}

const launchVerificationPassTTL = 10 * time.Second

func (s *Server) currentLaunchPassSnapshot(name string) (revision, command, workDir string) {
	if s.moduleLineages != nil {
		if lineage, ok := s.moduleLineages.entry(name); ok && !lineage.Tombstoned {
			revision = lineage.Revision
		}
	}
	if s.dexus != nil {
		if cfg, err := s.dexus.GetModuleConfig(name); err == nil && cfg != nil {
			command = cfg.Command
			workDir = cfg.WorkDir
		}
	}
	return revision, command, workDir
}

func (s *Server) grantLaunchVerificationPass(name string) {
	revision, command, workDir := s.currentLaunchPassSnapshot(name)
	s.launchVerifiedMu.Lock()
	if s.launchVerified == nil {
		s.launchVerified = make(map[string]launchVerificationPass)
	}
	s.launchVerified[name] = launchVerificationPass{
		revision: revision,
		command:  command,
		workDir:  workDir,
		expires:  time.Now().Add(launchVerificationPassTTL),
	}
	s.launchVerifiedMu.Unlock()
}

func (s *Server) revokeLaunchVerificationPass(name string) {
	s.launchVerifiedMu.Lock()
	delete(s.launchVerified, name)
	s.launchVerifiedMu.Unlock()
}

func (s *Server) consumeLaunchVerificationPass(name string) bool {
	s.launchVerifiedMu.Lock()
	pass, ok := s.launchVerified[name]
	if ok {
		delete(s.launchVerified, name)
	}
	s.launchVerifiedMu.Unlock()
	if !ok || time.Now().After(pass.expires) {
		return false
	}
	revision, command, workDir := s.currentLaunchPassSnapshot(name)
	return revision == pass.revision && command == pass.command && workDir == pass.workDir
}

func (s *Server) setupRoutes(webFS fs.FS) {
	s.registerDevelopmentStackRoutes(s.mux)
	s.uiLanguagesFS = webFS
	// Multidex management API
	registerProviderMethods(s.mux, map[string]http.HandlerFunc{"GET " + uiLanguagesPath: s.handleUILanguages})
	s.mux.HandleFunc("GET /api/v1/events", s.handleSSE)
	s.mux.HandleFunc("POST /api/v1/debug-ui/actions/{id}/result", s.handleDebugUIActionResult)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/version", s.handleVersion)
	s.mux.HandleFunc("GET /api/v1/update", s.handleSelfUpdateStatus)
	s.mux.HandleFunc("POST /api/v1/update", s.handleSelfUpdateStart)
	s.mux.HandleFunc("POST /api/v1/update/cancel", s.handleSelfUpdateCancel)
	s.mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	// Read-only status of the secret storage.
	s.mux.HandleFunc("GET /api/v1/security/secrets", s.handleSecretStatus)
	// Its write side: retry, forget, the window, settings reset, transfer.
	s.registerSecretStorageRoutes()
	s.mux.HandleFunc("PUT /api/v1/settings", s.handlePutSettings)
	s.mux.HandleFunc("GET /api/v1/ui/preferences", s.handleGetUIPreferences)
	s.mux.HandleFunc("PUT /api/v1/ui/preferences", s.handlePutUIPreferences)
	s.mux.HandleFunc("GET /api/v1/module-groups", s.handleListModuleGroups)
	s.mux.HandleFunc("POST /api/v1/module-groups", s.handleCreateModuleGroup)
	s.mux.HandleFunc("GET /api/v1/module-groups/{id}", s.handleGetModuleGroup)
	s.mux.HandleFunc("PUT /api/v1/module-groups/{id}", s.handleUpdateModuleGroup)
	s.mux.HandleFunc("DELETE /api/v1/module-groups/{id}", s.handleDeleteModuleGroup)
	if s.cfg.BusEnabled() {
		s.setupBusRoutes()
	}
	// External MCP is served only by the explicitly configured MCP listener.
	// The ordinary API must not bypass an empty/disabled mcp_port setting.

	// Admin session for remote browsers (tunnel/LAN): exchanges the admin
	// token for a cookie that EventSource and top-level navigations can
	// carry (see remote_auth.go).
	s.mux.HandleFunc("GET /api/v1/auth/session", s.handleGetAuthSession)
	s.mux.HandleFunc("POST /api/v1/auth/session", s.handlePostAuthSession)
	s.mux.HandleFunc("DELETE /api/v1/auth/session", s.handleDeleteAuthSession)

	// User profile & IAM authentication (see profile_auth.go).
	s.setupProfileRoutes()

	// Dex sharing/store API
	s.mux.HandleFunc("GET /api/v1/sharing", s.handleGetSharing)
	s.mux.HandleFunc("PUT /api/v1/sharing/settings", s.handlePutSharingSettings)
	s.mux.HandleFunc("PUT /api/v1/sharing/apps/{name}", s.handlePutSharingApp)
	s.mux.HandleFunc("GET /api/v1/sharing/export/{name}", s.handleSharingExport)
	s.mux.HandleFunc("POST /api/v1/sharing/remote-catalog", s.handleRemoteCatalog)
	s.mux.HandleFunc("POST /api/v1/sharing/install-remote", s.handleInstallRemote)
	s.mux.HandleFunc("POST /api/v1/sharing/pull-source", s.handlePullRemoteSource)
	s.mux.HandleFunc("GET /api/v1/sharing/sources", s.handleListSources)
	s.mux.HandleFunc("DELETE /api/v1/sharing/sources/{fingerprint}", s.handleDeleteSource)

	// Uniform P2P sharing protocol under /api/v1/p2p/sharing (the core identity,
	// catalog, snapshot, and blob paths a standalone qbox-store exposes). GET
	// endpoints are peer-facing and signed with this node's identity; the POST
	// endpoints are local control (pull/install from a peer, manage trusted peers).
	s.mux.HandleFunc("GET /api/v1/p2p/sharing/identity", s.handleServeP2PIdentity)
	s.mux.HandleFunc("GET /api/v1/p2p/sharing/catalog", s.handleServeP2PCatalog)
	s.mux.HandleFunc("GET /api/v1/p2p/sharing/snapshot", s.handleServeP2PSnapshot)
	s.mux.HandleFunc("GET /api/v1/p2p/sharing/blob/{sha256}", s.handleServeP2PBlob)
	s.mux.HandleFunc("POST /api/v1/p2p/sharing/pull", s.handleP2PPeerCatalog)
	s.mux.HandleFunc("POST /api/v1/p2p/sharing/snapshot", s.handleP2PPeerSnapshot)
	s.mux.HandleFunc("POST /api/v1/p2p/sharing/install", s.handleP2PPeerInstall)
	s.mux.HandleFunc("GET /api/v1/p2p/peers", s.handleListPeers)
	s.mux.HandleFunc("POST /api/v1/p2p/peers/pair", s.handlePairPeer)
	s.mux.HandleFunc("POST /api/v1/p2p/peers/confirm", s.handleConfirmPeer)
	s.mux.HandleFunc("DELETE /api/v1/p2p/peers/{fingerprint}", s.handleDeletePeer)
	s.mux.HandleFunc("GET /api/v1/p2p/authors", s.handleListAuthors)
	s.mux.HandleFunc("POST /api/v1/p2p/authors", s.handleAddAuthor)
	s.mux.HandleFunc("DELETE /api/v1/p2p/authors/{fingerprint}", s.handleDeleteAuthor)

	s.mux.HandleFunc("GET /api/v1/store", s.handleStoreIndex)
	s.mux.HandleFunc("GET /api/v1/store/", s.handleStoreIndex)
	s.mux.HandleFunc("GET /api/v1/store/products", s.handleStoreProducts)
	s.mux.HandleFunc("GET /api/v1/store/{product}/releases", s.handleStoreReleases)
	s.mux.HandleFunc("GET /api/v1/store/{product}/download/{version}/{filename}", s.handleStoreDownload)

	s.registerConversationRoutes(s.mux, "/api/v1/agent")
	s.registerToolPolicyRoutes(s.mux, "/api/v1/agent")
	// Administrative shell projection only; app credentials remain restricted
	// to their owner-scoped cron and agent-instance routes.
	s.mux.HandleFunc("GET /api/v1/schedules", s.handleScheduleOverview)
	s.mux.HandleFunc("GET /api/v1/schedules/runs", s.handleScheduleRuns)
	s.mux.HandleFunc("DELETE /api/v1/schedules/item", s.handleScheduleDelete)
	// Shared provider configuration and capabilities restored in later phases.
	registerProviderMethods(s.mux, map[string]http.HandlerFunc{
		"GET /api/v1/agent/providers":             s.handleAgentState,
		"GET /api/v1/agent/builtin":               s.handleAgentBuiltinStatus,
		"POST /api/v1/agent/builtin/engine":       s.handleAgentBuiltinEngineStart,
		"POST /api/v1/agent/builtin/download":     s.handleAgentBuiltinDownload,
		"POST /api/v1/agent/builtin/load":         s.handleAgentBuiltinLoad,
		"POST /api/v1/agent/builtin/unload":       s.handleAgentBuiltinUnload,
		"POST /api/v1/agent/builtin/stop":         s.handleAgentBuiltinEngineStop,
		"DELETE /api/v1/agent/builtin/cache":      s.handleAgentBuiltinCacheDelete,
		"PUT /api/v1/agent/providers":             s.handleAgentUpsertProvider,
		"PUT /api/v1/agent/provider-order":        s.handleAgentProviderOrder,
		"PUT /api/v1/agent/provider-visibility":   s.handleAgentProviderVisibility,
		"DELETE /api/v1/agent/providers/{id}":     s.handleAgentDeleteProvider,
		"GET /api/v1/agent/providers/{id}/models": s.handleAgentModels,
		"POST /api/v1/agent/models":               s.handleAgentProbeModels,
		"PUT /api/v1/agent/identity":              s.handleAgentIdentity,
	})
	s.mux.HandleFunc("/api/v1/agent/", handleAgentUnavailable)
	s.registerFlowEditorRoutes(s.mux)

	// Module management
	// The trusted shell uses this admin endpoint to mint one opaque capability
	// per iframe navigation. Installed frames cannot call it: appscope rejects
	// their opaque Origin before route dispatch.
	s.mux.HandleFunc("POST /api/v1/app-frames/{name}/capability", s.handleMintAppFrameCapability)
	s.mux.HandleFunc("DELETE /api/v1/app-frames/{name}/capability", s.handleRevokeAppFrameCapability)

	// Scoped self-service for installed apps (see appscope.go / self.go).
	s.mux.HandleFunc("GET /api/v1/self", s.handleSelfIdentity)
	s.mux.HandleFunc("DELETE /api/v1/self/frame", s.handleSelfFrameClose)
	s.mux.HandleFunc("POST /api/v1/self/restart", s.handleSelfRestart)
	s.mux.HandleFunc("POST /api/v1/self/versions/{version}/activate", s.handleSelfActivateVersion)

	s.mux.HandleFunc("GET /api/v1/modules", s.handleListModules)
	s.mux.HandleFunc("POST /api/v1/modules/install", s.handleInstallModule)
	s.mux.HandleFunc("DELETE /api/v1/modules/{name}", s.handleUninstallModule)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/versions", s.handleListModuleVersions)
	// Manual "Delete old versions": a preview and the confirmed deletion.
	s.mux.HandleFunc("GET /api/v1/modules/{name}/versions/prune", s.handleModuleVersionPrunePreview)
	s.mux.HandleFunc("POST /api/v1/modules/{name}/versions/prune", s.handleModuleVersionPrune)
	s.mux.HandleFunc("DELETE /api/v1/modules/{name}/versions/{version}", s.handleDeleteModuleVersion)
	s.mux.HandleFunc("POST /api/v1/modules/{name}/versions/{version}/activate", s.handleActivateModuleVersion)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/versions/{version}/download", s.handleDownloadModuleVersion)
	s.mux.HandleFunc("POST /api/v1/modules/{name}/start", s.handleStartModule)
	s.mux.HandleFunc("POST /api/v1/modules/{name}/stop", s.handleStopModule)
	s.mux.HandleFunc("PUT /api/v1/modules/{name}/autostart", s.handleModuleAutostart)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/logs", s.handleModuleLogs)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/console", s.handleModuleConsoleCapability)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/config", s.handleGetModuleConfig)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/execution", s.handleGetModuleExecution)
	s.mux.HandleFunc("PUT /api/v1/modules/{name}/execution", s.handlePutModuleExecution)
	s.mux.HandleFunc("PUT /api/v1/modules/{name}/config", s.handlePutModuleConfig)
	s.mux.HandleFunc("PUT /api/v1/modules/{name}/group", s.handlePutModuleGroup)
	s.mux.HandleFunc("GET /api/v1/modules/{name}/windows", s.handleGetModuleWindows)
	s.mux.HandleFunc("PUT /api/v1/modules/{name}/windows", s.handlePutModuleWindows)

	// Platform provider proxy (providers.go), registered alongside the /v1/
	// passthrough it carves out of: both of its patterns are strictly more
	// specific than "/v1/", so every other engine path keeps its handler.
	s.setupProviderRoutes()
	s.registerPlexusRoutes()

	// Pass Dexus native API through to the embedded engine
	s.mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		probe := r.Clone(r.Context())
		probe.URL.Path, probe.URL.RawPath = "/health", ""
		s.dexus.ServeHTTP(w, probe)
	})
	s.mux.HandleFunc("/v1/", s.handleDexusRoute)

	// Serve installed modules as static files (for web-only modules)
	// Module static files must not be cached: agent edits reinstall an app in
	// place and the open tab reloads expecting fresh files.
	s.mux.Handle("GET /modules/{name}/{path...}", noCache(http.HandlerFunc(s.handleServeModuleFile)))

	// Serve embedded webapp for everything else. Disable caching so the desktop
	// webview does not keep stale JS modules across rebuilt binaries.
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		jsonErr(w, "unknown API route or unsupported API version", http.StatusNotFound)
	})
	s.mux.Handle("/", noCache(http.FileServer(http.FS(webFS))))
}

// PublishEvent forwards an event to the shared SSE bus. It lets the shell
// process (cmd/app) stream progress to the webapp — e.g. self-update download
// progress — without owning a bus of its own.
func (s *Server) PublishEvent(name string, payload interface{}) {
	s.bus.Publish(name, payload)
}

// ServeHTTP implements http.Handler for testing and embedding.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = s.judgeAdminBearer(normalizeAPIRequest(r))
	if s.serveOpaqueFrameResource(w, r) {
		return
	}
	if target := canonicalShellRedirectURL(r); target != "" {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}
	if shellDocumentRequest(r) {
		setShellDocumentSecurityHeaders(w)
	}
	if serveAppCapabilityPreflight(w, r) {
		return
	}
	if s.moduleDocumentRequest(r) {
		s.setModuleDocumentSecurityHeaders(w, r)
	}
	if isAppCapabilityRoute(r.Method, r.URL.Path) {
		setAppCapabilityCORS(w, r)
	}
	// Classify installed/opaque browser callers before ambient local or remote
	// admin authentication. A valid app capability is sufficient only because
	// appScopeVerdict has already limited it to the frame-facing namespace.
	if status, reason := s.appScopeVerdict(r); status != 0 {
		jsonErr(w, reason, status)
		return
	}
	// appScopeVerdict already made the expensive token/revision and active-frame
	// decision. On a direct module browser Host, reaching this line therefore
	// proves the request matched one of its narrow allowed routes; do not hash
	// signature.json a second time merely to skip ambient admin auth.
	moduleBrowserAuthorized := requestUsesModuleHost(r) && requestLooksLikeBrowser(r) &&
		requestIsLoopback(r) && !requestIsForwarded(r) && requestScheme(r) == "http"
	scopedAuthorized := moduleBrowserAuthorized
	if !scopedAuthorized && r.Header.Get(appTokenHeader) != "" {
		scopedAuthorized = s.credentialAppForRequest(r) != ""
	}
	if !scopedAuthorized && s.requiresAdminToken(r) && !methodIsSafe(r.Method) &&
		!s.validAdminToken(r) && s.remoteAuthorized(r) &&
		(requestFromUntrustedBrowser(r) || !s.validAdminSessionCSRF(r)) {
		jsonErr(w, "unsafe browser administration requires an exact-origin CSRF token", http.StatusForbidden)
		return
	}
	// Admin routes are open only to the trusted local user (see
	// remote_auth.go). Remote clients — including internet clients relayed by
	// a local reverse proxy (which connects from 127.0.0.1 with a public Host
	// and X-Forwarded-* headers) — must present the admin token as a Bearer
	// header or the admin session cookie.
	if !scopedAuthorized && s.requiresAdminToken(r) && !s.remoteAuthorized(r) {
		s.refuseAdmin(w, r, "multidex-admin", s.refusalReason())
		return
	}
	// A client that still has to authenticate never receives the Multidex
	// frontend — not the shell, not one module of its JavaScript. It gets a
	// standalone token form and nothing else, so there is no interface hidden
	// under an overlay for the inspector to reveal.
	if s.serveAdminGate(w, r) {
		return
	}
	s.mux.ServeHTTP(w, r)
}

func requestIsLoopback(r *http.Request) bool {
	host := strings.TrimSpace(r.RemoteAddr)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func remoteAdminRoute(r *http.Request) bool {
	p := r.URL.Path
	if p == "/api/v1/p2p/bus/call" || p == "/api/v1/p2p/bus/registry" {
		return false // authenticated by the paired peer's body signature
	}
	// /api/v1/auth/session is the login endpoint itself (it validates the token
	// in its body); /health and /api/v1/version stay open for probes.
	if p == "/api/v1/health" || p == "/api/v1/version" || p == "/api/v1/auth/session" {
		return false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if strings.HasPrefix(p, "/api/v1/store") ||
			strings.HasPrefix(p, "/api/v1/p2p/sharing/") {
			return false
		}
	}
	return strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/modules/")
}

func (s *Server) validAdminToken(r *http.Request) bool {
	if verdict, judged := r.Context().Value(adminBearerKey{}).(adminBearer); judged {
		return verdict.valid
	}
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) || s.adminToken == "" {
		return false
	}
	provided := []byte(strings.TrimSpace(strings.TrimPrefix(auth, prefix)))
	expected := []byte(s.adminToken)
	return len(provided) == len(expected) && subtle.ConstantTimeCompare(provided, expected) == 1
}

// ── Status / Version ─────────────────────────────────────────────────────────

// apiPort is the port this API is reachable on: the live listener when one is
// bound, the configured port otherwise (tests, or before Serve).
func (s *Server) apiPort() int {
	s.mu.Lock()
	addr := s.listenAddr
	s.mu.Unlock()
	if addr != "" {
		if _, port, err := net.SplitHostPort(addr); err == nil {
			if n, err := strconv.Atoi(port); err == nil && n > 0 {
				return n
			}
		}
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.Port
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	mods := s.dexus.ListModules()
	jsonOK(w, map[string]interface{}{
		"dexus": map[string]interface{}{
			"status":  "running",
			"version": dexussrv.DexusVersion(),
			// The port the engine actually answers on. It runs inside this
			// process, so its own configured port (dexus.yml server.port) is
			// never bound — reporting it sent the UI, and anyone reading it,
			// to a dead address.
			"port": s.apiPort(),
		},
		"modules":           s.enrichModulesWithStoreMetadata(mods),
		"dependency_alerts": s.dependencyAlertSnapshot(),
		// A UI that opens mid-pass learns the current verification state here;
		// the startup_verify event announces its completion.
		"verify": s.startupVerificationState(),
	})
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	up := s.cfg.UpdateProduct
	if up == "" {
		up = "multidex"
	}
	jsonOK(w, map[string]interface{}{
		"version":         s.cfg.Version,
		"api_versions":    []string{"1.0"},
		"update_product":  up,
		"update_package":  s.selfUpdatePackageKind(),
		"platform":        runtime.GOOS + "-" + runtime.GOARCH,
		"update_accepted": s.selfUpdateAccepted(),
	})
}

// ── Settings ─────────────────────────────────────────────────────────────────

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	resp := map[string]interface{}{
		"autostart_modules":       s.cfg.AutostartModules,
		"port":                    s.cfg.Port,
		"open_browser":            s.cfg.OpenBrowser,
		"close_to_tray":           s.cfg.CloseToTray,
		"only_localhost":          s.cfg.OnlyLocalhost,
		"bus_policy_mode":         s.cfg.Bus.PolicyMode,
		"mcp_port":                s.cfg.MCPPort,
		"mcp_publish_frame_tools": s.cfg.MCPPublishesFrameTools(), // compatibility alias
		"mcp_permissions":         s.cfg.MCPPermissions(),
		"debug_port":              s.cfg.DebugPort,
	}
	s.cfgMu.RUnlock()
	s.mcpListenerMu.Lock()
	resp["mcp_port_active"] = s.mcpPort
	s.mcpListenerMu.Unlock()
	jsonOK(w, resp)
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Serialize network/debug changes through persistence. A second request
	// must not restore an older restriction over listeners the first moved.
	_, networkPresent := body["only_localhost"]
	debugRaw, debugPresent := body["debug_port"]
	if networkPresent || debugPresent {
		s.networkSettingsMu.Lock()
		defer s.networkSettingsMu.Unlock()
	}
	desiredDebugPort := 0
	if debugPresent {
		var err error
		desiredDebugPort, err = parseDebugPortValue(debugRaw)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	// Serialize hot MCP updates through persistence, so two settings saves
	// cannot persist an older value over a listener that has already moved.
	_, mcpPortPresent := body["mcp_port"]
	_, mcpFramePresent := body["mcp_publish_frame_tools"]
	_, mcpPermissionsPresent := body["mcp_permissions"]
	if mcpPortPresent || mcpFramePresent || mcpPermissionsPresent {
		s.mcpSettingsMu.Lock()
		defer s.mcpSettingsMu.Unlock()
	}
	if mcpPortPresent {
		if _, err := parseMCPPortValue(body["mcp_port"]); err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if mcpFramePresent {
		if _, ok := body["mcp_publish_frame_tools"].(bool); !ok {
			jsonErr(w, "mcp_publish_frame_tools must be a boolean", http.StatusBadRequest)
			return
		}
	}
	s.cfgMu.RLock()
	previousMCPPermissions := s.cfg.MCPPermissions()
	s.cfgMu.RUnlock()
	desiredMCPPermissions := previousMCPPermissions
	if mcpPermissionsPresent {
		var err error
		desiredMCPPermissions, err = applyMCPPermissionSettings(previousMCPPermissions, body["mcp_permissions"])
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if mcpFramePresent {
		legacyValue := body["mcp_publish_frame_tools"].(bool)
		if fields, ok := body["mcp_permissions"].(map[string]interface{}); ok {
			if explicit, exists := fields["app_api"]; exists && explicit != legacyValue {
				jsonErr(w, "mcp_publish_frame_tools conflicts with mcp_permissions.app_api", http.StatusBadRequest)
				return
			}
		}
		desiredMCPPermissions.AppAPI = legacyValue
	}
	if raw, present := body["close_to_tray"]; present {
		if _, ok := raw.(bool); !ok {
			jsonErr(w, "close_to_tray must be a boolean", http.StatusBadRequest)
			return
		}
	}
	rawBusMode, busModePresent := body["bus_policy_mode"]
	busMode, isText := rawBusMode.(string)
	busMode = strings.TrimSpace(busMode)
	if busModePresent {
		if !isText {
			jsonErr(w, "bus_policy_mode must be a string", http.StatusBadRequest)
			return
		}
		if s.appBus == nil {
			jsonErr(w, "app bus is disabled", http.StatusConflict)
			return
		}
		if err := appbus.CheckPolicyMode(busMode); err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s.cfgMu.RLock()
	oldOnlyLocalhost := s.cfg.OnlyLocalhost
	oldDebugPort := s.cfg.DebugPort
	if !debugPresent {
		desiredDebugPort = oldDebugPort
	}
	desiredMCPPort := s.cfg.MCPPort
	s.cfgMu.RUnlock()
	if mcpPortPresent {
		desiredMCPPort, _ = parseMCPPortValue(body["mcp_port"]) // validated before any settings mutate
	}
	desiredOnlyLocalhost := oldOnlyLocalhost
	if v, ok := body["only_localhost"].(bool); ok {
		desiredOnlyLocalhost = v
	}
	if oldOnlyLocalhost != desiredOnlyLocalhost {
		s.cfgMu.Lock()
		s.cfg.OnlyLocalhost = desiredOnlyLocalhost
		s.cfgMu.Unlock()
		if err := s.rebindForSettings(r.Context(), desiredDebugPort, desiredMCPPort); err != nil {
			s.cfgMu.Lock()
			s.cfg.OnlyLocalhost = oldOnlyLocalhost
			s.cfgMu.Unlock()
			jsonErr(w, "apply network interface: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if desiredOnlyLocalhost {
			s.revokeRemoteFrameSessions()
		}
		if !desiredOnlyLocalhost && strings.TrimSpace(s.adminToken) == "" {
			log.Print("SECURITY WARNING: only_localhost switched off without MULTIDEX_ADMIN_TOKEN; the API now answers the local network without authentication")
		}
	} else {
		if debugPresent {
			if err := s.ApplyDebugPort(desiredDebugPort); err != nil {
				jsonErr(w, "apply debug port: "+err.Error(), http.StatusConflict)
				return
			}
		}
		if mcpPortPresent {
			if err := s.ApplyMCPPort(desiredMCPPort); err != nil {
				if debugPresent {
					_ = s.ApplyDebugPort(oldDebugPort)
				}
				jsonErr(w, "apply MCP port: "+err.Error(), http.StatusConflict)
				return
			}
		}
	}
	if debugPresent {
		s.cfgMu.Lock()
		s.cfg.DebugPort = desiredDebugPort
		s.cfgMu.Unlock()
	}
	if busModePresent {
		if err := s.appBus.SetPolicyMode(busMode); err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.cfgMu.Lock()
		s.cfg.Bus.PolicyMode = busMode
		s.cfgMu.Unlock()
	}
	if mcpPortPresent {
		s.cfgMu.Lock()
		s.cfg.MCPPort = desiredMCPPort
		s.cfgMu.Unlock()
	}
	s.cfgMu.Lock()
	if v, ok := body["open_browser"].(bool); ok {
		s.cfg.OpenBrowser = v
	}
	if v, ok := body["close_to_tray"].(bool); ok {
		s.cfg.CloseToTray = v
	}
	if v, ok := body["autostart_modules"].(bool); ok {
		s.cfg.AutostartModules = v
	}
	mcpPermissionsChanged := false
	if mcpPermissionsPresent || mcpFramePresent {
		mcpPermissionsChanged = s.cfg.MCPPermissions() != desiredMCPPermissions
		s.cfg.MCP.Permissions = &desiredMCPPermissions
		// Keep legacy readers consistent; grouped permissions are authoritative.
		appAPI := desiredMCPPermissions.AppAPI
		s.cfg.MCP.PublishFrameTools = &appAPI
	}
	err := s.cfg.Save()
	s.cfgMu.Unlock()
	if mcpPermissionsChanged {
		s.notifyMCPListChanged()
	}
	if err != nil {
		log.Printf("Warning: could not save config: %v", err)
		jsonErr(w, "settings applied for the current run, but could not be saved: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// parseDebugPortValue accepts the JSON number (or numeric string) the settings
// form sends for debug_port and validates the range. 0 disables the port.
func parseDebugPortValue(raw interface{}) (int, error) {
	var port int
	switch v := raw.(type) {
	case float64:
		port = int(v)
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("debug_port must be a number")
		}
		port = n
	case nil:
		return 0, nil
	default:
		return 0, fmt.Errorf("debug_port must be a number")
	}
	if port < 0 || port > 65535 {
		return 0, fmt.Errorf("debug_port must be between 0 and 65535")
	}
	return port, nil
}
