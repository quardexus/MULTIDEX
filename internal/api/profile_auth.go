// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	defaultProfileAuthURL   = "https://iam.quardexus.com"
	profileSessionFileName  = "profile-session.json"
	maxProfileSessionBytes  = 256 << 10
	maxIAMResponseBytes     = 1 << 20
	profileJWKSCacheTTL     = 5 * time.Minute
	profileProviderCacheTTL = 5 * time.Minute
	profileRefreshLeadTime  = 60 * time.Second
	profileClockSkewLeeway  = 30 * time.Second
	profileOAuthPendingTTL  = 10 * time.Minute
	profileOAuthSignupTTL   = 10 * time.Minute
	profileOAuthLinkTTL     = 15 * time.Minute
	profileJWTIssuer        = "iam-service"
	profileJWTAudience      = "iam-clients"
	// No Multidex feature depends on the account yet, so the session must be fresh exactly when Multidex talks to IAM:
	// a snapshot first confirms a session IAM last confirmed longer ago than this (AUTH-12).
	profileConfirmMaxAge = 60 * time.Second
	// One account action, including refresh, key lookup and its resulting snapshot, shares one minute.
	// The webapp allows five more seconds to receive the local handler's bounded answer.
	profileRequestBudget  = 60 * time.Second
	profileSnapshotBudget = profileRequestBudget
	// A background refresh after a lost answer stays short. With the initial minute and the delays below,
	// both retries finish within 97 s, inside IAM's 120 s reuse grace (AUTH-08).
	profileRetryCallTimeout = 10 * time.Second
	// MULTIDEX_PROFILE_BROWSER=off keeps the system browser closed: oauth/start only returns authorize_url, for
	// black-box runs that follow it themselves.
	profileBrowserEnv = "MULTIDEX_PROFILE_BROWSER"
)

// profileRefreshRetryDelays pace the background refreshes after an answer that may have been lost (no answer, a
// timeout, a server error): IAM accepts the just-rotated refresh token once more within 120 s of the rotation.
var profileRefreshRetryDelays = []time.Duration{2 * time.Second, 15 * time.Second}

// profileTimer is the part of *time.Timer the refresh retry uses; tests drive their own timers.
type profileTimer interface{ Stop() bool }

func defaultProfileAfterFunc(d time.Duration, f func()) profileTimer { return time.AfterFunc(d, f) }

var (
	profileUsernameRe    = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*$`)
	profileProviderKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

type profileUserInfo struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	// HasPassword is nil when IAM did not say (an older IAM); false for an account created through OAuth
	// whose owner has not set a password yet.
	HasPassword *bool    `json:"has_password,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	Name        string   `json:"name,omitempty"`
	Avatar      string   `json:"avatar,omitempty"`
}

type profileOAuthProvider struct {
	Key   string `json:"key"`
	Title string `json:"title"`
}

type profileOAuthProfile struct {
	Provider string `json:"provider,omitempty"`
	Email    string `json:"email,omitempty"`
	Name     string `json:"name,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
}

type profileOAuthPublicState struct {
	// Status: "idle", "pending" (waiting for the browser), "exchanging" (the browser came back; Multidex is asking
	// IAM), "username_required", "link_code_required", "completed" or "error".
	Status   string `json:"status"`
	FlowID   string `json:"flow_id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Error    string `json:"error,omitempty"`
	// ErrorCode lets the dialog say a known failure in the user's language (account_exists, code_not_sent,
	// token_unverifiable, iam_unreachable…); Error stays the untranslated text.
	ErrorCode    string               `json:"error_code,omitempty"`
	AuthorizeURL string               `json:"authorize_url,omitempty"`
	Profile      *profileOAuthProfile `json:"profile,omitempty"`
	// EmailHint (masked) and CodeSent describe the code mailed to an existing account in link_code_required.
	EmailHint string `json:"email_hint,omitempty"`
	CodeSent  *bool  `json:"code_sent,omitempty"`
}

type profileSnapshot struct {
	ProfileEpoch   uint64 `json:"profile_epoch"`
	Authenticated  bool   `json:"authenticated"`
	AuthBaseURL    string `json:"auth_base_url"`
	TestMode       bool   `json:"test_mode"`
	Offline        bool   `json:"offline"`
	SessionExpired bool   `json:"session_expired,omitempty"`
	// TokenUnverifiable: IAM answered the last refresh, but Multidex could not verify the token it issued (issuer,
	// audience, signature or key). That is a different trouble from an unreachable IAM and is said differently.
	TokenUnverifiable bool `json:"token_unverifiable,omitempty"`
	// SessionStorageError: the session file does not match the session in memory. Signed in, it could not be
	// saved; signed out, the saved session could not be removed from SessionFile.
	SessionStorageError bool                    `json:"session_storage_error,omitempty"`
	SessionFile         string                  `json:"session_file,omitempty"`
	IAMReachable        bool                    `json:"iam_reachable"`
	InvitesEnabled      bool                    `json:"invites_enabled,omitempty"`
	InviteRequired      bool                    `json:"invite_required,omitempty"`
	PasswordMinLength   int                     `json:"password_min_length,omitempty"`
	User                *profileUserInfo        `json:"user,omitempty"`
	Providers           []profileOAuthProvider  `json:"providers"`
	OAuth               profileOAuthPublicState `json:"oauth"`
	// Publisher is this installation's publisher key as the account sees it
	// (attested to @name, or why not).
	Publisher *publisherAttestationView `json:"publisher,omitempty"`
}

type profileSessionFile struct {
	Version  int                             `json:"version"`
	Sessions map[string]profileStoredSession `json:"sessions"`
}

type profileStoredSession struct {
	RefreshToken string          `json:"refresh_token"`
	User         profileUserInfo `json:"user"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type profileOAuthFlow struct {
	FlowID        string
	Intent        uint64
	Provider      string
	State         string
	CodeVerifier  string
	AuthorizeURL  string
	Status        string // "pending", "exchanging", "username_required", "link_code_required", "completed", "error"
	Error         string
	ErrorCode     string
	SignupToken   string
	SignupBinding string
	LinkToken     string
	LinkBinding   string
	EmailHint     string
	CodeSent      bool
	Profile       *profileOAuthProfile
	ExpiresAt     time.Time
}

type accountLifecycle struct {
	accountGen uint64
	userID     string
}

type profileAuthManager struct {
	baseURL      string
	testMode     bool
	storePath    string
	styleCache   *profileStyleCache
	httpClient   *http.Client
	openBrowser  func(string) error
	now          func() time.Time
	afterFunc    func(time.Duration, func()) profileTimer
	publishEvent func(name string, payload interface{})

	// snapshotBudget bounds one snapshot; retryDelays and retryTimeout pace the background refresh after an answer
	// that may have been lost.
	snapshotBudget time.Duration
	requestBudget  time.Duration
	retryDelays    []time.Duration
	retryTimeout   time.Duration

	// refreshSlot lets one refresh run at a time (IAM rotates the refresh token on every use); waiting for it
	// honours the waiter's deadline.
	refreshSlot chan struct{}

	mu                sync.Mutex
	loaded            bool
	refreshToken      string
	accessToken       string
	accessExpiresAt   time.Time
	user              *profileUserInfo
	offline           bool
	sessionExpired    bool
	tokenUnverifiable bool
	// sessionGen moves on with every committed or cleared session. A refresh applies its answer only under the
	// generation it started with, so it never writes a session back after Sign out and never wipes a session an
	// email or password change has just committed (AUTH-07).
	sessionGen uint64
	// authIntent tracks the latest interactive auth boundary (login, register, verify-email, OAuth start,
	// explicit cancel, logout). Late auth completions with an older intent are rejected atomically.
	authIntent uint64
	// accountGen moves only when the signed-in account lifecycle changes (interactive sign-in, logout, or
	// session expiry). Ordinary same-account token refreshes keep accountGen unchanged so in-flight
	// account mutations of the same account survive refresh while cross-account and A->B->A races are rejected.
	accountGen uint64
	// expiredOrigin records the exact accountLifecycle whose refresh token was automatically expired by IAM
	// (not explicit logout). An in-flight same-account email/password change that caused IAM to revoke the
	// old refresh token may still commit its freshly issued token pair over this expired state.
	expiredOrigin accountLifecycle
	// confirmedAt is when IAM last issued this session's tokens.
	confirmedAt time.Time
	// storageFailed: the session file does not match memory (a write failed, or the removal after sign-out did).
	storageFailed bool
	// sessionLocked is why the saved session could not be opened here (its refresh token is sealed with a key
	// of another computer, or the file cannot be read); lockedUser is who was signed in, when the file says it.
	sessionLocked     error
	sessionLockedFile string
	lockedUser        *profileUserInfo
	// retryTimer is the one pending background refresh; retrySeq invalidates a timer that was stopped or replaced.
	retryTimer       profileTimer
	retrySeq         uint64
	refreshFailedSeq uint64

	jwksMu        sync.Mutex
	jwksKeys      map[string]*ecdsa.PublicKey
	jwksFetchedAt time.Time

	providersMu        sync.Mutex
	providers          []profileOAuthProvider
	invitesEnabled     bool
	inviteRequired     bool
	passwordMinLength  int
	providersFetchedAt time.Time
	iamReachable       bool
	iamProbed          bool
	probeSeq           uint64
	probeAppliedSeq    uint64
	iamAnsweredSeq     uint64

	oauthMu   sync.Mutex
	oauthFlow *profileOAuthFlow

	// Publisher attestation hooks (publisher_attestation.go), set once before
	// the server serves: after an interactive sign-in, after a refresh applied
	// a new pair, after sign-out; publisherView feeds the snapshot.
	onSignIn      func()
	onRefresh     func(*profileUserInfo)
	onSignOut     func()
	publisherView func() publisherAttestationView

	// warmTitlesOnSignIn caches the titles right after an interactive sign-in (the server turns it on); background
	// holds that work so tests can wait for it.
	warmTitlesOnSignIn bool
	background         sync.WaitGroup
}

// WithAuthService configures the IAM authentication service endpoint and
// whether Multidex runs in --auth-test mode.
func WithAuthService(baseURL string, testMode bool) ServerOption {
	return func(s *Server) {
		s.authServiceURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
		s.authTestMode = testMode
	}
}

func newProfileAuthManager(baseURL string, testMode bool, securityDir string, publish func(string, interface{})) *profileAuthManager {
	normalized := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if normalized == "" {
		normalized = defaultProfileAuthURL
	}
	storePath := ""
	if strings.TrimSpace(securityDir) != "" {
		storePath = filepath.Join(securityDir, profileSessionFileName)
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:       profileRequestBudget,
			KeepAlive:     30 * time.Second,
			FallbackDelay: 150 * time.Millisecond,
		}).DialContext,
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   profileRequestBudget,
		ExpectContinueTimeout: 1 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   profileRequestBudget,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &profileAuthManager{
		baseURL:        normalized,
		testMode:       testMode,
		storePath:      storePath,
		styleCache:     newProfileStyleCache(securityDir),
		httpClient:     client,
		openBrowser:    openExternalBrowserURL,
		now:            time.Now,
		afterFunc:      defaultProfileAfterFunc,
		publishEvent:   publish,
		snapshotBudget: profileSnapshotBudget,
		requestBudget:  profileRequestBudget,
		retryDelays:    append([]time.Duration(nil), profileRefreshRetryDelays...),
		retryTimeout:   profileRetryCallTimeout,
		refreshSlot:    make(chan struct{}, 1),
	}
}

func normalizeProfileUsername(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if strings.HasPrefix(u, "@") {
		u = u[1:]
	}
	u = strings.ToLower(u)
	if len(u) < 1 || len(u) > 16 {
		return "", fmt.Errorf("username must be between 1 and 16 characters")
	}
	if !profileUsernameRe.MatchString(u) {
		return "", fmt.Errorf("username may contain only lowercase Latin letters (a-z), digits (0-9), and single dots between them")
	}
	return u, nil
}

func normalizeProfileLogin(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(v, "@") && !strings.Contains(v[1:], "@") {
		v = v[1:]
	}
	if v == "" {
		return "", fmt.Errorf("email or username is required")
	}
	if len(v) > 255 {
		return "", fmt.Errorf("login identifier is too long")
	}
	return v, nil
}

// profileSessionKind names the session file in the migration journal.
const profileSessionKind = "profile"

// The session file of 0.7 (profile-session.json) is sealed as a whole. The
// new generation (profile-session.v2.json) is open:
// the IAM address and the user are readable, only each refresh token is
// sealed with the data key. Another computer therefore still knows who was
// signed in, and a token it cannot open stays in the file untouched until a
// new sign-in to that address replaces it.
const (
	profileSessionVersionSealed = 1
	profileSessionVersionOpen   = 2
)

// sessionFile is the session file of the current generation.
func (m *profileAuthManager) sessionFile(upgraded bool) string {
	if upgraded && m.storePath != "" {
		return securematerial.NewFilePath(m.storePath)
	}
	return m.storePath
}

// currentSessionFile is the file the snapshot names.
func (m *profileAuthManager) currentSessionFile() string {
	return m.sessionFile(securematerial.KindUpgraded(profileSessionKind))
}

// readSessionFile reads the session file of a generation. In the open file
// the refresh tokens stay sealed; the caller opens the one it needs.
func (m *profileAuthManager) readSessionFile(upgraded bool) (profileSessionFile, error) {
	var raw []byte
	var err error
	want := profileSessionVersionSealed
	if upgraded {
		want = profileSessionVersionOpen
		raw, err = securematerial.ReadBounded(m.sessionFile(true), maxProfileSessionBytes)
	} else {
		raw, err = securematerial.Read(m.storePath, maxProfileSessionBytes)
	}
	if err != nil {
		return profileSessionFile{}, err
	}
	var file profileSessionFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Version != want {
		return profileSessionFile{}, fmt.Errorf("%s has an unknown format", filepath.Base(m.sessionFile(upgraded)))
	}
	return file, nil
}

func (m *profileAuthManager) loadLocked() {
	if m.loaded {
		return
	}
	m.loaded = true
	if m.storePath == "" {
		return
	}
	_ = securematerial.AccessSecretFiles(profileSessionKind, func(upgraded bool) error {
		m.sessionLocked, m.lockedUser = nil, nil
		m.sessionLockedFile = filepath.Base(m.sessionFile(upgraded))
		file, err := m.readSessionFile(upgraded)
		if err != nil {
			if !securematerial.IsMissing(err) {
				m.sessionLocked = err
			}
			return nil
		}
		stored, ok := file.Sessions[m.baseURL]
		if !ok || strings.TrimSpace(stored.RefreshToken) == "" {
			return nil
		}
		token := stored.RefreshToken
		if upgraded {
			plain, err := securematerial.Open(token)
			if err != nil {
				// Signed in on another computer or for another user: who it
				// was stays known, the session itself must be renewed here.
				userCopy := stored.User
				m.sessionLocked, m.lockedUser = err, &userCopy
				return nil
			}
			token = string(plain)
		}
		userCopy := stored.User
		m.refreshToken = token
		m.user = &userCopy
		return nil
	})
}

// errProfileSessionUnreadable: the session file exists but cannot be read. It keeps the sessions of every IAM
// address, so it is never rebuilt from scratch: that would silently drop the others (AUTH-11).
var errProfileSessionUnreadable = errors.New("the profile session file cannot be read")

func (m *profileAuthManager) persistSession(refreshToken string, user *profileUserInfo) error {
	if m.storePath == "" {
		return nil
	}
	return securematerial.AccessSecretFiles(profileSessionKind, func(upgraded bool) error {
		return m.persistSessionIn(upgraded, refreshToken, user)
	})
}

func (m *profileAuthManager) persistSessionIn(upgraded bool, refreshToken string, user *profileUserInfo) error {
	path := m.sessionFile(upgraded)
	file := profileSessionFile{
		Version:  profileSessionVersionSealed,
		Sessions: map[string]profileStoredSession{},
	}
	if upgraded {
		file.Version = profileSessionVersionOpen
	}
	existing, err := m.readSessionFile(upgraded)
	switch {
	case err == nil:
		if existing.Sessions != nil {
			file.Sessions = existing.Sessions
		}
	case securematerial.IsMissing(err):
	default:
		return fmt.Errorf("%w: %s was left unchanged: %v", errProfileSessionUnreadable, path, err)
	}
	if strings.TrimSpace(refreshToken) == "" || user == nil {
		delete(file.Sessions, m.baseURL)
		if len(file.Sessions) == 0 {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
	} else {
		token := refreshToken
		if upgraded {
			if token, err = securematerial.SealValue([]byte(refreshToken)); err != nil {
				return err
			}
		}
		file.Sessions[m.baseURL] = profileStoredSession{
			RefreshToken: token,
			User:         *user,
			UpdatedAt:    m.now().UTC(),
		}
	}
	encoded, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if upgraded {
		return securematerial.AtomicWrite(path, encoded, maxProfileSessionBytes)
	}
	return securematerial.WriteLegacy(path, encoded, maxProfileSessionBytes)
}

// profileSessionMigration converts the sealed 0.7 session file into the open
// one for the one-time migration; a file that cannot be opened is kept.
func profileSessionMigration(storePath string) securematerial.MigrationStep {
	return securematerial.MigrationStep{Kind: profileSessionKind, OldPath: storePath, Convert: func(oldRaw []byte) (securematerial.MigrationOutcome, error) {
		plain, err := securematerial.OpenEnvelope(oldRaw)
		if err != nil {
			if securematerial.IsLocked(err) || securematerial.IsCorrupt(err) {
				return securematerial.OutcomeKept, nil
			}
			return "", err
		}
		var file profileSessionFile
		if json.Unmarshal(plain, &file) != nil || file.Version != profileSessionVersionSealed {
			return securematerial.OutcomeKept, nil
		}
		tokens := make(map[string]string, len(file.Sessions))
		for address, session := range file.Sessions {
			tokens[address] = session.RefreshToken
			sealed, err := securematerial.SealValue([]byte(session.RefreshToken))
			if err != nil {
				return "", err
			}
			session.RefreshToken = sealed
			file.Sessions[address] = session
		}
		file.Version = profileSessionVersionOpen
		encoded, err := json.Marshal(file)
		if err != nil {
			return "", err
		}
		newPath := securematerial.NewFilePath(storePath)
		if err := securematerial.AtomicWrite(newPath, encoded, maxProfileSessionBytes); err != nil {
			return "", err
		}
		raw, err := securematerial.ReadBounded(newPath, maxProfileSessionBytes)
		if err != nil {
			return "", err
		}
		var verified profileSessionFile
		if json.Unmarshal(raw, &verified) != nil || verified.Version != profileSessionVersionOpen || len(verified.Sessions) != len(tokens) {
			return "", errors.New("the new session file does not read back")
		}
		for address, session := range verified.Sessions {
			opened, err := securematerial.Open(session.RefreshToken)
			if err != nil || string(opened) != tokens[address] {
				return "", fmt.Errorf("the session of %s does not read back", address)
			}
		}
		return securematerial.OutcomeConverted, nil
	}}
}

// lockedSession reports a saved session whose refresh token cannot be
// opened here, or a session file that cannot be read, for the security
// status.
func (m *profileAuthManager) lockedSession() (securematerial.LockedSecrets, *profileUserInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	report := securematerial.LockedSecrets{Kind: profileSessionKind, File: filepath.Base(m.currentSessionFile())}
	if m.sessionLocked == nil {
		// After the migration a sealed 0.7 session file that could not be
		// opened stays next to the new one; while no session replaced it, the
		// sign-in it held is locked.
		if m.refreshToken == "" && m.storePath != "" && securematerial.KindUpgraded(profileSessionKind) {
			if _, err := securematerial.Read(m.storePath, maxProfileSessionBytes); err != nil && !securematerial.IsMissing(err) {
				report.File = filepath.Base(m.storePath)
				report.WholeFile = true
				report.Count(err)
			}
		}
		return report, nil
	}
	report.Count(m.sessionLocked)
	report.WholeFile = m.lockedUser == nil
	if m.sessionLockedFile != "" {
		report.File = m.sessionLockedFile
	}
	var user *profileUserInfo
	if m.lockedUser != nil {
		copied := *m.lockedUser
		user = &copied
	}
	return report, user
}

func errProfileAuthSuperseded() *iamError {
	return &iamError{
		HTTPStatus: http.StatusConflict,
		Code:       "auth_superseded",
		Message:    "Sign-in was cancelled or replaced by a newer session.",
	}
}

func errProfileSessionChanged() *iamError {
	return &iamError{
		HTTPStatus: http.StatusConflict,
		Code:       "session_changed",
		Message:    "Your account session changed before this action completed.",
	}
}

func (m *profileAuthManager) beginAuthIntent() uint64 {
	m.mu.Lock()
	m.authIntent++
	intent := m.authIntent
	m.mu.Unlock()
	return intent
}

func (m *profileAuthManager) invalidateAuthIntent() {
	m.mu.Lock()
	m.authIntent++
	m.mu.Unlock()
}

func (m *profileAuthManager) captureAccountLifecycle() (accountLifecycle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	if m.refreshToken == "" || m.user == nil {
		return accountLifecycle{}, false
	}
	return accountLifecycle{accountGen: m.accountGen, userID: m.user.ID}, true
}

func (m *profileAuthManager) isAccountLifecycleCurrent(origin accountLifecycle) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	return m.refreshToken != "" && m.user != nil && m.accountGen == origin.accountGen && m.user.ID == origin.userID
}

// commitInteractiveSession stores a sign-in or sign-up pair only if intent is still the latest interactive
// auth intent. Returning applied=false means a cancel, logout, or newer sign-in won; nothing is persisted
// and onSignIn is not fired.
func (m *profileAuthManager) commitInteractiveSession(intent uint64, accessToken, refreshToken string, apiUser *iamUserPayload, oauthProfile *iamOAuthProfilePayload, claims *verifiedJWTClaims) (*profileUserInfo, bool, error) {
	user, applied, err := m.commitSessionWithGuard(accessToken, refreshToken, apiUser, oauthProfile, claims, true, func() bool {
		return m.authIntent == intent
	})
	if err == nil && applied {
		m.warmTitles()
		if m.onSignIn != nil {
			// A sign-in of the last minutes lets IAM bind a new publisher key.
			m.onSignIn()
		}
	}
	return user, applied, err
}

// commitOAuthSession atomically verifies both the active OAuth flow (ID, expectedStatus, intent) and the
// manager's authIntent before storing the session and updating/clearing the flow (lock order: oauthMu -> mu).
func (m *profileAuthManager) commitOAuthSession(flowID, expectedStatus string, intent uint64, clearFlow bool, accessToken, refreshToken string, apiUser *iamUserPayload, oauthProfile *iamOAuthProfilePayload, claims *verifiedJWTClaims) (*profileUserInfo, bool, error) {
	m.oauthMu.Lock()
	if m.oauthFlow == nil || m.oauthFlow.FlowID != flowID || m.oauthFlow.Status != expectedStatus || m.oauthFlow.Intent != intent {
		m.oauthMu.Unlock()
		return nil, false, nil
	}
	user, applied, err := m.commitSessionWithGuard(accessToken, refreshToken, apiUser, oauthProfile, claims, true, func() bool {
		return m.authIntent == intent
	})
	if err == nil && applied {
		if clearFlow {
			m.oauthFlow = nil
		} else if m.oauthFlow != nil && m.oauthFlow.FlowID == flowID {
			m.oauthFlow.Status = "completed"
			m.oauthFlow.AuthorizeURL = ""
			m.oauthFlow.Error = ""
			m.oauthFlow.ErrorCode = ""
		}
	}
	m.oauthMu.Unlock()
	if err == nil && applied {
		m.warmTitles()
		if m.onSignIn != nil {
			m.onSignIn()
		}
	}
	return user, applied, err
}

// signedInUser returns the signed-in account, or nil.
func (m *profileAuthManager) signedInUser() *profileUserInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	if m.refreshToken == "" || m.user == nil {
		return nil
	}
	user := *m.user
	return &user
}

// commitSession stores a token pair IAM has just issued and starts a new session generation. A refresh passes the
// generation it started under (onlyGen): its pair is dropped, and applied is false, when a sign-out, a sign-in or an
// account change committed another session meanwhile. A session file that cannot be written leaves the session in
// memory for this run; the snapshot reports it. The error is only for an answer without a usable session.
func (m *profileAuthManager) commitSession(accessToken, refreshToken string, apiUser *iamUserPayload, oauthProfile *iamOAuthProfilePayload, claims *verifiedJWTClaims, onlyGen *uint64) (user *profileUserInfo, applied bool, err error) {
	var guard func() bool
	if onlyGen != nil {
		gen := *onlyGen
		guard = func() bool { return m.sessionGen == gen }
	}
	return m.commitSessionWithGuard(accessToken, refreshToken, apiUser, oauthProfile, claims, false, guard)
}

func (m *profileAuthManager) commitSessionWithGuard(accessToken, refreshToken string, apiUser *iamUserPayload, oauthProfile *iamOAuthProfilePayload, claims *verifiedJWTClaims, bumpAccount bool, allow func() bool) (user *profileUserInfo, applied bool, err error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, false, fmt.Errorf("authentication service did not return a refresh token")
	}
	merged := mergeProfileUser(claims.User, apiUser, oauthProfile)
	if merged.Username == "" && merged.Email == "" {
		return nil, false, fmt.Errorf("verified token does not carry user identity")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if allow != nil && !allow() {
		return nil, false, nil
	}
	m.loaded = true
	// Preserve previously known display name/avatar when a refresh JWT does not carry them.
	if m.user != nil && m.user.ID == merged.ID {
		if merged.Name == "" {
			merged.Name = m.user.Name
		}
		if merged.Avatar == "" {
			merged.Avatar = m.user.Avatar
		}
		if merged.HasPassword == nil && m.user.HasPassword != nil {
			known := *m.user.HasPassword
			merged.HasPassword = &known
		}
	}
	m.bumpSessionLocked()
	if bumpAccount {
		m.accountGen++
	}
	userCopy := merged
	m.refreshToken = refreshToken
	m.accessToken = accessToken
	m.accessExpiresAt = claims.ExpiresAt
	m.user = &userCopy
	m.offline = false
	m.sessionExpired = false
	m.expiredOrigin = accountLifecycle{}
	m.tokenUnverifiable = false
	m.confirmedAt = m.now()
	if persistErr := m.persistSession(refreshToken, &userCopy); persistErr != nil {
		m.storageFailed = true
		log.Printf("profile: the session for %s stays in memory only, it could not be saved: %v", m.baseURL, persistErr)
	} else {
		// The saved session that could not be opened here was replaced.
		m.storageFailed = false
		m.sessionLocked, m.lockedUser = nil, nil
	}
	result := userCopy
	return &result, true, nil
}

// bumpSessionLocked starts a new session generation and drops the pending background refresh of the old one.
func (m *profileAuthManager) bumpSessionLocked() {
	m.sessionGen++
	m.stopRefreshRetryLocked()
}

// clearSessionLocked forgets the session in memory and on disk. When the file cannot be rewritten it is removed
// instead, so no refresh token stays on disk after Sign out; when even that fails the snapshot reports it (AUTH-11).
func (m *profileAuthManager) clearSessionLocked(expired bool) {
	var prev accountLifecycle
	if expired && m.user != nil {
		prev = accountLifecycle{accountGen: m.accountGen, userID: m.user.ID}
	}
	m.loaded = true
	m.bumpSessionLocked()
	m.authIntent++
	m.accountGen++
	m.expiredOrigin = prev
	m.refreshToken = ""
	m.accessToken = ""
	m.accessExpiresAt = time.Time{}
	m.user = nil
	m.offline = false
	m.tokenUnverifiable = false
	m.sessionExpired = expired
	m.confirmedAt = time.Time{}
	err := m.persistSession("", nil)
	if err == nil {
		m.storageFailed = false
		m.sessionLocked, m.lockedUser = nil, nil
		return
	}
	current := m.currentSessionFile()
	log.Printf("profile: could not remove the session for %s from %s (%v); removing the whole file", m.baseURL, current, err)
	if removeErr := os.Remove(current); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		m.storageFailed = true
		log.Printf("profile: the session file %s could not be removed either: %v", current, removeErr)
		return
	}
	m.storageFailed = false
	m.sessionLocked, m.lockedUser = nil, nil
}

// expireSessionIfCurrent ends the session IAM refused, unless another session was committed meanwhile.
func (m *profileAuthManager) expireSessionIfCurrent(gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionGen != gen || m.refreshToken == "" {
		return false
	}
	m.clearSessionLocked(true)
	return true
}

// refreshFailedIfCurrent records a refresh that brought no new session. When IAM may have rotated the token and
// the answer got lost on the way (no answer, a timeout, a server error), the refresh runs again in the background
// while IAM still accepts the old token once more (AUTH-08).
func (m *profileAuthManager) refreshFailedIfCurrent(gen uint64, answerMayBeLost bool, attempt int) {
	m.mu.Lock()
	if m.sessionGen != gen || m.refreshToken == "" {
		m.mu.Unlock()
		return
	}
	wasOffline := m.offline
	m.offline = true
	m.tokenUnverifiable = false
	m.refreshFailedSeq++
	if answerMayBeLost {
		m.scheduleRefreshRetryLocked(gen, attempt)
	}
	m.mu.Unlock()
	if !wasOffline {
		m.notifyProfileChanged()
	}
}

// tokenUnverifiableIfCurrent records an answer whose token did not verify: IAM is reachable, its token is not
// accepted (AUTH-09).
func (m *profileAuthManager) tokenUnverifiableIfCurrent(gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionGen != gen || m.refreshToken == "" {
		return
	}
	m.offline = false
	m.tokenUnverifiable = true
}

// scheduleRefreshRetryLocked arms the one pending background refresh. attempt counts the retries already made.
func (m *profileAuthManager) scheduleRefreshRetryLocked(gen uint64, attempt int) {
	if m.retryTimer != nil || attempt < 0 || attempt >= len(m.retryDelays) || m.afterFunc == nil {
		return
	}
	m.retrySeq++
	seq := m.retrySeq
	m.retryTimer = m.afterFunc(m.retryDelays[attempt], func() { m.retryRefresh(gen, attempt+1, seq) })
}

func (m *profileAuthManager) stopRefreshRetryLocked() {
	m.retrySeq++
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
}

// retryRefresh is the background refresh after a lost answer. It runs only while the session it was armed for is
// still the current one and still offline; Sign out, a new sign-in or a successful refresh cancel it.
func (m *profileAuthManager) retryRefresh(gen uint64, attempt int, seq uint64) {
	m.mu.Lock()
	if m.retrySeq != seq {
		m.mu.Unlock()
		return
	}
	m.retryTimer = nil
	current := m.sessionGen == gen && m.offline && m.refreshToken != ""
	m.mu.Unlock()
	if !current {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.retryTimeout)
	defer cancel()
	m.refreshSession(ctx, refreshOptions{force: true, attempt: attempt, retryGen: &gen})
}

func (m *profileAuthManager) currentOAuthPublicState() profileOAuthPublicState {
	m.oauthMu.Lock()
	defer m.oauthMu.Unlock()
	if m.oauthFlow == nil {
		return profileOAuthPublicState{Status: "idle"}
	}
	if !m.oauthFlow.ExpiresAt.IsZero() && m.now().After(m.oauthFlow.ExpiresAt) && m.oauthFlow.Status != "completed" {
		m.oauthFlow = nil
		return profileOAuthPublicState{Status: "idle"}
	}
	state := profileOAuthPublicState{
		Status:       m.oauthFlow.Status,
		FlowID:       m.oauthFlow.FlowID,
		Provider:     m.oauthFlow.Provider,
		Error:        m.oauthFlow.Error,
		ErrorCode:    m.oauthFlow.ErrorCode,
		AuthorizeURL: m.oauthFlow.AuthorizeURL,
	}
	if m.oauthFlow.Profile != nil {
		p := *m.oauthFlow.Profile
		state.Profile = &p
	}
	if m.oauthFlow.Status == "link_code_required" {
		state.EmailHint = m.oauthFlow.EmailHint
		sent := m.oauthFlow.CodeSent
		state.CodeSent = &sent
	}
	return state
}

func (m *profileAuthManager) notifyProfileChanged() {
	if m.publishEvent == nil {
		return
	}
	m.mu.Lock()
	m.loadLocked()
	var userCopy *profileUserInfo
	if m.user != nil {
		u := *m.user
		userCopy = &u
	}
	authenticated := m.refreshToken != "" && userCopy != nil
	offline := m.offline
	expired := m.sessionExpired
	unverifiable := m.tokenUnverifiable
	storageFailed := m.storageFailed
	epoch := m.sessionGen
	m.mu.Unlock()
	payload := map[string]interface{}{
		"profile_epoch":      epoch,
		"authenticated":      authenticated,
		"auth_base_url":      m.baseURL,
		"test_mode":          m.testMode,
		"offline":            offline,
		"iam_reachable":      !offline,
		"session_expired":    expired,
		"token_unverifiable": unverifiable,
		"user":               userCopy,
	}
	if storageFailed {
		payload["session_storage_error"] = true
		payload["session_file"] = m.currentSessionFile()
	}
	m.publishEvent("profile_changed", payload)
}

func (m *profileAuthManager) notifyOAuthUpdate() {
	if m.publishEvent == nil {
		return
	}
	m.publishEvent("profile_oauth_update", m.currentOAuthPublicState())
}

// ── IAM HTTP client & JWKS verification ──────────────────────────────────────

type iamError struct {
	HTTPStatus int
	Code       string
	Message    string
	Email      string
	RetryAfter int
	NetworkErr bool
}

func (e *iamError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return e.Code
	}
	return fmt.Sprintf("IAM returned HTTP %d", e.HTTPStatus)
}

type iamUserPayload struct {
	ID            json.RawMessage `json:"id"`
	Email         string          `json:"email"`
	EmailVerified bool            `json:"email_verified"`
	HasPassword   *bool           `json:"has_password"`
	Username      string          `json:"username"`
	Roles         []string        `json:"roles"`
}

type iamOAuthProfilePayload struct {
	Provider string `json:"provider"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Avatar   string `json:"avatar"`
}

type iamAuthResponse struct {
	Success              bool                    `json:"success"`
	Token                string                  `json:"token"`
	AccessToken          string                  `json:"access_token"`
	RefreshToken         string                  `json:"refresh_token"`
	ExpiresIn            int                     `json:"expires_in"`
	VerificationRequired bool                    `json:"verification_required"`
	Message              string                  `json:"message"`
	Error                string                  `json:"error"`
	ErrorCode            string                  `json:"error_code"`
	Email                string                  `json:"email"`
	CurrentEmail         string                  `json:"current_email"`
	Step                 string                  `json:"step"`
	RetryAfter           int                     `json:"retry_after"`
	User                 *iamUserPayload         `json:"user"`
	OAuthProfile         *iamOAuthProfilePayload `json:"oauth_profile"`
	Profile              *iamOAuthProfilePayload `json:"profile"`
	SignupToken          string                  `json:"signup_token"`
	SignupBinding        string                  `json:"signup_binding"`
	LinkToken            string                  `json:"link_token"`
	LinkBinding          string                  `json:"link_binding"`
	EmailHint            string                  `json:"email_hint"`
	CodeSent             *bool                   `json:"code_sent"`
}

func rawJSONIDString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	var asInt int64
	if json.Unmarshal(raw, &asInt) == nil {
		return strconv.FormatInt(asInt, 10)
	}
	return trimmed
}

func mergeProfileUser(jwtUser profileUserInfo, apiUser *iamUserPayload, oauthProfile *iamOAuthProfilePayload) profileUserInfo {
	out := jwtUser
	if apiUser != nil {
		if out.ID == "" {
			out.ID = rawJSONIDString(apiUser.ID)
		}
		if out.Username == "" {
			out.Username = strings.ToLower(strings.TrimSpace(apiUser.Username))
		}
		if out.Email == "" {
			out.Email = strings.ToLower(strings.TrimSpace(apiUser.Email))
		}
		if !out.EmailVerified && apiUser.EmailVerified {
			out.EmailVerified = true
		}
		if len(out.Roles) == 0 && len(apiUser.Roles) > 0 {
			out.Roles = append([]string(nil), apiUser.Roles...)
		}
		if out.HasPassword == nil && apiUser.HasPassword != nil {
			known := *apiUser.HasPassword
			out.HasPassword = &known
		}
	}
	if oauthProfile != nil {
		if name := strings.TrimSpace(oauthProfile.Name); name != "" {
			out.Name = name
		}
		if avatar := strings.TrimSpace(oauthProfile.Avatar); avatar != "" {
			if u, err := parseHTTPURL(avatar); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
				out.Avatar = u.String()
			}
		}
	}
	out.Username = strings.ToLower(strings.TrimSpace(out.Username))
	out.Email = strings.ToLower(strings.TrimSpace(out.Email))
	return out
}

func (m *profileAuthManager) doIAMJSON(ctx context.Context, method, path string, body interface{}, headers map[string]string) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Multidex-Profile/1.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return 0, nil, &iamError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "iam_unreachable",
			Message:    "Authentication service is unreachable.",
			NetworkErr: true,
		}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIAMResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, &iamError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "iam_unreachable",
			Message:    "Failed to read response from authentication service.",
			NetworkErr: true,
		}
	}
	if len(raw) > maxIAMResponseBytes {
		return resp.StatusCode, nil, &iamError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "iam_invalid_response",
			Message:    "Authentication service response exceeded size limit.",
		}
	}
	if resp.StatusCode < 500 {
		m.noteIAMAnswered()
	}
	return resp.StatusCode, raw, nil
}

// noteIAMAnswered: IAM has just answered a request without a server error, so an earlier failed providers probe no
// longer stands. The cached "unreachable" is dropped and the next snapshot probes the providers again, instead of
// showing the unreachable banner right after a sign-in that IAM answered (AUTH-33).
func (m *profileAuthManager) noteIAMAnswered() {
	m.providersMu.Lock()
	defer m.providersMu.Unlock()
	m.iamAnsweredSeq++
	if m.iamProbed && !m.iamReachable {
		m.iamReachable = true
		m.providersFetchedAt = time.Time{}
	}
}

func parseIAMError(status int, raw []byte) *iamError {
	var parsed iamAuthResponse
	_ = json.Unmarshal(raw, &parsed)
	code := strings.TrimSpace(parsed.ErrorCode)
	msg := strings.TrimSpace(parsed.Error)
	if code == "" {
		switch status {
		case http.StatusUnauthorized:
			code = "invalid_credentials"
		case http.StatusTooManyRequests:
			code = "too_many_attempts"
		case http.StatusConflict:
			code = "conflict"
		case http.StatusBadRequest:
			code = "validation_error"
		case http.StatusForbidden:
			code = "forbidden"
		default:
			code = "iam_error"
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("Authentication service error (HTTP %d).", status)
	}
	return &iamError{
		HTTPStatus: status,
		Code:       code,
		Message:    msg,
		Email:      strings.TrimSpace(parsed.Email),
		RetryAfter: parsed.RetryAfter,
	}
}

type jwksDocument struct {
	Keys []struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		Kid string `json:"kid"`
		X   string `json:"x"`
		Y   string `json:"y"`
	} `json:"keys"`
}

func decodeBase64URLBytes(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

func (m *profileAuthManager) fetchJWKS(ctx context.Context) (map[string]*ecdsa.PublicKey, error) {
	status, raw, err := m.doIAMJSON(ctx, http.MethodGet, "/.well-known/jwks.json", nil, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &profileJWKSStatusError{Status: status}
	}
	var doc jwksDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode JWKS: %w", err)
	}
	curve := elliptic.P256()
	keys := make(map[string]*ecdsa.PublicKey, len(doc.Keys))
	for _, entry := range doc.Keys {
		if entry.Kty != "EC" || entry.Crv != "P-256" || entry.Kid == "" {
			continue
		}
		if entry.Alg != "" && entry.Alg != "ES256" {
			continue
		}
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		xb, err := decodeBase64URLBytes(entry.X)
		if err != nil || len(xb) == 0 || len(xb) > 32 {
			continue
		}
		yb, err := decodeBase64URLBytes(entry.Y)
		if err != nil || len(yb) == 0 || len(yb) > 32 {
			continue
		}
		x := new(big.Int).SetBytes(xb)
		y := new(big.Int).SetBytes(yb)
		if !curve.IsOnCurve(x, y) {
			continue
		}
		keys[entry.Kid] = &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("JWKS contains no valid ES256 signing keys")
	}
	m.jwksMu.Lock()
	m.jwksKeys = keys
	m.jwksFetchedAt = m.now()
	m.jwksMu.Unlock()
	return keys, nil
}

func (m *profileAuthManager) publicKeyForKID(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	m.jwksMu.Lock()
	cached := m.jwksKeys
	fresh := cached != nil && m.now().Sub(m.jwksFetchedAt) < profileJWKSCacheTTL
	m.jwksMu.Unlock()
	if fresh {
		if pub, ok := cached[kid]; ok {
			return pub, nil
		}
	}
	keys, err := m.fetchJWKS(ctx)
	if err != nil {
		return nil, err
	}
	pub, ok := keys[kid]
	if !ok {
		return nil, fmt.Errorf("unknown JWT signing key %q", kid)
	}
	return pub, nil
}

type verifiedJWTClaims struct {
	Subject   string
	ExpiresAt time.Time
	User      profileUserInfo
}

// profileJWKSStatusError: IAM answered the key set request with an error status.
type profileJWKSStatusError struct{ Status int }

func (e *profileJWKSStatusError) Error() string {
	return fmt.Sprintf("JWKS endpoint returned HTTP %d", e.Status)
}

// profileVerifyUnreachable tells a token Multidex could not check, because IAM's key set was out of reach (no
// answer or a server error), from a token it checked and refused (AUTH-09).
func profileVerifyUnreachable(err error) bool {
	var ie *iamError
	if errors.As(err, &ie) {
		return ie.NetworkErr
	}
	var statusErr *profileJWKSStatusError
	return errors.As(err, &statusErr) && statusErr.Status >= 500
}

// profileVerifyFailure is what an action answers when IAM's token does not verify: an unreachable key set is an
// unreachable IAM; a token Multidex refuses is token_unverifiable, never reported as an outage (and never as 502).
func profileVerifyFailure(err error) error {
	if profileVerifyUnreachable(err) {
		return &iamError{HTTPStatus: http.StatusBadGateway, Code: "iam_unreachable", Message: "Authentication service is unreachable.", NetworkErr: true}
	}
	log.Printf("profile: refused a token from the authentication service: %v", err)
	return &iamError{HTTPStatus: http.StatusInternalServerError, Code: "token_unverifiable", Message: "Multidex could not verify the token issued by the authentication service: " + err.Error()}
}

// profileCommitFailure: IAM's verified answer carries no usable session (no refresh token or no identity).
func profileCommitFailure(err error) error {
	return &iamError{HTTPStatus: http.StatusInternalServerError, Code: "iam_invalid_response", Message: err.Error()}
}

func (m *profileAuthManager) verifyAccessToken(ctx context.Context, token string) (*verifiedJWTClaims, error) {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("malformed access token")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("decode JWT header: %w", err)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, fmt.Errorf("parse JWT header: %w", err)
	}
	if header.Alg != "ES256" {
		return nil, fmt.Errorf("unsupported JWT algorithm %q", header.Alg)
	}
	if strings.TrimSpace(header.Kid) == "" {
		return nil, fmt.Errorf("JWT header missing kid")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, fmt.Errorf("invalid ES256 signature encoding")
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	order := elliptic.P256().Params().N
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(order) >= 0 || s.Cmp(order) >= 0 {
		return nil, fmt.Errorf("invalid ES256 signature values")
	}
	pub, err := m.publicKeyForKID(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	signingInput := parts[0] + "." + parts[1]
	digest := sha256.Sum256([]byte(signingInput))
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return nil, fmt.Errorf("JWT signature verification failed")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decode JWT payload: %w", err)
	}
	var payload struct {
		Iss  string          `json:"iss"`
		Sub  string          `json:"sub"`
		Aud  json.RawMessage `json:"aud"`
		Exp  int64           `json:"exp"`
		Nbf  int64           `json:"nbf"`
		User *iamUserPayload `json:"user"`
	}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, fmt.Errorf("parse JWT payload: %w", err)
	}
	if payload.Iss != profileJWTIssuer {
		return nil, fmt.Errorf("unexpected JWT issuer %q", payload.Iss)
	}
	if !jwtAudienceMatches(payload.Aud, profileJWTAudience) {
		return nil, fmt.Errorf("unexpected JWT audience")
	}
	now := m.now()
	if payload.Exp <= 0 {
		return nil, fmt.Errorf("JWT missing exp claim")
	}
	expiresAt := time.Unix(payload.Exp, 0)
	if !now.Before(expiresAt.Add(profileClockSkewLeeway)) {
		return nil, fmt.Errorf("JWT expired")
	}
	if payload.Nbf > 0 && now.Add(profileClockSkewLeeway).Before(time.Unix(payload.Nbf, 0)) {
		return nil, fmt.Errorf("JWT is not yet valid")
	}
	user := profileUserInfo{ID: strings.TrimSpace(payload.Sub)}
	if payload.User != nil {
		if id := rawJSONIDString(payload.User.ID); id != "" {
			user.ID = id
		}
		user.Username = strings.ToLower(strings.TrimSpace(payload.User.Username))
		user.Email = strings.ToLower(strings.TrimSpace(payload.User.Email))
		user.EmailVerified = payload.User.EmailVerified
		if payload.User.HasPassword != nil {
			known := *payload.User.HasPassword
			user.HasPassword = &known
		}
		if len(payload.User.Roles) > 0 {
			user.Roles = append([]string(nil), payload.User.Roles...)
		}
	}
	return &verifiedJWTClaims{
		Subject:   payload.Sub,
		ExpiresAt: expiresAt,
		User:      user,
	}, nil
}

func jwtAudienceMatches(raw json.RawMessage, expected string) bool {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return single == expected
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		for _, item := range list {
			if item == expected {
				return true
			}
		}
	}
	return false
}

// ── Providers & Refresh ──────────────────────────────────────────────────────

func (m *profileAuthManager) fetchProviders(ctx context.Context, force bool) ([]profileOAuthProvider, bool) {
	m.providersMu.Lock()
	if !force && m.iamProbed && m.now().Sub(m.providersFetchedAt) < profileProviderCacheTTL {
		out := append([]profileOAuthProvider(nil), m.providers...)
		reachable := m.iamReachable
		m.providersMu.Unlock()
		return out, reachable
	}
	cached := append([]profileOAuthProvider(nil), m.providers...)
	m.probeSeq++
	seq := m.probeSeq
	answeredBefore := m.iamAnsweredSeq
	m.providersMu.Unlock()

	status, raw, err := m.doIAMJSON(ctx, http.MethodGet, "/v1/oauth/providers", nil, nil)
	if err != nil {
		m.providersMu.Lock()
		// A newer probe already applied or IAM answered another request (such as login or a newer probe)
		// after this probe started: drop the stale failure so it cannot induce false offline (AUTH-PUB-R03).
		if seq < m.probeAppliedSeq || m.iamAnsweredSeq > answeredBefore {
			out := append([]profileOAuthProvider(nil), m.providers...)
			reachable := m.iamReachable
			m.providersMu.Unlock()
			return out, reachable
		}
		m.probeAppliedSeq = seq
		m.iamReachable = false
		m.iamProbed = true
		m.providersFetchedAt = m.now().Add(-profileProviderCacheTTL + 15*time.Second)
		m.providersMu.Unlock()
		return cached, false
	}
	if status < 200 || status >= 300 {
		m.providersMu.Lock()
		if status >= 500 && (seq < m.probeAppliedSeq || m.iamAnsweredSeq > answeredBefore) {
			out := append([]profileOAuthProvider(nil), m.providers...)
			reachable := m.iamReachable
			m.providersMu.Unlock()
			return out, reachable
		}
		if seq >= m.probeAppliedSeq {
			m.probeAppliedSeq = seq
			m.iamReachable = status < 500
			m.iamProbed = true
			m.providersFetchedAt = m.now().Add(-profileProviderCacheTTL + 30*time.Second)
		}
		out := append([]profileOAuthProvider(nil), m.providers...)
		reachable := m.iamReachable
		m.providersMu.Unlock()
		return out, reachable
	}
	var resp struct {
		Success           bool                   `json:"success"`
		Providers         []profileOAuthProvider `json:"providers"`
		InvitesEnabled    bool                   `json:"invites_enabled"`
		InviteRequired    bool                   `json:"invite_required"`
		PasswordMinLength int                    `json:"password_min_length"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return cached, true
	}
	valid := make([]profileOAuthProvider, 0, len(resp.Providers))
	for _, p := range resp.Providers {
		key := strings.ToLower(strings.TrimSpace(p.Key))
		title := strings.TrimSpace(p.Title)
		if !profileProviderKeyRe.MatchString(key) {
			continue
		}
		if title == "" {
			title = strings.ToUpper(key[:1]) + key[1:]
		}
		valid = append(valid, profileOAuthProvider{Key: key, Title: title})
	}
	m.providersMu.Lock()
	if seq >= m.probeAppliedSeq {
		m.probeAppliedSeq = seq
		m.providers = valid
		m.invitesEnabled = resp.InvitesEnabled
		m.inviteRequired = resp.InvitesEnabled && resp.InviteRequired
		m.passwordMinLength = normalizePasswordMinLength(resp.PasswordMinLength)
		m.providersFetchedAt = m.now()
		m.iamReachable = true
		m.iamProbed = true
	}
	out := append([]profileOAuthProvider(nil), m.providers...)
	reachable := m.iamReachable
	m.providersMu.Unlock()
	return out, reachable
}

func normalizePasswordMinLength(n int) int {
	if n < 8 {
		return 8
	}
	if n > 128 {
		return 128
	}
	return n
}

func (m *profileAuthManager) minPasswordLength() int {
	m.providersMu.Lock()
	defer m.providersMu.Unlock()
	return normalizePasswordMinLength(m.passwordMinLength)
}

func (m *profileAuthManager) invitePolicy() (enabled bool, required bool) {
	m.providersMu.Lock()
	defer m.providersMu.Unlock()
	return m.invitesEnabled, m.inviteRequired
}

// ensureFreshSession refreshes the access token when it is missing or about to expire, or always when forced.
func (m *profileAuthManager) ensureFreshSession(ctx context.Context, force bool) {
	m.refreshSession(ctx, refreshOptions{force: force})
}

func (m *profileAuthManager) ensureFreshSessionForLifecycle(ctx context.Context, origin accountLifecycle, force bool) {
	o := origin
	m.refreshSession(ctx, refreshOptions{force: force, onlyAccount: &o})
}

type refreshOptions struct {
	// force refreshes even while the access token is fresh.
	force bool
	// confirmStale refreshes a session IAM last confirmed longer than profileConfirmMaxAge ago (AUTH-12).
	confirmStale bool
	// attempt counts the background retries already made after a lost answer.
	attempt int
	// retryGen marks a background retry: it runs only while this generation is current and the session offline.
	retryGen *uint64
	// onlyAccount restricts refresh to a specific signed-in account lifecycle (AUTH-PUB-R02).
	onlyAccount *accountLifecycle
}

// refreshNeededLocked reports whether the current session needs IAM's confirmation now.
func (m *profileAuthManager) refreshNeededLocked(opts refreshOptions) bool {
	if m.refreshToken == "" {
		return false
	}
	if opts.onlyAccount != nil {
		if m.user == nil || m.accountGen != opts.onlyAccount.accountGen || m.user.ID != opts.onlyAccount.userID {
			return false
		}
	}
	if opts.retryGen != nil {
		return m.sessionGen == *opts.retryGen && m.offline
	}
	if opts.force || m.offline || m.accessToken == "" || !m.now().Add(profileRefreshLeadTime).Before(m.accessExpiresAt) {
		return true
	}
	return opts.confirmStale && m.now().Sub(m.confirmedAt) >= profileConfirmMaxAge
}

// refreshSession exchanges the refresh token for a new pair. Refreshes run one at a time and apply their answer only
// under the session generation they started with.
func (m *profileAuthManager) refreshSession(ctx context.Context, opts refreshOptions) {
	m.mu.Lock()
	m.loadLocked()
	waitGen := m.sessionGen
	waitFailSeq := m.refreshFailedSeq
	needed := m.refreshNeededLocked(opts)
	m.mu.Unlock()
	if !needed {
		return
	}

	select {
	case m.refreshSlot <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-m.refreshSlot }()

	m.mu.Lock()
	// A refresh, sign-in or sign-out that finished while this one waited has already settled the session.
	// When an earlier waiter just failed offline (and scheduled its backoff retry), non-forced concurrent
	// waiters respect that backoff instead of immediately hammering /v1/auth/refresh back-to-back.
	if (m.sessionGen != waitGen && !m.offline) ||
		(!opts.force && opts.retryGen == nil && m.refreshFailedSeq != waitFailSeq) ||
		!m.refreshNeededLocked(opts) {
		m.mu.Unlock()
		return
	}
	gen := m.sessionGen
	refreshTok := m.refreshToken
	m.mu.Unlock()

	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/refresh", map[string]string{
		"refresh_token": refreshTok,
	}, nil)
	switch {
	case err != nil:
		// No answer (or none in time): IAM may have rotated the token and the answer got lost.
		m.refreshFailedIfCurrent(gen, true, opts.attempt)
		return
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		if m.expireSessionIfCurrent(gen) {
			m.notifyProfileChanged()
		}
		return
	case status >= 500:
		m.refreshFailedIfCurrent(gen, true, opts.attempt)
		return
	case status < 200 || status >= 300:
		// Refused before any rotation (429 and the like): there is no lost answer to recover.
		m.refreshFailedIfCurrent(gen, false, opts.attempt)
		return
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		m.refreshFailedIfCurrent(gen, true, opts.attempt)
		return
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		if profileVerifyUnreachable(err) {
			m.refreshFailedIfCurrent(gen, true, opts.attempt)
			return
		}
		log.Printf("profile: refused the refreshed token from the authentication service: %v", err)
		m.tokenUnverifiableIfCurrent(gen)
		m.notifyProfileChanged()
		return
	}
	refreshedUser, applied, err := m.commitSession(tokenStr, resp.RefreshToken, resp.User, nil, claims, &gen)
	if err != nil {
		// IAM used the token up but sent no usable pair: present it again while IAM still accepts it.
		m.refreshFailedIfCurrent(gen, true, opts.attempt)
		return
	}
	if applied {
		m.notifyProfileChanged()
		if m.onRefresh != nil {
			m.onRefresh(refreshedUser)
		}
	}
}

func (m *profileAuthManager) snapshot(ctx context.Context, forceRefresh bool) profileSnapshot {
	return m.snapshotWithOptions(ctx, forceRefresh, forceRefresh)
}

func (m *profileAuthManager) snapshotWithOptions(ctx context.Context, forceRefresh, forceProviders bool) profileSnapshot {
	// One deadline for the whole answer, shared by the refresh and the providers probe (which gets what is left). A
	// request the webapp abandons does not cancel a refresh IAM may already have rotated.
	budget := m.snapshotBudget
	if budget <= 0 {
		budget = profileSnapshotBudget
	}
	ctx, cancel := profileDetachedContext(ctx, budget)
	defer cancel()
	m.refreshSession(ctx, refreshOptions{force: forceRefresh, confirmStale: true})
	providers, reachable := m.fetchProviders(ctx, forceRefresh || forceProviders)
	invitesEnabled, inviteRequired := m.invitePolicy()
	if providers == nil {
		providers = []profileOAuthProvider{}
	}

	m.mu.Lock()
	m.loadLocked()
	var userCopy *profileUserInfo
	if m.user != nil {
		u := *m.user
		userCopy = &u
	}
	authenticated := m.refreshToken != "" && userCopy != nil
	offline := m.offline
	expired := m.sessionExpired
	unverifiable := m.tokenUnverifiable
	storageFailed := m.storageFailed
	epoch := m.sessionGen
	m.mu.Unlock()

	snap := profileSnapshot{
		ProfileEpoch:      epoch,
		Authenticated:     authenticated,
		AuthBaseURL:       m.baseURL,
		TestMode:          m.testMode,
		Offline:           offline,
		SessionExpired:    expired,
		TokenUnverifiable: unverifiable,
		IAMReachable:      reachable,
		InvitesEnabled:    invitesEnabled,
		InviteRequired:    inviteRequired,
		PasswordMinLength: m.minPasswordLength(),
		User:              userCopy,
		Providers:         providers,
		OAuth:             m.currentOAuthPublicState(),
	}
	if m.publisherView != nil {
		publisher := m.publisherView()
		snap.Publisher = &publisher
	}
	if storageFailed {
		snap.SessionStorageError = true
		snap.SessionFile = m.currentSessionFile()
	}
	return snap
}

// ── Auth actions ─────────────────────────────────────────────────────────────

func (m *profileAuthManager) login(ctx context.Context, rawLogin, password string) (profileSnapshot, error) {
	identifier, err := normalizeProfileLogin(rawLogin)
	if err != nil {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: err.Error()}
	}
	if password == "" {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Password is required."}
	}
	intent := m.beginAuthIntent()
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/login", map[string]string{
		"login":    identifier,
		"password": password,
	}, nil)
	if err != nil {
		return profileSnapshot{}, err
	}
	if status < 200 || status >= 300 {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return profileSnapshot{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitInteractiveSession(intent, tokenStr, resp.RefreshToken, resp.User, nil, claims)
	if err != nil {
		return profileSnapshot{}, profileCommitFailure(err)
	}
	if !applied {
		return profileSnapshot{}, errProfileAuthSuperseded()
	}
	m.clearOAuthFlow(false, false)
	m.notifyProfileChanged()
	return m.snapshot(ctx, false), nil
}

type registerResult struct {
	VerificationRequired bool             `json:"verification_required"`
	Email                string           `json:"email,omitempty"`
	Username             string           `json:"username,omitempty"`
	Profile              *profileSnapshot `json:"profile,omitempty"`
}

func (m *profileAuthManager) register(ctx context.Context, rawUsername, rawEmail, password string, rawInviteCode ...string) (registerResult, error) {
	username, err := normalizeProfileUsername(rawUsername)
	if err != nil {
		return registerResult{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "username_invalid", Message: err.Error()}
	}
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	if email == "" || !strings.Contains(email, "@") || len(email) > 255 {
		return registerResult{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "email_invalid", Message: "Valid email address is required."}
	}
	minLen := m.minPasswordLength()
	if len(password) < minLen {
		return registerResult{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "password_weak", Message: fmt.Sprintf("Password must be at least %d characters.", minLen)}
	}
	payload := map[string]string{
		"username": username,
		"email":    email,
		"password": password,
	}
	if len(rawInviteCode) > 0 {
		inviteCode := strings.TrimSpace(rawInviteCode[0])
		if len(inviteCode) > 64 {
			return registerResult{}, &iamError{HTTPStatus: http.StatusUnprocessableEntity, Code: "invite_invalid", Message: "Invalid or already used invite code."}
		}
		if inviteCode != "" {
			payload["invite_code"] = inviteCode
		}
	}
	intent := m.beginAuthIntent()
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/register", payload, nil)
	if err != nil {
		return registerResult{}, err
	}
	if status < 200 || status >= 300 {
		return registerResult{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return registerResult{}, parseIAMError(status, raw)
	}
	if resp.VerificationRequired {
		resolvedEmail := email
		resolvedUser := username
		if resp.User != nil {
			if strings.TrimSpace(resp.User.Email) != "" {
				resolvedEmail = strings.ToLower(strings.TrimSpace(resp.User.Email))
			}
			if strings.TrimSpace(resp.User.Username) != "" {
				resolvedUser = strings.ToLower(strings.TrimSpace(resp.User.Username))
			}
		}
		return registerResult{
			VerificationRequired: true,
			Email:                resolvedEmail,
			Username:             resolvedUser,
		}, nil
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return registerResult{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitInteractiveSession(intent, tokenStr, resp.RefreshToken, resp.User, nil, claims)
	if err != nil {
		return registerResult{}, profileCommitFailure(err)
	}
	if !applied {
		return registerResult{}, errProfileAuthSuperseded()
	}
	m.clearOAuthFlow(false, false)
	m.notifyProfileChanged()
	snap := m.snapshot(ctx, false)
	return registerResult{Profile: &snap}, nil
}

// validProfileCode deliberately accepts ASCII digits only; callers trim outer paste whitespace.
func validProfileCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for i := range code {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func (m *profileAuthManager) verifyEmail(ctx context.Context, rawEmail, rawCode string) (profileSnapshot, error) {
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	code := strings.TrimSpace(rawCode)
	if email == "" || !validProfileCode(code) {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Email and verification code are required."}
	}
	intent := m.beginAuthIntent()
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/verify-email", map[string]string{
		"email": email,
		"code":  code,
	}, nil)
	if err != nil {
		return profileSnapshot{}, err
	}
	if status < 200 || status >= 300 {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return profileSnapshot{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitInteractiveSession(intent, tokenStr, resp.RefreshToken, resp.User, nil, claims)
	if err != nil {
		return profileSnapshot{}, profileCommitFailure(err)
	}
	if !applied {
		return profileSnapshot{}, errProfileAuthSuperseded()
	}
	m.clearOAuthFlow(false, false)
	m.notifyProfileChanged()
	return m.snapshot(ctx, false), nil
}

func (m *profileAuthManager) resendVerification(ctx context.Context, rawEmail string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	if email == "" {
		return "", &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Email is required."}
	}
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/resend-verification", map[string]string{
		"email": email,
	}, nil)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)
	return firstNonEmpty(resp.Message, "If this address is registered and not verified yet, a new code has been sent."), nil
}

func (m *profileAuthManager) forgotPassword(ctx context.Context, rawEmail string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	if email == "" {
		m.mu.Lock()
		m.loadLocked()
		if m.user != nil {
			email = strings.ToLower(strings.TrimSpace(m.user.Email))
		}
		m.mu.Unlock()
	}
	if email == "" || !strings.Contains(email, "@") {
		return "", &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Valid email is required."}
	}
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/auth/forgot-password", map[string]string{
		"email": email,
	}, nil)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)
	return firstNonEmpty(resp.Message, "If an active account with this email exists, a password reset link has been sent."), nil
}

func (m *profileAuthManager) logout(ctx context.Context) profileSnapshot {
	m.mu.Lock()
	m.loadLocked()
	refreshTok := m.refreshToken
	// Sign out first, then tell IAM: clearing moves the session generation on, so a refresh already in flight (or
	// its background retry) never writes its pair back, in memory or on disk (AUTH-07).
	m.clearSessionLocked(false)
	m.mu.Unlock()
	m.clearOAuthFlow(false, false)
	m.notifyProfileChanged()
	if m.onSignOut != nil {
		m.onSignOut()
	}

	if refreshTok != "" {
		logoutCtx, cancel := profileDetachedContext(ctx, profileRequestBudget)
		_, _, _ = m.doIAMJSON(logoutCtx, http.MethodPost, "/v1/auth/logout", map[string]string{
			"refresh_token": refreshTok,
		}, nil)
		cancel()
	}
	return m.snapshot(ctx, false)
}

// ── PKCE OAuth Flow (system browser + loopback callback) ─────────────────────

func randomBase64URL(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func pkceS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (m *profileAuthManager) startOAuth(provider, callbackURL string) (profileOAuthPublicState, bool, error) {
	key := strings.ToLower(strings.TrimSpace(provider))
	if !profileProviderKeyRe.MatchString(key) {
		return profileOAuthPublicState{}, false, &iamError{HTTPStatus: http.StatusBadRequest, Code: "invalid_provider", Message: "Invalid OAuth provider."}
	}
	verifier, err := randomBase64URL(32)
	if err != nil {
		return profileOAuthPublicState{}, false, err
	}
	state, err := randomBase64URL(24)
	if err != nil {
		return profileOAuthPublicState{}, false, err
	}
	flowID, err := randomHex(16)
	if err != nil {
		return profileOAuthPublicState{}, false, err
	}
	challenge := pkceS256Challenge(verifier)
	q := url.Values{}
	q.Set("client_redirect", callbackURL)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("client_state", state)
	authorizeURL := fmt.Sprintf("%s/v1/oauth/%s/start?%s", m.baseURL, url.PathEscape(key), q.Encode())

	intent := m.beginAuthIntent()
	flow := &profileOAuthFlow{
		FlowID:       flowID,
		Intent:       intent,
		Provider:     key,
		State:        state,
		CodeVerifier: verifier,
		AuthorizeURL: authorizeURL,
		Status:       "pending",
		ExpiresAt:    m.now().Add(profileOAuthPendingTTL),
	}
	m.oauthMu.Lock()
	m.oauthFlow = flow
	m.oauthMu.Unlock()

	browserOpened := true
	switch {
	case profileBrowserDisabled():
		// A black-box run follows authorize_url itself; the dialog offers "Open browser again" as for a failed open.
		browserOpened = false
	case m.openBrowser != nil:
		if err := m.openBrowser(authorizeURL); err != nil {
			browserOpened = false
		}
	}
	m.notifyOAuthUpdate()
	return m.currentOAuthPublicState(), browserOpened, nil
}

// profileBrowserDisabled: MULTIDEX_PROFILE_BROWSER=off keeps the system browser closed (AUTH-10).
func profileBrowserDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(profileBrowserEnv)), "off")
}

type oauthCallbackOutcome struct {
	OK          bool
	NeedsHandle bool
	NeedsCode   bool
	// AlreadyHandled: the browser came back again for a sign-in already handled (a reload, a second tab, a repeated
	// redirect). Harmless; the flow is not touched.
	AlreadyHandled bool
	Username       string
	// ErrorKey names the localized reason the return page shows; ErrorDetail is untranslated text from IAM or the
	// provider shown under it.
	ErrorKey    string
	ErrorDetail string
}

// Return page reasons; the texts live in the UI's locale files, with these English defaults.
const (
	profileCallbackErrExpired = "profile.callback_err_expired"
	profileCallbackErrState   = "profile.callback_err_state"
	profileCallbackErrRefused = "profile.callback_err_refused"
)

// profileCallbackErrorKey picks the return page's reason for an IAM error code.
func profileCallbackErrorKey(code string) string {
	switch code {
	case "account_exists":
		return "profile.err_account_exists"
	case "code_not_sent":
		return "profile.err_code_not_sent"
	case "token_unverifiable":
		return "profile.err_token_unverifiable"
	case "iam_unreachable":
		return "profile.iam_unreachable"
	}
	return profileCallbackErrRefused
}

func (m *profileAuthManager) handleOAuthCallback(ctx context.Context, exchangeCode, state, errParam, errDesc string) oauthCallbackOutcome {
	m.oauthMu.Lock()
	flow := m.oauthFlow
	if flow == nil || (flow.Status == "pending" && !flow.ExpiresAt.IsZero() && m.now().After(flow.ExpiresAt)) {
		m.oauthMu.Unlock()
		return oauthCallbackOutcome{ErrorKey: profileCallbackErrExpired}
	}
	if state == "" || subtle.ConstantTimeCompare([]byte(flow.State), []byte(state)) != 1 {
		m.oauthMu.Unlock()
		return oauthCallbackOutcome{ErrorKey: profileCallbackErrState}
	}
	if flow.Status != "pending" {
		// Only this flow's browser knows its state: this is a duplicate of a callback already taken (AUTH-10).
		m.oauthMu.Unlock()
		return oauthCallbackOutcome{AlreadyHandled: true}
	}
	// The state is used up here, under the lock: whatever arrives with it later is a duplicate.
	flow.Status = "exchanging"
	flowID := flow.FlowID
	flowIntent := flow.Intent
	verifier := flow.CodeVerifier
	provider := flow.Provider
	m.oauthMu.Unlock()
	m.notifyOAuthUpdate()

	// setFlow applies the outcome to this flow only while it is still the one being exchanged: Cancel or a new
	// sign-in meanwhile wins.
	setFlow := func(apply func(*profileOAuthFlow)) bool {
		m.oauthMu.Lock()
		current := m.oauthFlow != nil && m.oauthFlow.FlowID == flowID && m.oauthFlow.Status == "exchanging" && m.oauthFlow.Intent == flowIntent
		if current {
			apply(m.oauthFlow)
		}
		m.oauthMu.Unlock()
		return current
	}
	fail := func(code, message, key, detail string) oauthCallbackOutcome {
		if setFlow(func(f *profileOAuthFlow) {
			f.Status = "error"
			f.Error = message
			f.ErrorCode = code
			f.AuthorizeURL = ""
		}) {
			m.notifyOAuthUpdate()
		}
		return oauthCallbackOutcome{ErrorKey: key, ErrorDetail: detail}
	}

	if strings.TrimSpace(errParam) != "" {
		msg := strings.TrimSpace(errDesc)
		if msg == "" {
			msg = strings.TrimSpace(errParam)
		}
		return fail("provider_error", msg, profileCallbackErrRefused, msg)
	}
	if strings.TrimSpace(exchangeCode) == "" {
		msg := "Authentication service did not return an exchange code."
		return fail("no_exchange_code", msg, profileCallbackErrRefused, msg)
	}

	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/oauth/exchange", map[string]string{
		"code":          strings.TrimSpace(exchangeCode),
		"code_verifier": verifier,
	}, nil)
	if err != nil {
		code, detail := "iam_unreachable", ""
		var ie *iamError
		if errors.As(err, &ie) && ie.Code != "" && ie.Code != code {
			code, detail = ie.Code, err.Error()
		}
		return fail(code, err.Error(), profileCallbackErrorKey(code), detail)
	}

	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)

	sanitizeOAuthAvatar := func(rawAvatar string) string {
		trimmed := strings.TrimSpace(rawAvatar)
		if trimmed == "" {
			return ""
		}
		if u, err := parseHTTPURL(trimmed); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
			return u.String()
		}
		return ""
	}

	if status == http.StatusConflict && resp.ErrorCode == "username_required" && resp.SignupToken != "" && resp.SignupBinding != "" {
		prof := &profileOAuthProfile{Provider: provider}
		if resp.Profile != nil {
			if resp.Profile.Provider != "" {
				prof.Provider = resp.Profile.Provider
			}
			prof.Email = strings.TrimSpace(resp.Profile.Email)
			prof.Name = strings.TrimSpace(resp.Profile.Name)
			prof.Avatar = sanitizeOAuthAvatar(resp.Profile.Avatar)
		}
		if !setFlow(func(f *profileOAuthFlow) {
			f.Status = "username_required"
			f.SignupToken = resp.SignupToken
			f.SignupBinding = resp.SignupBinding
			f.Profile = prof
			f.AuthorizeURL = ""
			f.Error = ""
			f.ErrorCode = ""
			f.ExpiresAt = m.now().Add(profileOAuthSignupTTL)
		}) {
			return oauthCallbackOutcome{ErrorKey: profileCallbackErrExpired}
		}
		m.notifyOAuthUpdate()
		return oauthCallbackOutcome{OK: true, NeedsHandle: true}
	}

	// An account with this identity's email exists: IAM mailed a code to that account's address and links the
	// identity only when the code comes back (AUTH-04).
	if status == http.StatusConflict && resp.ErrorCode == "link_verification_required" && resp.LinkToken != "" && resp.LinkBinding != "" {
		prof := &profileOAuthProfile{Provider: provider}
		if resp.Profile != nil {
			if resp.Profile.Provider != "" {
				prof.Provider = resp.Profile.Provider
			}
			prof.Email = strings.TrimSpace(resp.Profile.Email)
			prof.Name = strings.TrimSpace(resp.Profile.Name)
			prof.Avatar = sanitizeOAuthAvatar(resp.Profile.Avatar)
		}
		if !setFlow(func(f *profileOAuthFlow) {
			f.Status = "link_code_required"
			f.LinkToken = resp.LinkToken
			f.LinkBinding = resp.LinkBinding
			f.EmailHint = strings.TrimSpace(resp.EmailHint)
			f.CodeSent = resp.CodeSent == nil || *resp.CodeSent
			f.Profile = prof
			f.AuthorizeURL = ""
			f.Error = ""
			f.ErrorCode = ""
			f.ExpiresAt = m.now().Add(profileOAuthLinkTTL)
		}) {
			return oauthCallbackOutcome{ErrorKey: profileCallbackErrExpired}
		}
		m.notifyOAuthUpdate()
		return oauthCallbackOutcome{OK: true, NeedsCode: true}
	}

	if status < 200 || status >= 300 || !resp.Success {
		// account_exists (IAM sends no code: email codes are off, or the account's address is a placeholder) and
		// code_not_sent get their own words; other refusals show IAM's text under a general reason.
		ie := parseIAMError(status, raw)
		key := profileCallbackErrorKey(ie.Code)
		detail := ""
		if key == profileCallbackErrRefused {
			detail = ie.Message
		}
		return fail(ie.Code, ie.Message, key, detail)
	}

	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		failure := profileVerifyFailure(err).(*iamError)
		return fail(failure.Code, failure.Message, profileCallbackErrorKey(failure.Code), "")
	}
	user, applied, err := m.commitOAuthSession(flowID, "exchanging", flowIntent, false, tokenStr, resp.RefreshToken, resp.User, resp.OAuthProfile, claims)
	if err != nil {
		return fail("iam_invalid_response", err.Error(), profileCallbackErrRefused, err.Error())
	}
	if !applied {
		return oauthCallbackOutcome{ErrorKey: profileCallbackErrExpired}
	}
	m.notifyProfileChanged()
	m.notifyOAuthUpdate()
	return oauthCallbackOutcome{OK: true, Username: user.Username}
}

func (m *profileAuthManager) completeOAuth(ctx context.Context, flowID, rawUsername string, rawInviteCode ...string) (profileSnapshot, error) {
	username, err := normalizeProfileUsername(rawUsername)
	if err != nil {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "username_invalid", Message: err.Error()}
	}
	inviteCode := ""
	if len(rawInviteCode) > 0 {
		inviteCode = strings.TrimSpace(rawInviteCode[0])
		if len(inviteCode) > 64 {
			return profileSnapshot{}, &iamError{HTTPStatus: http.StatusUnprocessableEntity, Code: "invite_invalid", Message: "Invalid or already used invite code."}
		}
	}
	m.oauthMu.Lock()
	flow := m.oauthFlow
	if flow == nil || flow.Status != "username_required" || (!flow.ExpiresAt.IsZero() && m.now().After(flow.ExpiresAt)) {
		m.oauthFlow = nil
		m.oauthMu.Unlock()
		m.notifyOAuthUpdate()
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "signup_invalid", Message: "OAuth sign-up session expired. Please sign in again."}
	}
	if strings.TrimSpace(flowID) != "" && flow.FlowID != strings.TrimSpace(flowID) {
		m.oauthMu.Unlock()
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "signup_invalid", Message: "OAuth sign-up flow mismatch."}
	}
	signupToken := flow.SignupToken
	signupBinding := flow.SignupBinding
	activeFlowID := flow.FlowID
	flowIntent := flow.Intent
	m.oauthMu.Unlock()

	payload := map[string]string{
		"signup_token": signupToken,
		"username":     username,
	}
	if inviteCode != "" {
		payload["invite_code"] = inviteCode
	}
	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/oauth/complete", payload, map[string]string{
		"Cookie": "IAM_OAUTH_BINDING=" + signupBinding,
	})
	if err != nil {
		return profileSnapshot{}, err
	}
	if status < 200 || status >= 300 {
		iamErr := parseIAMError(status, raw)
		if iamErr.Code == "signup_invalid" {
			m.oauthMu.Lock()
			if m.oauthFlow != nil && m.oauthFlow.FlowID == activeFlowID {
				m.oauthFlow = nil
			}
			m.oauthMu.Unlock()
			m.notifyOAuthUpdate()
		}
		return profileSnapshot{}, iamErr
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return profileSnapshot{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitOAuthSession(activeFlowID, "username_required", flowIntent, true, tokenStr, resp.RefreshToken, resp.User, resp.OAuthProfile, claims)
	if err != nil {
		return profileSnapshot{}, profileCommitFailure(err)
	}
	if !applied {
		return profileSnapshot{}, errProfileAuthSuperseded()
	}
	m.notifyProfileChanged()
	m.notifyOAuthUpdate()
	return m.snapshot(ctx, false), nil
}

// confirmOAuthLink sends the code mailed to the existing account; IAM links the OAuth identity to that account
// and signs in. A link session IAM refuses as invalid is dropped; a wrong code keeps it for another try.
func (m *profileAuthManager) confirmOAuthLink(ctx context.Context, flowID, rawCode string) (profileSnapshot, error) {
	code := strings.TrimSpace(rawCode)
	if !validProfileCode(code) {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Enter the code from the email."}
	}
	m.oauthMu.Lock()
	flow := m.oauthFlow
	if flow == nil || flow.Status != "link_code_required" || (!flow.ExpiresAt.IsZero() && m.now().After(flow.ExpiresAt)) {
		m.oauthFlow = nil
		m.oauthMu.Unlock()
		m.notifyOAuthUpdate()
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "link_invalid", Message: "The account link session expired. Sign in again."}
	}
	if strings.TrimSpace(flowID) != "" && flow.FlowID != strings.TrimSpace(flowID) {
		m.oauthMu.Unlock()
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "link_invalid", Message: "OAuth link flow mismatch."}
	}
	linkToken := flow.LinkToken
	linkBinding := flow.LinkBinding
	activeFlowID := flow.FlowID
	flowIntent := flow.Intent
	m.oauthMu.Unlock()

	status, raw, err := m.doIAMJSON(ctx, http.MethodPost, "/v1/oauth/link/confirm", map[string]string{
		"link_token": linkToken,
		"code":       code,
	}, map[string]string{
		"Cookie": "IAM_OAUTH_BINDING=" + linkBinding,
	})
	if err != nil {
		return profileSnapshot{}, err
	}
	if status < 200 || status >= 300 {
		iamErr := parseIAMError(status, raw)
		if iamErr.Code == "link_invalid" {
			m.oauthMu.Lock()
			if m.oauthFlow != nil && m.oauthFlow.FlowID == activeFlowID {
				m.oauthFlow = nil
			}
			m.oauthMu.Unlock()
			m.notifyOAuthUpdate()
		}
		return profileSnapshot{}, iamErr
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return profileSnapshot{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitOAuthSession(activeFlowID, "link_code_required", flowIntent, true, tokenStr, resp.RefreshToken, resp.User, resp.OAuthProfile, claims)
	if err != nil {
		return profileSnapshot{}, profileCommitFailure(err)
	}
	if !applied {
		return profileSnapshot{}, errProfileAuthSuperseded()
	}
	m.notifyProfileChanged()
	m.notifyOAuthUpdate()
	return m.snapshot(ctx, false), nil
}

// authorizedIAMJSON posts to an IAM account endpoint bound to the currently signed-in account lifecycle.
// The token is refreshed first when missing or about to expire, and once more when IAM answers 401 for the
// same account lifecycle; a logout, account switch, or A->B->A re-login aborts without dispatching under
// another session (AUTH-PUB-R02).
func (m *profileAuthManager) authorizedIAMJSON(ctx context.Context, path string, body interface{}) (int, []byte, error) {
	origin, ok := m.captureAccountLifecycle()
	if !ok {
		return 0, nil, &iamError{HTTPStatus: http.StatusBadRequest, Code: "not_signed_in", Message: "Sign in first."}
	}
	return m.authorizedIAMJSONForLifecycle(ctx, origin, path, body)
}

func (m *profileAuthManager) authorizedIAMJSONForLifecycle(ctx context.Context, origin accountLifecycle, path string, body interface{}) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		if !m.isAccountLifecycleCurrent(origin) {
			return 0, nil, errProfileSessionChanged()
		}
		// Detach the refresh context from r.Context() so a cancelled browser request
		// cannot abort an in-flight /v1/auth/refresh mid-rotation.
		refreshBudget := m.requestBudget
		if refreshBudget <= 0 {
			refreshBudget = profileRequestBudget
		}
		refreshCtx, cancelRefresh := profileDetachedContext(ctx, refreshBudget)
		m.ensureFreshSessionForLifecycle(refreshCtx, origin, attempt > 0)
		cancelRefresh()
		m.mu.Lock()
		m.loadLocked()
		signedIn := m.refreshToken != "" && m.user != nil
		sameLifecycle := signedIn && m.accountGen == origin.accountGen && m.user.ID == origin.userID
		expiredHere := !signedIn && m.sessionExpired && m.expiredOrigin == origin
		access := m.accessToken
		unverifiable := m.tokenUnverifiable
		m.mu.Unlock()
		if !sameLifecycle {
			if expiredHere {
				return 0, nil, &iamError{HTTPStatus: http.StatusBadRequest, Code: "not_signed_in", Message: "Sign in first."}
			}
			return 0, nil, errProfileSessionChanged()
		}
		if access == "" {
			if unverifiable {
				return 0, nil, &iamError{HTTPStatus: http.StatusInternalServerError, Code: "token_unverifiable", Message: "Multidex could not verify the token issued by the authentication service."}
			}
			return 0, nil, &iamError{HTTPStatus: http.StatusBadGateway, Code: "iam_unreachable", Message: "Authentication service is unreachable.", NetworkErr: true}
		}
		status, raw, err := m.doIAMJSON(ctx, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + access})
		if err != nil {
			return status, raw, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			if !m.isAccountLifecycleCurrent(origin) {
				return 0, nil, errProfileSessionChanged()
			}
			continue
		}
		return status, raw, nil
	}
}

// commitAccountChange stores the tokens IAM issues after an email or password change (IAM ends every other
// session, so the old refresh token no longer works) only while origin's account lifecycle is still current,
// allowing concurrent same-account token refresh while rejecting logout/switch/A->B->A races (AUTH-PUB-R01).
func (m *profileAuthManager) commitAccountChange(ctx context.Context, origin accountLifecycle, status int, raw []byte) (profileSnapshot, error) {
	if status < 200 || status >= 300 {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.Success {
		return profileSnapshot{}, parseIAMError(status, raw)
	}
	tokenStr := firstNonEmpty(resp.Token, resp.AccessToken)
	claims, err := m.verifyAccessToken(ctx, tokenStr)
	if err != nil {
		return profileSnapshot{}, profileVerifyFailure(err)
	}
	_, applied, err := m.commitSessionWithGuard(tokenStr, resp.RefreshToken, resp.User, nil, claims, false, func() bool {
		if m.refreshToken != "" && m.user != nil && m.accountGen == origin.accountGen && m.user.ID == origin.userID {
			return true
		}
		return m.refreshToken == "" && m.sessionExpired && m.expiredOrigin == origin && origin.userID != ""
	})
	if err != nil {
		return profileSnapshot{}, profileCommitFailure(err)
	}
	if !applied {
		return profileSnapshot{}, errProfileSessionChanged()
	}
	if m.onSignIn != nil {
		m.onSignIn()
	}
	m.notifyProfileChanged()
	return m.snapshot(ctx, false), nil
}

type emailChangeRequestResult struct {
	Step         string `json:"step"`
	Email        string `json:"email"`
	CurrentEmail string `json:"current_email,omitempty"`
}

// requestEmailChange asks IAM to start moving the account to a new address (AUTH-05).
// Accounts with a password pass current_password; refreshed passwordless OAuth sessions may first
// require confirming the current address (step = "confirm_current").
func (m *profileAuthManager) requestEmailChange(ctx context.Context, rawEmail, currentPassword string) (emailChangeRequestResult, error) {
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	if email == "" || !strings.Contains(email, "@") || len(email) > 255 {
		return emailChangeRequestResult{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "email_invalid", Message: "Valid email address is required."}
	}
	payload := map[string]string{"email": email}
	if currentPassword != "" {
		payload["current_password"] = currentPassword
	}
	status, raw, err := m.authorizedIAMJSON(ctx, "/v1/account/email", payload)
	if err != nil {
		return emailChangeRequestResult{}, err
	}
	if status < 200 || status >= 300 {
		return emailChangeRequestResult{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)
	return emailChangeRequestResult{
		Step:         firstNonEmpty(strings.TrimSpace(resp.Step), "confirm_new"),
		Email:        firstNonEmpty(strings.ToLower(strings.TrimSpace(resp.Email)), email),
		CurrentEmail: strings.ToLower(strings.TrimSpace(resp.CurrentEmail)),
	}, nil
}

// confirmCurrentEmailChange submits the code sent to the current address for a passwordless OAuth
// account, causing IAM to mail the second code to the new address.
func (m *profileAuthManager) confirmCurrentEmailChange(ctx context.Context, rawCode string) (emailChangeRequestResult, error) {
	code := strings.TrimSpace(rawCode)
	if !validProfileCode(code) {
		return emailChangeRequestResult{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Enter the code from the email."}
	}
	status, raw, err := m.authorizedIAMJSON(ctx, "/v1/account/email/confirm-current", map[string]string{"code": code})
	if err != nil {
		return emailChangeRequestResult{}, err
	}
	if status < 200 || status >= 300 {
		return emailChangeRequestResult{}, parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)
	return emailChangeRequestResult{
		Step:  firstNonEmpty(strings.TrimSpace(resp.Step), "confirm_new"),
		Email: strings.ToLower(strings.TrimSpace(resp.Email)),
	}, nil
}

// confirmEmailChange moves the account to the new address with the mailed code.
func (m *profileAuthManager) confirmEmailChange(ctx context.Context, rawCode string) (profileSnapshot, error) {
	code := strings.TrimSpace(rawCode)
	if !validProfileCode(code) {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Enter the code from the email."}
	}
	origin, ok := m.captureAccountLifecycle()
	if !ok {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "not_signed_in", Message: "Sign in first."}
	}
	status, raw, err := m.authorizedIAMJSONForLifecycle(ctx, origin, "/v1/account/email/confirm", map[string]string{"code": code})
	if err != nil {
		return profileSnapshot{}, err
	}
	return m.commitAccountChange(ctx, origin, status, raw)
}

// requestPasswordCode asks IAM to mail a code to the account's address (AUTH-06); returns that address.
func (m *profileAuthManager) requestPasswordCode(ctx context.Context) (string, error) {
	status, raw, err := m.authorizedIAMJSON(ctx, "/v1/account/password/code", map[string]string{})
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", parseIAMError(status, raw)
	}
	var resp iamAuthResponse
	_ = json.Unmarshal(raw, &resp)
	return strings.ToLower(strings.TrimSpace(resp.Email)), nil
}

// setPassword sets or changes the password with the mailed code; afterwards the account also signs in without OAuth.
func (m *profileAuthManager) setPassword(ctx context.Context, rawCode, password string) (profileSnapshot, error) {
	code := strings.TrimSpace(rawCode)
	if !validProfileCode(code) {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "validation_error", Message: "Enter the code from the email."}
	}
	minLen := m.minPasswordLength()
	if len(password) < minLen {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "password_weak", Message: fmt.Sprintf("Password must be at least %d characters.", minLen)}
	}
	origin, ok := m.captureAccountLifecycle()
	if !ok {
		return profileSnapshot{}, &iamError{HTTPStatus: http.StatusBadRequest, Code: "not_signed_in", Message: "Sign in first."}
	}
	status, raw, err := m.authorizedIAMJSONForLifecycle(ctx, origin, "/v1/account/password", map[string]string{"code": code, "password": password})
	if err != nil {
		return profileSnapshot{}, err
	}
	return m.commitAccountChange(ctx, origin, status, raw)
}

func (m *profileAuthManager) clearOAuthFlow(notify, invalidateIntent bool) {
	m.oauthMu.Lock()
	had := m.oauthFlow != nil
	m.oauthFlow = nil
	m.oauthMu.Unlock()
	if had && invalidateIntent {
		m.invalidateAuthIntent()
	}
	if notify && had {
		m.notifyOAuthUpdate()
	}
}

func (m *profileAuthManager) cancelOAuth(notify bool) {
	m.clearOAuthFlow(notify, true)
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

func writeProfileError(w http.ResponseWriter, err error) {
	var ie *iamError
	if errors.As(err, &ie) {
		status := ie.HTTPStatus
		// Never return HTTP 401 from profile endpoints: the shell's api()
		// helper treats 401 as the Multidex remote-admin gate signal.
		if status == http.StatusUnauthorized || status < 400 || status >= 600 {
			status = http.StatusBadRequest
		}
		payload := map[string]interface{}{
			"error": ie.Error(),
			"code":  ie.Code,
		}
		if ie.Email != "" {
			payload["email"] = ie.Email
		}
		if ie.RetryAfter > 0 {
			payload["retry_after"] = ie.RetryAfter
		}
		jsonStatus(w, status, payload)
		return
	}
	jsonStatus(w, http.StatusInternalServerError, map[string]interface{}{
		"error": err.Error(),
		"code":  "internal_error",
	})
}

// Keep a result that IAM may already have committed alive after a browser disconnects,
// but never reset the operation's deadline for the follow-up snapshot or logout.
func profileDetachedContext(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(budget)
	if inherited, ok := ctx.Deadline(); ok && inherited.Before(deadline) {
		deadline = inherited
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

func (m *profileAuthManager) withRequestBudget(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		budget := m.requestBudget
		if budget <= 0 {
			budget = profileRequestBudget
		}
		ctx, cancel := context.WithTimeout(r.Context(), budget)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) setupProfileRoutes() {
	s.setupProfilePresentationRoutes()
	s.mux.HandleFunc("GET /api/v1/profile", s.profileAuth.withRequestBudget(s.handleGetProfile))
	s.mux.HandleFunc("POST /api/v1/profile/login", s.profileAuth.withRequestBudget(s.handleProfileLogin))
	s.mux.HandleFunc("POST /api/v1/profile/register", s.profileAuth.withRequestBudget(s.handleProfileRegister))
	s.mux.HandleFunc("POST /api/v1/profile/verify-email", s.profileAuth.withRequestBudget(s.handleProfileVerifyEmail))
	s.mux.HandleFunc("POST /api/v1/profile/resend-verification", s.profileAuth.withRequestBudget(s.handleProfileResendVerification))
	s.mux.HandleFunc("POST /api/v1/profile/forgot-password", s.profileAuth.withRequestBudget(s.handleProfileForgotPassword))
	s.mux.HandleFunc("POST /api/v1/profile/logout", s.profileAuth.withRequestBudget(s.handleProfileLogout))
	s.mux.HandleFunc("POST /api/v1/profile/oauth/start", s.profileAuth.withRequestBudget(s.handleProfileOAuthStart))
	s.mux.HandleFunc("GET /api/v1/profile/oauth/callback", s.profileAuth.withRequestBudget(s.handleProfileOAuthCallback))
	s.mux.HandleFunc("GET /api/v1/profile/oauth/status", s.profileAuth.withRequestBudget(s.handleProfileOAuthStatus))
	s.mux.HandleFunc("POST /api/v1/profile/oauth/complete", s.profileAuth.withRequestBudget(s.handleProfileOAuthComplete))
	s.mux.HandleFunc("POST /api/v1/profile/oauth/cancel", s.profileAuth.withRequestBudget(s.handleProfileOAuthCancel))
	s.mux.HandleFunc("POST /api/v1/profile/oauth/link", s.profileAuth.withRequestBudget(s.handleProfileOAuthLink))
	s.mux.HandleFunc("POST /api/v1/profile/email", s.profileAuth.withRequestBudget(s.handleProfileEmailChange))
	s.mux.HandleFunc("POST /api/v1/profile/email/confirm-current", s.profileAuth.withRequestBudget(s.handleProfileEmailConfirmCurrent))
	s.mux.HandleFunc("POST /api/v1/profile/email/confirm", s.profileAuth.withRequestBudget(s.handleProfileEmailConfirm))
	s.mux.HandleFunc("POST /api/v1/profile/password/code", s.profileAuth.withRequestBudget(s.handleProfilePasswordCode))
	s.mux.HandleFunc("POST /api/v1/profile/password", s.profileAuth.withRequestBudget(s.handleProfilePassword))
	s.mux.HandleFunc("GET /api/v1/profile/publisher", s.profileAuth.withRequestBudget(s.handleProfilePublisher))
	s.mux.HandleFunc("POST /api/v1/profile/publisher", s.profileAuth.withRequestBudget(s.handleProfilePublisherAttest))
}

// handleProfilePublisher reports this installation's publisher key as the
// account sees it.
func (s *Server) handleProfilePublisher(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.publisherAttestation != nil {
		s.publisherAttestation.refreshRevocations(r.Context(), revocationRefreshAge)
	}
	jsonOK(w, s.publisherAttestation.view())
}

// handleProfilePublisherAttest attests the key now, also when the account
// already holds it: IAM then returns a fresh attestation with the current
// username. A refusal is a state of the answer, not an HTTP error.
func (s *Server) handleProfilePublisherAttest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.publisherAttestation == nil {
		jsonOK(w, publisherAttestationView{State: publisherStateKeyUnavailable})
		return
	}
	ctx, cancel := profileDetachedContext(r.Context(), attestationFlowTimeout)
	defer cancel()
	jsonOK(w, s.publisherAttestation.attest(ctx, true))
}

func (s *Server) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	force := r.URL.Query().Get("refresh") == "1"
	forceProviders := force || r.URL.Query().Get("providers") == "1"
	jsonOK(w, s.profileAuth.snapshotWithOptions(r.Context(), force, forceProviders))
}

func (s *Server) handleProfileLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Login    string `json:"login"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeProfileBody(w, r, &body, 16<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.login(r.Context(), firstNonEmpty(body.Login, body.Email), body.Password)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

func (s *Server) handleProfileRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username   string `json:"username"`
		Email      string `json:"email"`
		Password   string `json:"password"`
		InviteCode string `json:"invite_code"`
	}
	if err := decodeProfileBody(w, r, &body, 16<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	result, err := s.profileAuth.register(r.Context(), body.Username, body.Email, body.Password, body.InviteCode)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, result)
}

func (s *Server) handleProfileVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := decodeProfileBody(w, r, &body, 8<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.verifyEmail(r.Context(), body.Email, body.Code)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

func (s *Server) handleProfileResendVerification(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := decodeProfileBody(w, r, &body, 8<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	msg, err := s.profileAuth.resendVerification(r.Context(), body.Email)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "message": msg})
}

func (s *Server) handleProfileForgotPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := decodeProfileBody(w, r, &body, 8<<10, true); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	msg, err := s.profileAuth.forgotPassword(r.Context(), body.Email)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "message": msg})
}

func (s *Server) handleProfileLogout(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, s.profileAuth.logout(r.Context()))
}

func (s *Server) profileOAuthCallbackURL(r *http.Request) (string, error) {
	if port := s.apiPort(); port > 0 {
		return fmt.Sprintf("http://127.0.0.1:%d/api/v1/profile/oauth/callback", port), nil
	}
	if requestHostIsLocal(r) {
		host, port, err := net.SplitHostPort(strings.TrimSpace(r.Host))
		if err == nil && port != "" {
			if strings.EqualFold(host, "localhost") {
				host = "127.0.0.1"
			}
			if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.IsLoopback() {
				if ip.To4() == nil {
					return fmt.Sprintf("http://[::1]:%s/api/v1/profile/oauth/callback", port), nil
				}
				return fmt.Sprintf("http://%s:%s/api/v1/profile/oauth/callback", ip.String(), port), nil
			}
		}
	}
	return "", fmt.Errorf("local OAuth callback address is unavailable")
}

func (s *Server) handleProfileOAuthStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	callbackURL, err := s.profileOAuthCallbackURL(r)
	if err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "callback_unavailable"})
		return
	}
	state, opened, err := s.profileAuth.startOAuth(body.Provider, callbackURL)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{
		"flow_id":        state.FlowID,
		"provider":       state.Provider,
		"status":         state.Status,
		"authorize_url":  state.AuthorizeURL,
		"browser_opened": opened,
	})
}

func (s *Server) handleProfileOAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, s.profileAuth.currentOAuthPublicState())
}

func (s *Server) handleProfileOAuthComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FlowID     string `json:"flow_id"`
		Username   string `json:"username"`
		InviteCode string `json:"invite_code"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.completeOAuth(r.Context(), body.FlowID, body.Username, body.InviteCode)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

func (s *Server) handleProfileOAuthCancel(w http.ResponseWriter, r *http.Request) {
	s.profileAuth.cancelOAuth(true)
	jsonOK(w, map[string]string{"status": "idle"})
}

func (s *Server) handleProfileOAuthLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FlowID string `json:"flow_id"`
		Code   string `json:"code"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.confirmOAuthLink(r.Context(), body.FlowID, body.Code)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

func (s *Server) handleProfileEmailChange(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email           string `json:"email"`
		CurrentPassword string `json:"current_password"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	res, err := s.profileAuth.requestEmailChange(r.Context(), body.Email, body.CurrentPassword)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	payload := map[string]interface{}{"ok": true, "step": res.Step, "email": res.Email}
	if res.CurrentEmail != "" {
		payload["current_email"] = res.CurrentEmail
	}
	jsonOK(w, payload)
}

func (s *Server) handleProfileEmailConfirmCurrent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	res, err := s.profileAuth.confirmCurrentEmailChange(r.Context(), body.Code)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "step": res.Step, "email": res.Email})
}

func (s *Server) handleProfileEmailConfirm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.confirmEmailChange(r.Context(), body.Code)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

func (s *Server) handleProfilePasswordCode(w http.ResponseWriter, r *http.Request) {
	email, err := s.profileAuth.requestPasswordCode(r.Context())
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "email": email})
}

func (s *Server) handleProfilePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if err := decodeProfileBody(w, r, &body, 4<<10, false); err != nil {
		jsonStatus(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body.", "code": "invalid_json"})
		return
	}
	snap, err := s.profileAuth.setPassword(r.Context(), body.Code, body.Password)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, snap)
}

var oauthCallbackTemplate = template.Must(template.New("oauth-callback").Parse(`<!doctype html>
<html lang="{{.Lang}}" dir="{{.Dir}}"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="dark">
<title>{{.Title}} — Multidex</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px;
         background: #070b11; color: #deecff; font: 14px/1.55 "Segoe UI", Inter, system-ui, sans-serif; }
  main { width: 100%; max-width: 420px; padding: 28px 26px; border-radius: 14px;
         border: 1px solid rgba(0, 231, 255, .18); background: rgba(14, 21, 33, .92);
         box-shadow: 0 24px 64px rgba(0, 0, 0, .55); }
  .badge { display: inline-flex; align-items: center; gap: 6px; padding: 3px 10px; border-radius: 999px;
           font-size: 11px; line-height: 16px; font-weight: 600; letter-spacing: .08em; text-transform: uppercase;
           margin-bottom: 14px; }
  .badge--ok { color: #00e7ff; background: rgba(0, 231, 255, .1); border: 1px solid rgba(0, 231, 255, .28); }
  .badge--err { color: #ff6b81; background: rgba(255, 95, 120, .1); border: 1px solid rgba(255, 95, 120, .28); }
  h1 { margin: 0 0 8px; font-size: 19px; font-weight: 600; letter-spacing: .01em; }
  p { margin: 0; color: #9eb3cc; font-size: 13.5px; }
  p.detail { margin-top: 10px; color: #7f93ab; font-size: 12.5px; overflow-wrap: anywhere; }
  .handle { color: #00e7ff; font-weight: 600; }
</style>
</head><body>
<main>
  <div class="badge {{if .OK}}badge--ok{{else}}badge--err{{end}}">{{.Badge}}</div>
  <h1>{{.Heading}}</h1>
  <p>{{.Body}}{{if .Handle}} <span class="handle">@{{.Handle}}</span>{{end}}</p>
  {{if .Detail}}<p class="detail">{{.Detail}}</p>{{end}}
</main>
{{with .CloseScript}}<script>{{.}}</script>{{end}}
</body></html>`))

// profileCallbackCloseScript closes the return tab after 10 s. Browsers allow it for a tab whose history holds only
// this page or that a script opened; otherwise the tab stays, as its text already allows.
const profileCallbackCloseScript = `setTimeout(function(){window.close()},10000)`

// profileCallbackCSP allows no script but the close script, by its hash.
var profileCallbackCSP = func() string {
	sum := sha256.Sum256([]byte(profileCallbackCloseScript))
	return "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; base-uri 'none'; frame-ancestors 'none'"
}()

// profileCallbackDefaults are the English texts of the OAuth return page, used when a locale file cannot be read.
// The page speaks every UI language from the same locale files as the webapp (AUTH-10).
var profileCallbackDefaults = map[string]string{
	"profile.callback_title_almost":     "Almost done",
	"profile.callback_title_signed_in":  "Signed in",
	"profile.callback_title_failed":     "Sign-in failed",
	"profile.callback_badge_error":      "Error",
	"profile.callback_code_heading":     "Enter the code from the email in Multidex",
	"profile.callback_code_body":        "An account with this email already exists. We sent a code to it: enter it in Multidex to link this sign-in. You can close this tab.",
	"profile.callback_username_heading": "Choose your @username in Multidex",
	"profile.callback_username_body":    "You can close this tab and return to Multidex to pick your permanent handle.",
	"profile.callback_close_body":       "You can close this tab and return to Multidex.",
	"profile.callback_failed_heading":   "Sign-in could not be completed",
	"profile.callback_handled_heading":  "This sign-in is already handled",
	profileCallbackErrExpired:           "This sign-in session has expired or was cancelled. Start again from Multidex.",
	profileCallbackErrState:             "Sign-in state mismatch. Start again from Multidex.",
	profileCallbackErrRefused:           "The sign-in was not completed. Start again from Multidex.",
	"profile.err_account_exists":        "An account with this email already exists. Sign in with its password.",
	"profile.err_code_not_sent":         "Couldn't send the code. Try again later.",
	"profile.err_token_unverifiable":    "Couldn't verify the response from the authentication service. Check the service address or try again later.",
	"profile.iam_unreachable":           "Authentication service is currently unreachable.",
}

type profileCallbackPage struct {
	Lang        string
	Dir         string
	Title       string
	Badge       string
	Heading     string
	Body        string
	Detail      string
	Handle      string
	OK          bool
	CloseScript template.JS
}

// profileCallbackTranslator returns the language the return page speaks and its translations. The page opens in the
// system browser, so that browser's Accept-Language chooses, as it always has; the choice now covers every UI
// language (best q-value), not only Russian and English.
func profileCallbackTranslator(webFS fs.FS, acceptLanguage string) (string, func(string) string) {
	lang := "en"
	dictionaries := []map[string]string{}
	if catalog, err := readUILanguages(webFS); err == nil {
		supported := make(map[string]bool, len(catalog.Languages))
		for _, language := range catalog.Languages {
			supported[language.Code] = true
		}
		lang = preferredProfilePageLanguage(acceptLanguage, supported, catalog.DefaultLocale)
		for _, code := range []string{lang, catalog.DefaultLocale} {
			raw, err := fs.ReadFile(webFS, "i18n/"+code+".json")
			if err != nil {
				continue
			}
			var dictionary map[string]string
			if json.Unmarshal(raw, &dictionary) == nil {
				dictionaries = append(dictionaries, dictionary)
			}
		}
	}
	return lang, func(key string) string {
		for _, dictionary := range dictionaries {
			if text := strings.TrimSpace(dictionary[key]); text != "" {
				return text
			}
		}
		return profileCallbackDefaults[key]
	}
}

// preferredProfilePageLanguage picks the browser's most preferred language the UI has, honouring q-values.
func preferredProfilePageLanguage(header string, supported map[string]bool, fallback string) string {
	const maxAcceptLanguageBytes = 4096
	if len(header) > maxAcceptLanguageBytes {
		header = header[:maxAcceptLanguageBytes]
	}
	best, bestQuality := "", -1.0
	for _, preference := range strings.Split(header, ",") {
		parts := strings.Split(preference, ";")
		tag := strings.ToLower(strings.TrimSpace(parts[0]))
		if separator := strings.IndexAny(tag, "-_"); separator >= 0 {
			tag = tag[:separator]
		}
		if !supported[tag] {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			name, value, found := strings.Cut(parameter, "=")
			if !found || !strings.EqualFold(strings.TrimSpace(name), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || parsed < 0 || parsed > 1 {
				quality = 0
			} else {
				quality = parsed
			}
			break
		}
		if quality > 0 && quality > bestQuality {
			best, bestQuality = tag, quality
		}
	}
	if best == "" {
		if fallback == "" {
			return "en"
		}
		return fallback
	}
	return best
}

func renderProfileCallbackPage(lang string, tr func(string) string, outcome oauthCallbackOutcome) profileCallbackPage {
	page := profileCallbackPage{Lang: lang, Dir: "ltr", Badge: "Multidex", OK: outcome.OK || outcome.AlreadyHandled}
	if lang == "ar" {
		page.Dir = "rtl"
	}
	switch {
	case outcome.OK && outcome.NeedsCode:
		page.Title = tr("profile.callback_title_almost")
		page.Heading = tr("profile.callback_code_heading")
		page.Body = tr("profile.callback_code_body")
	case outcome.OK && outcome.NeedsHandle:
		page.Title = tr("profile.callback_title_almost")
		page.Heading = tr("profile.callback_username_heading")
		page.Body = tr("profile.callback_username_body")
	case outcome.OK:
		page.Title = tr("profile.callback_title_signed_in")
		page.Heading = page.Title
		page.Body = tr("profile.callback_close_body")
		page.Handle = outcome.Username
		page.CloseScript = profileCallbackCloseScript
	case outcome.AlreadyHandled:
		page.Title = tr("profile.callback_handled_heading")
		page.Heading = page.Title
		page.Body = tr("profile.callback_close_body")
		page.CloseScript = profileCallbackCloseScript
	default:
		page.Title = tr("profile.callback_title_failed")
		page.Badge = tr("profile.callback_badge_error")
		page.Heading = tr("profile.callback_failed_heading")
		page.Body = tr(firstNonEmpty(outcome.ErrorKey, profileCallbackErrRefused))
		page.Detail = outcome.ErrorDetail
	}
	return page
}

func (s *Server) handleProfileOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", profileCallbackCSP)
	w.Header().Add("Vary", "Accept-Language")

	q := r.URL.Query()
	outcome := s.profileAuth.handleOAuthCallback(
		r.Context(),
		firstNonEmpty(q.Get("code"), q.Get("exchange_code")),
		q.Get("state"),
		q.Get("error"),
		q.Get("error_description"),
	)

	lang, tr := profileCallbackTranslator(s.uiLanguagesFS, r.Header.Get("Accept-Language"))
	page := renderProfileCallbackPage(lang, tr, outcome)
	if !page.OK {
		w.WriteHeader(http.StatusBadRequest)
	}
	_ = oauthCallbackTemplate.Execute(w, page)
}
