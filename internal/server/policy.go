package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// boundedQueryInt reads an optional integer query parameter within [min, max].
func boundedQueryInt(r *http.Request, name string, fallback, min, max int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, errors.New(name + " must be an integer from " + strconv.Itoa(min) + " to " + strconv.Itoa(max))
	}
	return value, nil
}

// DueReport lists the drives due for verification.
type DueReport struct {
	GeneratedAt time.Time          `json:"generated_at"`
	WithinDays  int                `json:"within_days"`
	Due         []catalog.DriveDue `json:"due"`
}

func (s *Server) due(w http.ResponseWriter, r *http.Request) {
	within, err := boundedQueryInt(r, "within", 0, 0, catalog.MaxVerifyEveryDays)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	now := time.Now()
	due, err := s.catalog.DueDrives(r.Context(), now, within)
	respond(w, DueReport{GeneratedAt: now.UTC(), WithinDays: within, Due: due}, err)
}

func (s *Server) redundancy(w http.ResponseWriter, r *http.Request) {
	minCopies, err := boundedQueryInt(r, "min_copies", 2, 1, 100)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	limit, err := boundedQueryInt(r, "limit", catalog.DefaultRedundancyLimit, 1, catalog.MaxRedundancyLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	report, err := s.catalog.Redundancy(r.Context(), minCopies, limit)
	respond(w, report, err)
}

// drivePolicy returns a drive's policy and verification schedule. Policies
// are changed with the CLI only.
func (s *Server) drivePolicy(w http.ResponseWriter, r *http.Request) {
	schedule, err := s.catalog.DriveSchedule(r.Context(), r.PathValue("id"), time.Now())
	respond(w, schedule, err)
}
