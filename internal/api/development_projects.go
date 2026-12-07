// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"github.com/quardexus/multidex/internal/stackmanager"
	"net/http"
)

func (s *Server) registerDevelopmentProjectRoutes(mux *http.ServeMux) {
	base := "/api/v1/development/projects"
	mux.HandleFunc("POST "+base+"/plan", s.handleDevelopmentProjectPlan)
	mux.HandleFunc("GET "+base+"/plans/{id}", s.handleDevelopmentProjectPlanStatus)
	mux.HandleFunc("PUT "+base+"/plans/{id}", s.handleDevelopmentProjectConfigure)
}
func (s *Server) handleDevelopmentProjectPlan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RequestID string `json:"request_id"`
		stackmanager.PlanRequest
	}
	if err := decodeStackBody(w, r, &body); err != nil {
		stackError(w, err)
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	view, err := m.Plan(r.Context(), shellStackOwner, body.RequestID, body.PlanRequest)
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, view)
}
func (s *Server) handleDevelopmentProjectPlanStatus(w http.ResponseWriter, r *http.Request) {
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	view, err := m.AdminPlanStatus(r.PathValue("id"))
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, view)
}
func (s *Server) handleDevelopmentProjectConfigure(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpectedRevision uint64                       `json:"expected_revision"`
		Answers          map[string]string            `json:"answers"`
		SourceChoice     *stackmanager.SourceDecision `json:"source_choice,omitempty"`
	}
	if err := decodeStackBody(w, r, &body); err != nil {
		stackError(w, err)
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	view, err := m.AdminConfigure(r.Context(), stackmanager.ConfigureRequest{PlanRef: r.PathValue("id"), ExpectedRevision: body.ExpectedRevision, Answers: body.Answers, SourceChoice: body.SourceChoice})
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, view)
}
