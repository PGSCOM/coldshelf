package server

import (
	"net/http"
	"strconv"
)

func (s *Server) projects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.catalog.ListProjects(r.Context())
	respond(w, projects, err)
}

// project returns a project's report: sizes per root, copies, integrity.
// ?limit= bounds the under-copied and problem lists.
func (s *Server) project(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	report, err := s.catalog.ProjectReport(r.Context(), r.PathValue("id"), limit)
	respond(w, report, err)
}
