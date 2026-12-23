// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// A title's look is a style contract, never code: the effect templates
// (markup, CSS, JS) are built into Multidex, and IAM/Playcore send only which
// templates to use and the values they read (colors, sizes, times). A value is
// a hex color or a number with an optional unit, so nothing in it can become
// markup, CSS rules, a URL or script.
const (
	avatarStyleFormat         = "mdx-title-style/1"
	avatarStyleMaxValues      = 96
	avatarStyleMaxValueLength = 32
	avatarPackageMaxFileBytes = 131072
	avatarStyleCacheDirName   = "profile-style-cache"
	pendingReadsMaxEntries    = 500
)

var (
	avatarPackageHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	avatarSwatchHexRe   = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	avatarStyleNameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	avatarStyleValueRe  = regexp.MustCompile(`^(?:#(?:[0-9a-f]{3}|[0-9a-f]{4}|[0-9a-f]{6}|[0-9a-f]{8})|-?(?:[0-9]{1,6}(?:\.[0-9]{1,4})?|\.[0-9]{1,4})(?:px|em|%|s|ms|deg)?)$`)
	// The templates Multidex has; an unknown one refuses the whole style.
	avatarStyleFrames = map[string]bool{"": true, "orbit": true, "sovereign": true, "tidal": true}
	avatarStyleBacks  = map[string]bool{"": true, "binary_rain": true, "tidal_wave": true, "constellation": true}
)

type profileTitleSwatch struct {
	Color        string `json:"color,omitempty"`
	LightColor   string `json:"light_color,omitempty"`
	BorderBottom string `json:"border_bottom,omitempty"`
	Glow         string `json:"glow,omitempty"`
}

// profileTitleStyle is the style contract of one title (avatarStyleFormat).
type profileTitleStyle struct {
	Format string           `json:"format"`
	Frame  string           `json:"frame"`
	Back   string           `json:"back"`
	Values titleStyleValues `json:"values"`
}

// titleStyleValues are a style's named values. Playcore (PHP) encodes an empty
// list as [], which reads as no values; any other array is refused.
type titleStyleValues map[string]string

func (v *titleStyleValues) UnmarshalJSON(raw []byte) error {
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "[]" || trimmed == "null" {
		*v = titleStyleValues{}
		return nil
	}
	values := map[string]string{}
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	*v = values
	return nil
}

type profileAvatarPackage struct {
	Success     bool                `json:"success"`
	TitleID     string              `json:"title_id"`
	Code        string              `json:"code,omitempty"`
	PackageHash string              `json:"package_hash"`
	Style       profileTitleStyle   `json:"style"`
	Swatch      *profileTitleSwatch `json:"swatch,omitempty"`
	Cached      bool                `json:"cached"`
}

type profileCachedAppearanceResponse struct {
	Success       bool                   `json:"success"`
	Cached        bool                   `json:"cached"`
	Appearance    *profileAppearance     `json:"appearance"`
	ActivePackage *profileAvatarPackage  `json:"active_package"`
	Packages      []profileAvatarPackage `json:"packages,omitempty"`
	PendingReads  map[string]string      `json:"pending_reads,omitempty"`
}

// computeAvatarPackageHash is the style's identity as Playcore computes it
// (AvatarPackage::hash): its templates and its values sorted by name, one per
// line. A style that draws nothing has no hash.
func computeAvatarPackageHash(style profileTitleStyle) string {
	if style.Frame == "" && style.Back == "" {
		return ""
	}
	names := make([]string, 0, len(style.Values))
	for name := range style.Values {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("mdx-title-style:v1\nframe:" + style.Frame + "\nback:" + style.Back + "\n")
	for _, name := range names {
		b.WriteString("value:" + name + "=" + style.Values[name] + "\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func normalizeProfileSwatch(in *profileTitleSwatch) (*profileTitleSwatch, error) {
	if in == nil {
		return nil, nil
	}
	check := func(v string) (string, error) {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			return "", nil
		}
		if !avatarSwatchHexRe.MatchString(v) {
			return "", presentationInvalid()
		}
		return v, nil
	}
	var out profileTitleSwatch
	var err error
	if out.Color, err = check(in.Color); err != nil {
		return nil, err
	}
	if out.LightColor, err = check(in.LightColor); err != nil {
		return nil, err
	}
	if out.BorderBottom, err = check(in.BorderBottom); err != nil {
		return nil, err
	}
	if out.Glow, err = check(in.Glow); err != nil {
		return nil, err
	}
	if out.Color == "" && out.LightColor == "" && out.BorderBottom == "" && out.Glow == "" {
		return nil, nil
	}
	return &out, nil
}

// validateTitleStyle accepts only the contract: the known format and
// templates, and named values that are a hex color or a number with a unit.
func validateTitleStyle(style profileTitleStyle) error {
	if style.Format != avatarStyleFormat || !avatarStyleFrames[style.Frame] || !avatarStyleBacks[style.Back] || len(style.Values) > avatarStyleMaxValues {
		return presentationInvalid()
	}
	for name, value := range style.Values {
		if !avatarStyleNameRe.MatchString(name) || len(value) > avatarStyleMaxValueLength || !avatarStyleValueRe.MatchString(value) {
			return presentationInvalid()
		}
	}
	return nil
}

func normalizeAvatarPackage(raw []byte, expectedTitleID, expectedHash string) (profileAvatarPackage, error) {
	var out profileAvatarPackage
	if len(raw) > avatarPackageMaxFileBytes || json.Unmarshal(raw, &out) != nil || !out.Success {
		return out, presentationInvalid()
	}
	if !profileItemID.MatchString(out.TitleID) || (expectedTitleID != "" && out.TitleID != expectedTitleID) {
		return out, presentationInvalid()
	}
	if len(out.Code) > 128 || !avatarPackageHashRe.MatchString(out.PackageHash) {
		return out, presentationInvalid()
	}
	if err := validateTitleStyle(out.Style); err != nil {
		return out, err
	}
	actualHash := computeAvatarPackageHash(out.Style)
	if actualHash == "" || actualHash != out.PackageHash {
		return out, presentationInvalid()
	}
	if expectedHash != "" && out.PackageHash != expectedHash {
		return out, presentationInvalid()
	}
	swatch, err := normalizeProfileSwatch(out.Swatch)
	if err != nil {
		return out, err
	}
	out.Swatch = swatch
	out.Success = true
	return out, nil
}

// profileStyleCache stores avatar style packages permanently per (IAM origin, user ID)
// until access to an item is revoked or the item's package_hash changes.
// Sign-out intentionally preserves cached files on disk for that user ID while isolating
// each account under its own hashed scope directory.
type profileStyleCache struct {
	mu      sync.Mutex
	rootDir string
	// In-memory fallback used only when Multidex runs without a securityDir (unit tests).
	memStates       map[string]profileAppearance
	memPackages     map[string]map[string]profileAvatarPackage
	memPendingReads map[string]map[string]string
}

func newProfileStyleCache(securityDir string) *profileStyleCache {
	root := ""
	if strings.TrimSpace(securityDir) != "" {
		root = filepath.Join(securityDir, avatarStyleCacheDirName)
	}
	return &profileStyleCache{
		rootDir:         root,
		memStates:       map[string]profileAppearance{},
		memPackages:     map[string]map[string]profileAvatarPackage{},
		memPendingReads: map[string]map[string]string{},
	}
}

func avatarCacheScopeParts(origin, userID string) (string, string, bool) {
	normOrigin := strings.TrimRight(strings.ToLower(strings.TrimSpace(origin)), "/")
	normUser := strings.TrimSpace(userID)
	if normOrigin == "" || normUser == "" {
		return "", "", false
	}
	oh := sha256.Sum256([]byte("origin:" + normOrigin))
	uh := sha256.Sum256([]byte("user:" + normUser))
	return hex.EncodeToString(oh[:8]), "u-" + hex.EncodeToString(uh[:12]), true
}

func (c *profileStyleCache) scopeKey(origin, userID string) (string, bool) {
	o, u, ok := avatarCacheScopeParts(origin, userID)
	if !ok {
		return "", false
	}
	return o + "/" + u, true
}

func (c *profileStyleCache) scopeDir(origin, userID string) (string, bool) {
	if c.rootDir == "" {
		return "", false
	}
	o, u, ok := avatarCacheScopeParts(origin, userID)
	if !ok {
		return "", false
	}
	return filepath.Join(c.rootDir, o, u), true
}

func writeFileAtomicMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func (c *profileStyleCache) ReadCachedAppearance(origin, userID string) profileCachedAppearanceResponse {
	resp := profileCachedAppearanceResponse{Success: true}
	c.mu.Lock()
	defer c.mu.Unlock()

	if pending := c.readPendingReadsLocked(origin, userID); len(pending) > 0 {
		resp.PendingReads = pending
	}

	state, ok := c.readStateLocked(origin, userID)
	if !ok {
		return resp
	}
	resp.Cached = true
	resp.Appearance = &state
	for _, title := range state.Titles {
		if title.PackageHash == nil || *title.PackageHash == "" {
			continue
		}
		if pkg, hit := c.getPackageLocked(origin, userID, title.ID, *title.PackageHash); hit {
			resp.Packages = append(resp.Packages, pkg)
			if state.ActiveTitle != nil && state.ActiveTitle.ID == title.ID {
				activeCopy := pkg
				resp.ActivePackage = &activeCopy
			}
		}
	}
	return resp
}

func normalizePendingReads(raw []byte) (map[string]string, error) {
	if len(raw) > avatarPackageMaxFileBytes {
		return nil, presentationInvalid()
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(parsed))
	for id, ts := range parsed {
		if !profileItemID.MatchString(id) {
			continue
		}
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			continue
		}
		out[id] = ts
		if len(out) >= pendingReadsMaxEntries {
			break
		}
	}
	return out, nil
}

func (c *profileStyleCache) readPendingReadsLocked(origin, userID string) map[string]string {
	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return nil
		}
		stored := c.memPendingReads[key]
		if len(stored) == 0 {
			return nil
		}
		out := make(map[string]string, len(stored))
		for id, ts := range stored {
			out[id] = ts
		}
		return out
	}
	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return nil
	}
	path := filepath.Join(dir, "pending-reads.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out, err := normalizePendingReads(raw)
	if err != nil {
		_ = os.Remove(path)
		return nil
	}
	return out
}

func (c *profileStyleCache) writePendingReadsLocked(origin, userID string, entries map[string]string) {
	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return
		}
		if len(entries) == 0 {
			delete(c.memPendingReads, key)
			return
		}
		cp := make(map[string]string, len(entries))
		for id, ts := range entries {
			cp[id] = ts
		}
		c.memPendingReads[key] = cp
		return
	}
	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return
	}
	path := filepath.Join(dir, "pending-reads.json")
	if len(entries) == 0 {
		_ = os.Remove(path)
		return
	}
	if data, err := json.Marshal(entries); err == nil {
		_ = writeFileAtomicMode(path, data, 0o600)
	}
}

func (c *profileStyleCache) AddPendingRead(origin, userID, id, readAt string) {
	if !profileItemID.MatchString(id) {
		return
	}
	if _, err := time.Parse(time.RFC3339, readAt); err != nil {
		readAt = time.Now().UTC().Format(time.RFC3339)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.readPendingReadsLocked(origin, userID)
	if entries == nil {
		entries = map[string]string{}
	}
	if _, exists := entries[id]; exists {
		return
	}
	if len(entries) >= pendingReadsMaxEntries {
		// Evict the oldest entry so the queue remains bounded.
		oldestID, oldestTS := "", ""
		for eid, ets := range entries {
			if oldestID == "" || ets < oldestTS {
				oldestID, oldestTS = eid, ets
			}
		}
		if oldestID != "" {
			delete(entries, oldestID)
		}
	}
	entries[id] = readAt
	c.writePendingReadsLocked(origin, userID, entries)
}

func (c *profileStyleCache) RemovePendingRead(origin, userID, id string) {
	if !profileItemID.MatchString(id) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.readPendingReadsLocked(origin, userID)
	if len(entries) == 0 {
		return
	}
	if _, exists := entries[id]; !exists {
		return
	}
	delete(entries, id)
	c.writePendingReadsLocked(origin, userID, entries)
}

func (c *profileStyleCache) ReconcilePendingReads(origin, userID string, notes profileNotifications) {
	if notes.Enabled != nil && !*notes.Enabled {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.readPendingReadsLocked(origin, userID)
	if len(entries) == 0 {
		return
	}
	changed := false
	if notes.UnreadCount == 0 {
		entries = nil
		changed = true
	} else {
		for _, n := range notes.Notifications {
			if n.ReadAt != nil {
				if _, exists := entries[n.ID]; exists {
					delete(entries, n.ID)
					changed = true
				}
			}
		}
	}
	if changed {
		c.writePendingReadsLocked(origin, userID, entries)
	}
}

// Appearance returns the titles IAM last told for this account.
func (c *profileStyleCache) Appearance(origin, userID string) (profileAppearance, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readStateLocked(origin, userID)
}

func (c *profileStyleCache) readStateLocked(origin, userID string) (profileAppearance, bool) {
	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return profileAppearance{}, false
		}
		st, exists := c.memStates[key]
		return st, exists
	}
	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return profileAppearance{}, false
	}
	statePath := filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil || len(raw) > avatarPackageMaxFileBytes {
		return profileAppearance{}, false
	}
	out, err := normalizeProfileAppearance(raw)
	if err != nil {
		_ = os.Remove(statePath)
		return profileAppearance{}, false
	}
	return out, true
}

func (c *profileStyleCache) GetPackage(origin, userID, titleID, expectedHash string) (profileAvatarPackage, bool) {
	if !profileItemID.MatchString(titleID) {
		return profileAvatarPackage{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getPackageLocked(origin, userID, titleID, expectedHash)
}

func (c *profileStyleCache) getPackageLocked(origin, userID, titleID, expectedHash string) (profileAvatarPackage, bool) {
	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return profileAvatarPackage{}, false
		}
		pkgs := c.memPackages[key]
		if pkgs == nil {
			return profileAvatarPackage{}, false
		}
		pkg, exists := pkgs[titleID]
		if !exists {
			return profileAvatarPackage{}, false
		}
		if (expectedHash != "" && pkg.PackageHash != expectedHash) || computeAvatarPackageHash(pkg.Style) != pkg.PackageHash {
			delete(pkgs, titleID)
			return profileAvatarPackage{}, false
		}
		pkg.Success = true
		pkg.Cached = true
		return pkg, true
	}
	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return profileAvatarPackage{}, false
	}
	pkgPath := filepath.Join(dir, "pkg-"+titleID+".json")
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return profileAvatarPackage{}, false
	}
	pkg, err := normalizeAvatarPackage(raw, titleID, expectedHash)
	if err != nil {
		_ = os.Remove(pkgPath)
		return profileAvatarPackage{}, false
	}
	pkg.Success = true
	pkg.Cached = true
	return pkg, true
}

func (c *profileStyleCache) PutPackage(origin, userID string, pkg profileAvatarPackage) error {
	if !profileItemID.MatchString(pkg.TitleID) || !avatarPackageHashRe.MatchString(pkg.PackageHash) {
		return presentationInvalid()
	}
	if err := validateTitleStyle(pkg.Style); err != nil {
		return err
	}
	if computeAvatarPackageHash(pkg.Style) != pkg.PackageHash {
		return presentationInvalid()
	}
	pkg.Success = true
	pkg.Cached = true

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return nil
		}
		if c.memPackages[key] == nil {
			c.memPackages[key] = map[string]profileAvatarPackage{}
		}
		c.memPackages[key][pkg.TitleID] = pkg
		return nil
	}
	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return nil
	}
	data, err := json.Marshal(pkg)
	if err != nil {
		return err
	}
	return writeFileAtomicMode(filepath.Join(dir, "pkg-"+pkg.TitleID+".json"), data, 0o600)
}

func (c *profileStyleCache) DeletePackage(origin, userID, titleID string) {
	if !profileItemID.MatchString(titleID) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rootDir == "" {
		if key, ok := c.scopeKey(origin, userID); ok && c.memPackages[key] != nil {
			delete(c.memPackages[key], titleID)
		}
		return
	}
	if dir, ok := c.scopeDir(origin, userID); ok {
		_ = os.Remove(filepath.Join(dir, "pkg-"+titleID+".json"))
	}
}

// ReconcileAppearance updates the user's cached appearance snapshot and permanently deletes
// any cached item package whose access was revoked (no longer owned) or whose package_hash
// changed or was cleared.
func (c *profileStyleCache) ReconcileAppearance(origin, userID string, appearance profileAppearance) {
	if appearance.Enabled != nil && !*appearance.Enabled {
		return
	}
	ownedHashes := make(map[string]string, len(appearance.Titles))
	for _, t := range appearance.Titles {
		h := ""
		if t.PackageHash != nil {
			h = *t.PackageHash
		}
		ownedHashes[t.ID] = h
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rootDir == "" {
		key, ok := c.scopeKey(origin, userID)
		if !ok {
			return
		}
		c.memStates[key] = appearance
		if pkgs := c.memPackages[key]; pkgs != nil {
			for tid, cachedPkg := range pkgs {
				wantHash, owned := ownedHashes[tid]
				if !owned || wantHash == "" || cachedPkg.PackageHash != wantHash {
					delete(pkgs, tid)
				}
			}
		}
		return
	}

	dir, ok := c.scopeDir(origin, userID)
	if !ok {
		return
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "pkg-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			tid := strings.TrimSuffix(strings.TrimPrefix(name, "pkg-"), ".json")
			wantHash, owned := ownedHashes[tid]
			pkgPath := filepath.Join(dir, name)
			if !owned || wantHash == "" {
				_ = os.Remove(pkgPath)
				continue
			}
			raw, err := os.ReadFile(pkgPath)
			if err != nil {
				_ = os.Remove(pkgPath)
				continue
			}
			if _, err := normalizeAvatarPackage(raw, tid, wantHash); err != nil {
				_ = os.Remove(pkgPath)
			}
		}
	}
	if data, err := json.Marshal(appearance); err == nil {
		_ = writeFileAtomicMode(filepath.Join(dir, "state.json"), data, 0o600)
	}
}
