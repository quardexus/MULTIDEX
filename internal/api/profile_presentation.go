// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

var profileItemID = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

type profileTitle struct {
	ID          string              `json:"id"`
	Code        string              `json:"code"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	EffectKey   string              `json:"effect_key"`
	PackageHash *string             `json:"package_hash,omitempty"`
	Swatch      *profileTitleSwatch `json:"swatch,omitempty"`
	SortOrder   *int64              `json:"sort_order,omitempty"`
}
type profileAppearance struct {
	Success       bool           `json:"success"`
	Enabled       *bool          `json:"enabled,omitempty"`
	Titles        []profileTitle `json:"titles"`
	ActiveTitleID *string        `json:"active_title_id"`
	ActiveTitle   *profileTitle  `json:"active_title"`
	Revision      int64          `json:"revision"`
}
type profileNotification struct {
	ID        string  `json:"id"`
	Text      string  `json:"text"`
	CreatedAt string  `json:"created_at"`
	ReadAt    *string `json:"read_at"`
}
type profileNotifications struct {
	Success       bool                  `json:"success"`
	Enabled       *bool                 `json:"enabled,omitempty"`
	Notifications []profileNotification `json:"notifications"`
	UnreadCount   int64                 `json:"unread_count"`
	NextCursor    *string               `json:"next_cursor"`
}
type profileInviteItem struct {
	ID                 string  `json:"id"`
	Code               *string `json:"code"`
	CodeHint           string  `json:"code_hint"`
	GrantsDepth        int     `json:"grants_depth"`
	GrantsWaveName     *string `json:"grants_wave_name"`
	Status             string  `json:"status"`
	CreatedAt          *string `json:"created_at"`
	RedeemedAt         *string `json:"redeemed_at"`
	RedeemedByUsername *string `json:"redeemed_by_username"`
}
type profileInvites struct {
	Success        bool                `json:"success"`
	Enabled        bool                `json:"enabled"`
	Member         bool                `json:"member"`
	Depth          *int                `json:"depth"`
	OwnWaveName    *string             `json:"own_wave_name"`
	GrantsDepth    *int                `json:"grants_depth"`
	GrantsWaveName *string             `json:"grants_wave_name"`
	OnlineDays     int                 `json:"online_days"`
	RequiredDays   int                 `json:"required_days"`
	Unlocked       bool                `json:"unlocked"`
	UnlockedAt     *string             `json:"unlocked_at"`
	Invites        []profileInviteItem `json:"invites"`
}

func profileChangedError() error {
	return &iamError{HTTPStatus: http.StatusConflict, Code: "profile_changed", Message: "The signed-in profile changed. Refresh the profile and try again."}
}
func presentationInvalid() error {
	return &iamError{HTTPStatus: http.StatusBadGateway, Code: "profile_invalid_response", Message: "The profile service returned an invalid response."}
}
func presentationInputError() error {
	return &iamError{HTTPStatus: http.StatusUnprocessableEntity, Code: "invalid_fields", Message: "Invalid profile request."}
}

// The epoch is a precondition, never an identity/permission supplied to IAM. Before dispatch it must match
// the session generation the window saw; across a silent same-account access-token refresh inside this call
// (which advances sessionGen without changing accountGen), the bound accountLifecycle must remain current.
// Logout, account switch, or session expiry still fails closed with 409 profile_changed.
func (m *profileAuthManager) presentationJSON(ctx context.Context, epoch uint64, method, path string, body interface{}) ([]byte, error) {
	origin, lifecycle, valid := m.capturePresentationLifecycle(epoch)
	if !valid {
		return nil, profileChangedError()
	}
	refreshBudget := m.requestBudget
	if refreshBudget <= 0 {
		refreshBudget = profileRequestBudget
	}
	refreshCtx, cancelRefresh := profileDetachedContext(ctx, refreshBudget)
	m.ensureFreshSessionForLifecycle(refreshCtx, lifecycle, false)
	cancelRefresh()
	m.mu.Lock()
	valid = m.presentationLifecycleMatchesLocked(origin, lifecycle)
	access := m.accessToken
	m.mu.Unlock()
	if !valid {
		return nil, profileChangedError()
	}
	if access == "" {
		return nil, &iamError{HTTPStatus: 503, Code: "profile_service_unavailable", Message: "Profile services are currently unavailable."}
	}
	status, raw, err := m.doIAMJSON(ctx, method, path, body, map[string]string{"Authorization": "Bearer " + access})
	m.mu.Lock()
	valid = m.presentationLifecycleMatchesLocked(origin, lifecycle)
	m.mu.Unlock()
	if !valid {
		return nil, profileChangedError()
	}
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		// Reconcile the session with a detached context, never replaying a possibly stale mutation.
		retryCtx, cancelRetry := profileDetachedContext(ctx, refreshBudget)
		m.ensureFreshSessionForLifecycle(retryCtx, lifecycle, true)
		cancelRetry()
		return nil, profileChangedError()
	}
	if status < 200 || status >= 300 {
		return nil, parseIAMError(status, raw)
	}
	return raw, nil
}

func normalizeProfileAppearance(raw []byte) (profileAppearance, error) {
	var out profileAppearance
	if json.Unmarshal(raw, &out) != nil || !out.Success || out.Revision < 0 || len(out.Titles) > 1000 {
		return out, presentationInvalid()
	}
	if out.Enabled != nil && !*out.Enabled {
		out.Titles, out.ActiveTitleID, out.ActiveTitle, out.Revision = []profileTitle{}, nil, nil, 0
		return out, nil
	}
	seen := map[string]bool{}
	for i := range out.Titles {
		t := &out.Titles[i]
		if !profileItemID.MatchString(t.ID) || seen[t.ID] || t.Name == "" || utf8.RuneCountInString(t.Name) > 160 || len(t.Code) > 128 || utf8.RuneCountInString(t.Description) > 4000 {
			return out, presentationInvalid()
		}
		seen[t.ID] = true
		// Older IAM versions omit this field. Keep absence distinct from rank 0,
		// and only forward integers that the JavaScript client can represent exactly.
		if t.SortOrder != nil && (*t.SortOrder < 0 || *t.SortOrder > 9007199254740991) {
			return out, presentationInvalid()
		}
		if t.EffectKey != "alpha" && t.EffectKey != "beta" && t.EffectKey != "super_admin" && t.EffectKey != "tidal" && t.EffectKey != "custom" {
			t.EffectKey = "none"
		}
		if t.PackageHash != nil {
			if *t.PackageHash == "" {
				t.PackageHash = nil
			} else if !avatarPackageHashRe.MatchString(*t.PackageHash) {
				return out, presentationInvalid()
			}
		}
		if t.Swatch != nil {
			swatch, err := normalizeProfileSwatch(t.Swatch)
			if err != nil {
				return out, err
			}
			t.Swatch = swatch
		}
	}
	// Re-derive the active DTO from the owned list, ignoring an inconsistent/unowned active object.
	out.ActiveTitle = nil
	if out.ActiveTitleID != nil {
		for i := range out.Titles {
			if out.Titles[i].ID == *out.ActiveTitleID {
				t := out.Titles[i]
				out.ActiveTitle = &t
				break
			}
		}
		if out.ActiveTitle == nil {
			out.ActiveTitleID = nil
		}
	}
	if out.Titles == nil {
		out.Titles = []profileTitle{}
	}
	return out, nil
}

func normalizeProfileNotifications(raw []byte) (profileNotifications, error) {
	var out profileNotifications
	if json.Unmarshal(raw, &out) != nil || !out.Success || out.UnreadCount < 0 || len(out.Notifications) > 50 {
		return out, presentationInvalid()
	}
	if out.Enabled != nil && !*out.Enabled {
		out.Notifications, out.UnreadCount, out.NextCursor = []profileNotification{}, 0, nil
		return out, nil
	}
	if out.NextCursor != nil && len(*out.NextCursor) > 512 {
		return out, presentationInvalid()
	}
	seen := map[string]bool{}
	for _, n := range out.Notifications {
		if !profileItemID.MatchString(n.ID) || seen[n.ID] || utf8.RuneCountInString(n.Text) > 4000 {
			return out, presentationInvalid()
		}
		if _, err := time.Parse(time.RFC3339, n.CreatedAt); err != nil {
			return out, presentationInvalid()
		}
		if n.ReadAt != nil {
			if _, err := time.Parse(time.RFC3339, *n.ReadAt); err != nil {
				return out, presentationInvalid()
			}
		}
		seen[n.ID] = true
	}
	if out.Notifications == nil {
		out.Notifications = []profileNotification{}
	}
	return out, nil
}

func normalizeProfileInvites(raw []byte) (profileInvites, error) {
	var out profileInvites
	if json.Unmarshal(raw, &out) != nil || !out.Success {
		return out, presentationInvalid()
	}
	if !out.Enabled {
		out.Member = false
		out.Depth = nil
		out.OwnWaveName = nil
		out.GrantsDepth = nil
		out.GrantsWaveName = nil
		out.OnlineDays = 0
		if out.RequiredDays <= 0 {
			out.RequiredDays = 7
		}
		out.Unlocked = false
		out.UnlockedAt = nil
		out.Invites = []profileInviteItem{}
		return out, nil
	}
	if out.OnlineDays < 0 || out.OnlineDays > 10000 || out.RequiredDays < 1 || out.RequiredDays > 365 || len(out.Invites) > 100 {
		return out, presentationInvalid()
	}
	if out.Depth != nil && (*out.Depth < 0 || *out.Depth > 1000000) {
		return out, presentationInvalid()
	}
	if out.GrantsDepth != nil && (*out.GrantsDepth < 1 || *out.GrantsDepth > 1000000) {
		return out, presentationInvalid()
	}
	if out.OwnWaveName != nil && utf8.RuneCountInString(*out.OwnWaveName) > 64 {
		return out, presentationInvalid()
	}
	if out.GrantsWaveName != nil && utf8.RuneCountInString(*out.GrantsWaveName) > 64 {
		return out, presentationInvalid()
	}
	if out.UnlockedAt != nil {
		if *out.UnlockedAt == "" {
			out.UnlockedAt = nil
		} else if _, err := time.Parse(time.RFC3339, *out.UnlockedAt); err != nil {
			return out, presentationInvalid()
		}
	}
	seen := map[string]bool{}
	for i := range out.Invites {
		it := &out.Invites[i]
		if !profileItemID.MatchString(it.ID) || seen[it.ID] || it.GrantsDepth < 1 || it.GrantsDepth > 1000000 || len(it.CodeHint) > 16 {
			return out, presentationInvalid()
		}
		if it.Status != "active" && it.Status != "redeemed" && it.Status != "revoked" {
			return out, presentationInvalid()
		}
		if it.GrantsWaveName != nil && utf8.RuneCountInString(*it.GrantsWaveName) > 64 {
			return out, presentationInvalid()
		}
		if it.Code != nil {
			if it.Status != "active" || *it.Code == "" {
				it.Code = nil
			} else if len(*it.Code) > 64 {
				return out, presentationInvalid()
			}
		}
		if it.CreatedAt != nil {
			if *it.CreatedAt == "" {
				it.CreatedAt = nil
			} else if _, err := time.Parse(time.RFC3339, *it.CreatedAt); err != nil {
				return out, presentationInvalid()
			}
		}
		if it.RedeemedAt != nil {
			if *it.RedeemedAt == "" {
				it.RedeemedAt = nil
			} else if _, err := time.Parse(time.RFC3339, *it.RedeemedAt); err != nil {
				return out, presentationInvalid()
			}
		}
		if it.RedeemedByUsername != nil {
			if it.Status != "redeemed" || *it.RedeemedByUsername == "" {
				it.RedeemedByUsername = nil
			} else if len(*it.RedeemedByUsername) > 100 {
				return out, presentationInvalid()
			}
		}
		seen[it.ID] = true
	}
	if out.Invites == nil {
		out.Invites = []profileInviteItem{}
	}
	return out, nil
}

func (s *Server) setupProfilePresentationRoutes() {
	s.mux.HandleFunc("GET /api/v1/profile/appearance", s.profileAuth.withRequestBudget(s.handleProfileAppearance))
	s.mux.HandleFunc("POST /api/v1/profile/appearance", s.profileAuth.withRequestBudget(s.handleProfileAppearance))
	s.mux.HandleFunc("GET /api/v1/profile/appearance/cached", s.profileAuth.withRequestBudget(s.handleProfileAppearanceCached))
	s.mux.HandleFunc("GET /api/v1/profile/appearance/package", s.profileAuth.withRequestBudget(s.handleProfileAppearancePackage))
	s.mux.HandleFunc("GET /api/v1/profile/notifications", s.profileAuth.withRequestBudget(s.handleProfileNotifications))
	s.mux.HandleFunc("POST /api/v1/profile/notifications/read", s.profileAuth.withRequestBudget(s.handleProfileNotificationRead))
	s.mux.HandleFunc("GET /api/v1/profile/invites", s.profileAuth.withRequestBudget(s.handleProfileInvites))
}

func (m *profileAuthManager) capturePresentationLifecycle(epoch uint64) (origin string, lifecycle accountLifecycle, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	if m.sessionGen != epoch || m.user == nil || m.user.ID == "" || m.refreshToken == "" {
		return "", accountLifecycle{}, false
	}
	return m.baseURL, accountLifecycle{accountGen: m.accountGen, userID: m.user.ID}, true
}

func (m *profileAuthManager) presentationLifecycleMatchesLocked(origin string, lifecycle accountLifecycle) bool {
	return m.baseURL == origin && m.user != nil && m.user.ID != "" && m.refreshToken != "" &&
		m.accountGen == lifecycle.accountGen && m.user.ID == lifecycle.userID
}

func (m *profileAuthManager) presentationLifecycleMatches(origin string, lifecycle accountLifecycle) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.presentationLifecycleMatchesLocked(origin, lifecycle)
}

func (m *profileAuthManager) presentationIdentity(epoch uint64) (origin string, userID string, ok bool) {
	origin, lifecycle, ok := m.capturePresentationLifecycle(epoch)
	return origin, lifecycle.userID, ok
}
func presentationEpoch(r *http.Request) (uint64, error) {
	raw := r.URL.Query().Get("profile_epoch")
	epoch, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, presentationInputError()
	}
	return epoch, nil
}
func decodePresentationBody(w http.ResponseWriter, r *http.Request, value interface{}) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(value) != nil {
		return presentationInputError()
	}
	if d.Decode(&struct{}{}) != io.EOF {
		return presentationInputError()
	}
	return nil
}
func (s *Server) handleProfileAppearance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	var body interface{}
	if r.Method == http.MethodPost {
		var input struct {
			TitleID          json.RawMessage `json:"title_id"`
			ExpectedRevision *int64          `json:"expected_revision"`
		}
		if err == nil {
			err = decodePresentationBody(w, r, &input)
		}
		var id *string
		if err == nil && (len(input.TitleID) == 0 || json.Unmarshal(input.TitleID, &id) != nil || (id != nil && !profileItemID.MatchString(*id)) || (input.ExpectedRevision != nil && *input.ExpectedRevision < 0)) {
			err = presentationInputError()
		}
		body = struct {
			TitleID          *string `json:"title_id"`
			ExpectedRevision *int64  `json:"expected_revision,omitempty"`
		}{id, input.ExpectedRevision}
	}
	if err != nil {
		writeProfileError(w, err)
		return
	}
	origin, lifecycle, hasIdentity := s.profileAuth.capturePresentationLifecycle(epoch)
	ctx, cancel := context.WithTimeout(r.Context(), profileRequestBudget)
	defer cancel()
	raw, err := s.profileAuth.presentationJSON(ctx, epoch, r.Method, "/v1/account/appearance", body)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	appearance, err := normalizeProfileAppearance(raw)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	if hasIdentity && s.profileAuth.presentationLifecycleMatches(origin, lifecycle) && s.profileAuth.styleCache != nil {
		s.profileAuth.styleCache.ReconcileAppearance(origin, lifecycle.userID, appearance)
		s.profileAuth.titlesChanged()
	}
	jsonOK(w, appearance)
}

// warmTitles reads the titles and the active title's frame of an account that has just signed in into the style
// cache, so the profile shows them, and the title menu opens, without waiting for IAM.
func (m *profileAuthManager) warmTitles() {
	if !m.warmTitlesOnSignIn || m.styleCache == nil {
		return
	}
	m.mu.Lock()
	epoch := m.sessionGen
	m.mu.Unlock()
	m.background.Add(1)
	go func() {
		defer m.background.Done()
		origin, lifecycle, ok := m.capturePresentationLifecycle(epoch)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*profileRequestBudget)
		defer cancel()
		raw, err := m.presentationJSON(ctx, epoch, http.MethodGet, "/v1/account/appearance", nil)
		if err != nil {
			return
		}
		appearance, err := normalizeProfileAppearance(raw)
		if err != nil || !m.presentationLifecycleMatches(origin, lifecycle) {
			return
		}
		m.styleCache.ReconcileAppearance(origin, lifecycle.userID, appearance)
		m.titlesChanged()
		active := appearance.ActiveTitle
		if active == nil || active.PackageHash == nil || *active.PackageHash == "" {
			return
		}
		if _, hit := m.styleCache.GetPackage(origin, lifecycle.userID, active.ID, *active.PackageHash); hit {
			return
		}
		q := url.Values{}
		q.Set("title_id", active.ID)
		raw, err = m.presentationJSON(ctx, epoch, http.MethodGet, "/v1/account/appearance/package?"+q.Encode(), nil)
		if err != nil {
			return
		}
		if pkg, err := normalizeAvatarPackage(raw, active.ID, *active.PackageHash); err == nil && m.presentationLifecycleMatches(origin, lifecycle) {
			_ = m.styleCache.PutPackage(origin, lifecycle.userID, pkg)
		}
	}()
}

func (s *Server) handleProfileAppearanceCached(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	origin, userID, ok := s.profileAuth.presentationIdentity(epoch)
	if !ok {
		writeProfileError(w, profileChangedError())
		return
	}
	if s.profileAuth.styleCache == nil {
		jsonOK(w, profileCachedAppearanceResponse{Success: true})
		return
	}
	jsonOK(w, s.profileAuth.styleCache.ReadCachedAppearance(origin, userID))
}

func (s *Server) handleProfileAppearancePackage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	titleID := r.URL.Query().Get("title_id")
	expectedHash := r.URL.Query().Get("hash")
	if err == nil && !profileItemID.MatchString(titleID) {
		err = presentationInputError()
	}
	if err == nil && expectedHash != "" && !avatarPackageHashRe.MatchString(expectedHash) {
		err = presentationInputError()
	}
	if err != nil {
		writeProfileError(w, err)
		return
	}
	origin, lifecycle, ok := s.profileAuth.capturePresentationLifecycle(epoch)
	if !ok {
		writeProfileError(w, profileChangedError())
		return
	}
	userID := lifecycle.userID
	if s.profileAuth.styleCache != nil {
		if cachedPkg, hit := s.profileAuth.styleCache.GetPackage(origin, userID, titleID, expectedHash); hit {
			jsonOK(w, cachedPkg)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), profileRequestBudget)
	defer cancel()
	q := url.Values{}
	q.Set("title_id", titleID)
	raw, err := s.profileAuth.presentationJSON(ctx, epoch, http.MethodGet, "/v1/account/appearance/package?"+q.Encode(), nil)
	if err != nil {
		if ie, ok := err.(*iamError); ok && ie.HTTPStatus == http.StatusNotFound && s.profileAuth.styleCache != nil {
			if s.profileAuth.presentationLifecycleMatches(origin, lifecycle) {
				s.profileAuth.styleCache.DeletePackage(origin, userID, titleID)
			}
		}
		writeProfileError(w, err)
		return
	}
	pkg, err := normalizeAvatarPackage(raw, titleID, expectedHash)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	pkg.Cached = false
	if s.profileAuth.presentationLifecycleMatches(origin, lifecycle) {
		if s.profileAuth.styleCache != nil {
			_ = s.profileAuth.styleCache.PutPackage(origin, userID, pkg)
		}
	} else {
		writeProfileError(w, profileChangedError())
		return
	}
	jsonOK(w, pkg)
}
func (s *Server) handleProfileNotifications(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	q := url.Values{}
	cursor := r.URL.Query().Get("cursor")
	limit := r.URL.Query().Get("limit")
	if values, present := r.URL.Query()["unread_only"]; present {
		if len(values) != 1 || (values[0] != "0" && values[0] != "1") {
			err = presentationInputError()
		} else {
			q.Set("unread_only", values[0])
		}
	}
	if r.URL.Query().Has("unread_only[]") {
		err = presentationInputError()
	}
	if len(cursor) > 512 {
		err = presentationInputError()
	}
	if limit != "" {
		n, e := strconv.Atoi(limit)
		if e != nil || n < 1 || n > 50 {
			err = presentationInputError()
		} else {
			q.Set("limit", strconv.Itoa(n))
		}
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if err != nil {
		writeProfileError(w, err)
		return
	}
	origin, lifecycle, hasIdentity := s.profileAuth.capturePresentationLifecycle(epoch)
	ctx, cancel := context.WithTimeout(r.Context(), profileRequestBudget)
	defer cancel()
	raw, err := s.profileAuth.presentationJSON(ctx, epoch, http.MethodGet, "/v1/account/notifications?"+q.Encode(), nil)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	out, err := normalizeProfileNotifications(raw)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	if hasIdentity && s.profileAuth.presentationLifecycleMatches(origin, lifecycle) && s.profileAuth.styleCache != nil {
		s.profileAuth.styleCache.ReconcilePendingReads(origin, lifecycle.userID, out)
	}
	jsonOK(w, out)
}
func (s *Server) handleProfileNotificationRead(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	var input struct {
		ID string `json:"id"`
	}
	if err == nil {
		err = decodePresentationBody(w, r, &input)
	}
	if err == nil && !profileItemID.MatchString(input.ID) {
		err = presentationInputError()
	}
	if err != nil {
		writeProfileError(w, err)
		return
	}
	origin, lifecycle, hasIdentity := s.profileAuth.capturePresentationLifecycle(epoch)
	userID := lifecycle.userID
	if hasIdentity && s.profileAuth.styleCache != nil {
		s.profileAuth.styleCache.AddPendingRead(origin, userID, input.ID, s.profileAuth.now().UTC().Format(time.RFC3339))
	}
	ctx, cancel := context.WithTimeout(r.Context(), profileRequestBudget)
	defer cancel()
	raw, err := s.profileAuth.presentationJSON(ctx, epoch, http.MethodPost, "/v1/account/notifications/read", input)
	if err != nil {
		if ie, ok := err.(*iamError); ok &&
			(ie.HTTPStatus == http.StatusNotFound || ie.HTTPStatus == http.StatusBadRequest || ie.HTTPStatus == http.StatusUnprocessableEntity) &&
			hasIdentity && s.profileAuth.styleCache != nil {
			if s.profileAuth.presentationLifecycleMatches(origin, lifecycle) {
				s.profileAuth.styleCache.RemovePendingRead(origin, userID, input.ID)
			}
		}
		writeProfileError(w, err)
		return
	}
	var result struct {
		Success bool `json:"success"`
	}
	if json.Unmarshal(raw, &result) != nil || !result.Success {
		writeProfileError(w, presentationInvalid())
		return
	}
	if hasIdentity && s.profileAuth.styleCache != nil {
		if s.profileAuth.presentationLifecycleMatches(origin, lifecycle) {
			s.profileAuth.styleCache.RemovePendingRead(origin, userID, input.ID)
		}
	}
	jsonOK(w, map[string]bool{"success": true})
}

func (s *Server) handleProfileInvites(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	epoch, err := presentationEpoch(r)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), profileRequestBudget)
	defer cancel()
	raw, err := s.profileAuth.presentationJSON(ctx, epoch, http.MethodGet, "/v1/account/invites", nil)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	out, err := normalizeProfileInvites(raw)
	if err != nil {
		writeProfileError(w, err)
		return
	}
	jsonOK(w, out)
}
