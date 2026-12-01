package server

import (
	"net/http"
	"strconv"
)

// driveSmart lists a drive's stored SMART reports, newest first. Reading a
// device needs smartctl and usually root, so it stays in the CLI.
func (s *Server) driveSmart(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		respond(w, nil, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	value, err := s.catalog.SmartReports(r.Context(), drive.ID, limit)
	respond(w, value, err)
}

// driveEvents lists a drive's most recent events, newest first.
func (s *Server) driveEvents(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		respond(w, nil, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	value, err := s.catalog.DriveEvents(r.Context(), drive.ID, limit)
	respond(w, value, err)
}
