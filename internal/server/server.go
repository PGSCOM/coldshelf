package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/label"
	"github.com/CAOShurong/coldshelf/web"
)

type Server struct {
	catalog   *catalog.Catalog
	jobs      *jobManager
	summaries redundancyCache
	version   string
	mux       *http.ServeMux
	handler   http.Handler
	lan       *lanGate    // nil: loopback-only (the default)
	tlsConfig *tls.Config // set with lan
}

func New(c *catalog.Catalog, version string) (*Server, error) {
	static, err := fs.Sub(web.Static, "static")
	if err != nil {
		return nil, fmt.Errorf("open embedded UI: %w", err)
	}
	s := &Server{catalog: c, jobs: newJobManager(c), version: version}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("GET /api/drives", s.drives)
	mux.HandleFunc("GET /api/capacity", s.capacity)
	mux.HandleFunc("PATCH /api/drives/{id}", s.updateDrive)
	mux.HandleFunc("GET /api/drives/{id}/entries", s.entries)
	mux.HandleFunc("GET /api/drives/{id}/snapshots", s.snapshots)
	mux.HandleFunc("GET /api/snapshots/{id}/errors", s.snapshotErrors)
	mux.HandleFunc("GET /api/drives/{id}/verifications", s.verifications)
	mux.HandleFunc("GET /api/drives/{id}/identity", s.driveIdentity)
	mux.HandleFunc("GET /api/drives/{id}/smart", s.driveSmart)
	mux.HandleFunc("GET /api/drives/{id}/events", s.driveEvents)
	mux.HandleFunc("GET /api/verifications/{id}/results", s.verificationResults)
	mux.HandleFunc("POST /api/drives/{id}/verifications", s.startVerification)
	mux.HandleFunc("GET /api/drives/{id}/policy", s.drivePolicy)
	mux.HandleFunc("GET /api/due", s.due)
	mux.HandleFunc("GET /api/redundancy", s.redundancy)
	mux.HandleFunc("GET /api/drives/{id}/restores", s.restores)
	mux.HandleFunc("GET /api/restores/{id}/items", s.restoreItems)
	mux.HandleFunc("GET /api/drives/{id}/diff", s.diff)
	mux.HandleFunc("GET /api/drives/{id}/label.svg", s.driveLabel)
	mux.HandleFunc("GET /api/drives/{id}/find.svg", s.driveFindQR)
	mux.HandleFunc("GET /api/drives/{id}/find", s.driveFind)
	mux.HandleFunc("GET /api/projects", s.projects)
	mux.HandleFunc("GET /api/projects/{id}", s.project)
	mux.HandleFunc("GET /api/search", s.search)
	mux.HandleFunc("GET /api/extensions", s.extensions)
	mux.HandleFunc("GET /api/space-over-time", s.spaceOverTime)
	mux.HandleFunc("GET /api/duplicates", s.duplicates)
	mux.HandleFunc("POST /api/scans", s.startScan)
	mux.HandleFunc("GET /api/jobs", s.listJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.job)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("GET /api/export", s.export)
	mux.Handle("/", spaHandler(static))
	s.mux = mux
	s.handler = securityMiddleware(mux, nil)
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) ListenAndServe(ctx context.Context, address string) error {
	if s.lan == nil {
		if err := ValidateLoopbackAddress(address); err != nil {
			return err
		}
	}
	httpServer := &http.Server{
		Addr:              address,
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		TLSConfig:         s.tlsConfig,
	}
	errCh := make(chan error, 1)
	go func() {
		if s.lan != nil {
			errCh <- httpServer.ListenAndServeTLS("", "")
			return
		}
		errCh <- httpServer.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := httpServer.Shutdown(shutdownCtx)
		// Running scans end failed and verifications interrupted (resumable)
		// instead of being left "running" by the exiting process.
		s.jobs.Shutdown(10 * time.Second)
		return err
	}
}

// ValidateLoopbackAddress refuses any listen address that is not loopback.
func ValidateLoopbackAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("ColdShelf only binds to loopback addresses without --lan; got %q (see docs/LAN.md)", host)
	}
	return nil
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	value := map[string]any{"status": "ok", "version": s.version, "catalog": s.catalog.Path()}
	if info, ok := r.Context().Value(accessKey{}).(access); ok {
		value["lan"] = info // only in LAN mode
	}
	writeJSON(w, http.StatusOK, value)
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.Stats(r.Context())
	respond(w, value, err)
}

func (s *Server) drives(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.ListDrives(r.Context())
	respond(w, value, err)
}

func (s *Server) updateDrive(w http.ResponseWriter, r *http.Request) {
	var patch catalog.DrivePatch
	if err := readJSON(r, &patch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	value, err := s.catalog.UpdateDrive(r.Context(), r.PathValue("id"), patch)
	respond(w, value, err)
}

func (s *Server) entries(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	snapshotID := int64(0)
	if raw := r.URL.Query().Get("snapshot"); raw != "" {
		snapshotID, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, errors.New("snapshot must be an integer"))
			return
		}
	} else if drive.LatestSnapshotID != nil {
		snapshotID = *drive.LatestSnapshotID
	}
	if snapshotID == 0 {
		writeJSON(w, http.StatusOK, []catalog.Entry{})
		return
	}
	limit := queryInt(r, "limit", 250)
	offset := queryInt(r, "offset", 0)
	value, err := s.catalog.ListEntries(r.Context(), snapshotID, r.URL.Query().Get("path"), limit, offset)
	respond(w, value, err)
}

func (s *Server) snapshots(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.ListSnapshots(r.Context(), r.PathValue("id"))
	respond(w, value, err)
}

func (s *Server) snapshotErrors(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("snapshot id must be an integer"))
		return
	}
	value, err := s.catalog.SnapshotErrors(r.Context(), id, queryInt(r, "limit", 200))
	respond(w, value, err)
}

func (s *Server) verifications(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.ListVerifyRuns(r.Context(), r.PathValue("id"), queryInt(r, "limit", 20))
	respond(w, value, err)
}

func (s *Server) verificationResults(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("verification id must be an integer"))
		return
	}
	run, err := s.catalog.GetVerifyRun(r.Context(), id)
	if err != nil {
		respond(w, nil, err)
		return
	}
	results, total, err := s.catalog.VerifyResults(r.Context(), id, queryInt(r, "limit", 200))
	respond(w, map[string]any{"run": run, "total": total, "results": results}, err)
}

func (s *Server) diff(w http.ResponseWriter, r *http.Request) {
	from, fromErr := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	to, toErr := strconv.ParseInt(r.URL.Query().Get("to"), 10, 64)
	if fromErr != nil || toErr != nil {
		writeError(w, http.StatusBadRequest, errors.New("from and to snapshot IDs are required"))
		return
	}
	value, err := s.catalog.Diff(r.Context(), r.PathValue("id"), from, to, queryInt(r, "limit", 1000))
	respond(w, value, err)
}

func (s *Server) driveLabel(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	value, err := label.SVG(drive, spanish(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="coldshelf-%s.svg"`, drive.ID))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(value)
}

// driveFindQR is a QR of the shelf-finder link, for a phone to scan off the screen.
func (s *Server) driveFindQR(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	value, err := label.FindSVG(drive.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	_, _ = w.Write(value)
}

// driveFind redirects to the shelf finder, so its URL lives only in label.FindURL.
func (s *Server) driveFind(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	http.Redirect(w, r, label.FindURL(drive.ID), http.StatusFound)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.Search(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("drive"), queryInt(r, "limit", 100))
	respond(w, value, err)
}

// capacity lists each drive's volume size as last read on its mount.
func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.DriveCapacities(r.Context())
	respond(w, value, err)
}

func (s *Server) extensions(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.ExtensionStats(r.Context(), r.URL.Query().Get("drive"), queryInt(r, "limit", 12))
	respond(w, value, err)
}

// spaceOverTime groups the latest files by modification date; period is one
// of catalog.SpacePeriods (default 30d).
func (s *Server) spaceOverTime(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "30d"
	}
	if !slices.Contains(catalog.SpacePeriods, period) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("unknown period %q: use one of %v", period, catalog.SpacePeriods))
		return
	}
	value, err := s.catalog.SpaceOverTime(r.Context(), period, time.Now())
	respond(w, value, err)
}

func (s *Server) duplicates(w http.ResponseWriter, r *http.Request) {
	value, err := s.catalog.Duplicates(r.Context(), r.URL.Query().Get("drive"), queryInt(r, "limit", 50))
	respond(w, value, err)
}

func (s *Server) startScan(w http.ResponseWriter, r *http.Request) {
	var input ScanRequest
	if err := readJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	job, err := s.jobs.Start(input)
	if errors.Is(err, catalog.ErrScanBusy) || errors.Is(err, catalog.ErrCatalogBusy) {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) job(w http.ResponseWriter, r *http.Request) {
	job, err := s.jobs.Get(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(r.URL.Query().Get("format"))
	export := s.catalog.ExportJSON
	if format == "csv" {
		export = s.catalog.ExportCSV
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="coldshelf-export.csv"`)
	} else {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="coldshelf-export.json"`)
	}
	// The export streams, so an error can come after the 200 status and part
	// of the body were sent. Then log it and abort the connection: the client
	// sees a failed download, never a complete-looking truncated file.
	counter := &countingWriter{w: w}
	if err := export(r.Context(), counter); err != nil {
		if counter.n == 0 {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		log.Printf("export aborted after %d bytes: %v", counter.n, err)
		panic(http.ErrAbortHandler)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, target any) error {
	if contentType := r.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		return errors.New("Content-Type must be application/json")
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func queryInt(r *http.Request, name string, fallback int) int {
	value, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return fallback
	}
	return value
}

func spaHandler(static fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(r.URL.Path)), "/")
		if clean == "." || clean == "" {
			clean = "index.html"
		}
		data, err := fs.ReadFile(static, clean)
		if err != nil {
			clean = "index.html"
			data, err = fs.ReadFile(static, clean)
		}
		if err != nil {
			http.Error(w, "embedded UI is unavailable", http.StatusInternalServerError)
			return
		}
		if contentType := mime.TypeByExtension(filepath.Ext(clean)); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		// Revalidate every load (a 304 when unchanged): after an upgrade the
		// browser must never run a cached app.js against the new index.html.
		sum := sha256.Sum256(data)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:12])+`"`)
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, clean, time.Time{}, bytes.NewReader(data))
	})
}

// securityMiddleware rejects DNS-rebinding and cross-origin requests: Host and
// Origin must name loopback or, in LAN mode, one of the allowed hosts.
func securityMiddleware(next http.Handler, allowed map[string]bool) http.Handler {
	hostOK := func(host string) bool { return isLoopbackHost(host) || allowed[normalizeHost(host)] }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostOK(requestHost(r)) {
			writeError(w, http.StatusForbidden, errors.New("invalid Host header"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			parsed, err := url.Parse(origin)
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			// LAN mode: scheme, host and port must all match the request, since
			// another port of an allowed host is same-site and sends the cookie.
			// Loopback mode keeps the host-only check.
			sameOrigin := err == nil && (allowed == nil || parsed.Scheme == scheme && strings.EqualFold(parsed.Host, r.Host))
			if !sameOrigin || !hostOK(parsed.Hostname()) {
				writeError(w, http.StatusForbidden, errors.New("cross-origin requests are not allowed"))
				return
			}
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func DefaultCatalogPath() (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(config, "ColdShelf", "coldshelf.db"), nil
}
