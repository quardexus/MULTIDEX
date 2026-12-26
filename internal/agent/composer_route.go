// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
)

// ComposerRoute is a next-message UI preference shared by web and native views.
// It is not an instance default and never changes an admitted turn or queue item.
type ComposerRoute struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Effort    string    `json:"effort"`
	Revision  uint64    `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ComposerRouteUpdate struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	Effort           string  `json:"effort"`
	ExpectedRevision *uint64 `json:"expected_revision"`
}

const composerRouteSchema = "mdx-agent-composer-route/1"

type composerRouteRecord struct {
	Schema string `json:"schema"`
	ComposerRoute
}

func cloneComposerRoute(route *ComposerRoute) *ComposerRoute {
	if route == nil {
		return nil
	}
	cloned := *route
	return &cloned
}
func validComposerRoute(route ComposerRoute) bool {
	for _, value := range []string{route.Provider, route.Model, route.Effort} {
		if !utf8.ValidString(value) || value != strings.TrimSpace(value) || len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
			return false
		}
	}
	if len(route.Effort) > 32 {
		return false
	}
	if route.Provider == "" {
		return route.Model == "" && route.Effort == ""
	}
	_, err := subagents.ResolveMode("", route.Provider)
	return err == nil
}

// ValidComposerRoute checks preference syntax only. It neither selects a
// provider nor authorizes inference; unavailable saved choices remain choices.
func ValidComposerRoute(route ComposerRoute) bool { return validComposerRoute(route) }

func (s *Service) loadComposerRouteLocked(conv *conversation) {
	if conv.composerRouteLoaded {
		return
	}
	conv.composerRouteLoaded = true
	if conv.legacy != nil || conv.meta.Internal != nil {
		return
	}
	var record composerRouteRecord
	err := readJSON(filepath.Join(s.store.root, conv.meta.ID, "composer-route.json"), &record)
	if os.IsNotExist(err) {
		return
	}
	if err == nil && (record.Schema != composerRouteSchema || record.Revision == 0 || record.Revision > 9007199254740991 || record.UpdatedAt.IsZero() || !validComposerRoute(record.ComposerRoute)) {
		err = fmt.Errorf("invalid saved composer route")
	}
	if isUnread(err) {
		conv.composerRouteLoaded, conv.composerRouteError = false, err.Error() // read again the next time
		return
	}
	conv.composerRouteError = ""
	if err != nil {
		log.Printf("The saved model choice of session %q is damaged and left out: %v", conv.meta.ID, err)
		return
	}
	conv.composerRoute = cloneComposerRoute(&record.ComposerRoute)
}

func (s *Service) GetComposerRoute(id string) (ComposerRoute, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return ComposerRoute{}, err
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	s.loadComposerRouteLocked(conv)
	if conv.composerRouteError != "" {
		return ComposerRoute{}, &Error{Code: "storage", Detail: conv.composerRouteError}
	}
	if conv.composerRoute == nil {
		return ComposerRoute{}, nil
	}
	return *conv.composerRoute, nil
}

func (s *Service) SetComposerRoute(ctx context.Context, id string, update ComposerRouteUpdate) (ComposerRoute, error) {
	next := ComposerRoute{Provider: update.Provider, Model: update.Model, Effort: update.Effort}
	if update.ExpectedRevision == nil || !validComposerRoute(next) {
		return ComposerRoute{}, &Error{Code: "invalid", Detail: "composer route requires provider/model/effort and expected_revision"}
	}
	if err := ctx.Err(); err != nil {
		return ComposerRoute{}, err
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return ComposerRoute{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	conv, err := s.lookup(id)
	if err != nil {
		return ComposerRoute{}, err
	}
	s.loadPrepared(conv)
	conv.mu.Lock()
	if conv.meta.Native != nil && next.Provider != conv.meta.Native.Provider {
		conv.mu.Unlock()
		return ComposerRoute{}, &Error{Code: "conflict", Detail: "an imported conversation retains its native provider"}
	}
	if conv.legacy != nil || conv.meta.Internal != nil {
		conv.mu.Unlock()
		return ComposerRoute{}, &Error{Code: "read_only", Detail: "composer preferences require a regular writable conversation"}
	}
	if conv.storageError != "" {
		detail := conv.storageError
		conv.mu.Unlock()
		return ComposerRoute{}, &Error{Code: "storage", Detail: detail}
	}
	s.loadComposerRouteLocked(conv)
	if !conv.composerRouteLoaded {
		detail := conv.composerRouteError
		conv.mu.Unlock()
		return ComposerRoute{}, &Error{Code: "storage", Detail: detail}
	}
	current := ComposerRoute{}
	if conv.composerRoute != nil {
		current = *conv.composerRoute
	}
	// A lost successful reply may be replayed without another revision/write.
	if current.Revision > 0 && current.Provider == next.Provider && current.Model == next.Model && current.Effort == next.Effort {
		conv.mu.Unlock()
		return current, nil
	}
	if *update.ExpectedRevision != current.Revision {
		conv.mu.Unlock()
		return current, &Error{Code: "conflict", Detail: "composer route changed in another view; select the route again"}
	}
	if current.Revision >= 9007199254740991 {
		conv.mu.Unlock()
		return current, &Error{Code: "storage", Detail: "composer route revision limit reached"}
	}
	if err := ctx.Err(); err != nil {
		conv.mu.Unlock()
		return current, err
	}
	next.Revision = current.Revision + 1
	next.UpdatedAt = time.Now().UTC()
	if err := s.store.commit(filepath.Join(s.store.root, id, "composer-route.json"), composerRouteRecord{composerRouteSchema, next}); err != nil {
		conv.mu.Unlock()
		return current, &Error{Code: "storage", Detail: err.Error()}
	}
	conv.composerRoute, conv.composerRouteError = cloneComposerRoute(&next), ""
	revision := conv.revision
	conv.mu.Unlock()
	if s.deps.Publish != nil {
		s.deps.Publish(Event{SessionID: id, Revision: revision})
	}
	return next, nil
}
