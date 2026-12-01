package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

// startVerification starts verifying a mounted drive in the background. The
// same checks as `coldshelf verify` run first, and a refusal (wrong mount,
// nothing to resume, no full hashes, another drive's physical identity: then
// "identity_refused" is true and force_identity overrides it) is a 400; a
// drive already being
// verified by any process, a running scan or a catalog locked by another
// writer is a 409, and a server shutting down a 503.
func (s *Server) startVerification(w http.ResponseWriter, r *http.Request) {
	var input VerifyRequest
	if err := readJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	job, err := s.jobs.StartVerify(r.PathValue("id"), input)
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, job)
	case errors.Is(err, catalog.ErrVerifyBusy), errors.Is(err, catalog.ErrCatalogBusy), errors.Is(err, errJobsBusy):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, errShuttingDown):
		writeError(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, catalog.ErrIdentityRefused):
		// Flagged so the UI can offer force_identity, and only then.
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "identity_refused": true})
	case !errors.Is(err, verify.ErrRefused) && strings.Contains(err.Error(), "not found"):
		writeError(w, http.StatusNotFound, err)
	default: // a refusal or invalid input, like startScan
		writeError(w, http.StatusBadRequest, err)
	}
}

func (s *Server) listJobs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.jobs.List())
}

// cancelJob asks a scan or verification to stop: a scan ends failed and
// never replaces the drive's latest snapshot; a verification ends
// interrupted and can be resumed.
func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.jobs.Cancel(r.PathValue("id"))
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, job)
	case errors.Is(err, errJobDone):
		writeError(w, http.StatusConflict, err)
	default:
		writeError(w, http.StatusNotFound, err)
	}
}
