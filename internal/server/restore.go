package server

import (
	"errors"
	"net/http"
	"strconv"
)

// restores lists a drive's restore runs, newest first (read-only: restores
// are started from the CLI).
func (s *Server) restores(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.ListRestoreRuns(r.Context(), r.PathValue("id"), queryInt(r, "limit", 20))
	respond(w, value, err)
}

// restoreItems lists a run's items: problems, unverified copies, and for
// corrupt or missing sources the other copies of their content.
func (s *Server) restoreItems(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("restore id must be an integer"))
		return
	}
	run, err := s.catalog.GetRestoreRun(r.Context(), id)
	if err != nil {
		respond(w, nil, err)
		return
	}
	items, total, err := s.catalog.RestoreItems(r.Context(), id, queryInt(r, "limit", 200))
	respond(w, map[string]any{"run": run, "total": total, "items": items}, err)
}
