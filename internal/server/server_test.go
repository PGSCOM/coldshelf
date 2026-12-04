package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestAPIAndSecurityBoundary(t *testing.T) {
	t.Parallel()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "http://localhost/api/health", nil)
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("health response: %d %#v", response.Code, response.Header())
	}
	request = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Location") != "" || !bytes.Contains(response.Body.Bytes(), []byte("Which file are you looking for?")) {
		t.Fatalf("embedded UI response: %d location=%q", response.Code, response.Header().Get("Location"))
	}

	// UI assets are revalidated on every load, so an upgraded binary never
	// pairs a new index.html with a cached app.js.
	request = httptest.NewRequest(http.MethodGet, "http://localhost/app.js", nil)
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	etag := response.Header().Get("ETag")
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-cache" || etag == "" {
		t.Fatalf("app.js response: %d %#v", response.Code, response.Header())
	}
	request = httptest.NewRequest(http.MethodGet, "http://localhost/app.js", nil)
	request.Header.Set("If-None-Match", etag)
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusNotModified || response.Body.Len() != 0 {
		t.Fatalf("revalidated app.js: %d, %d bytes", response.Code, response.Body.Len())
	}

	request = httptest.NewRequest(http.MethodGet, "http://attacker.test/api/health", nil)
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("expected hostile Host rejection, got %d", response.Code)
	}

	payload, _ := json.Marshal(server.ScanRequest{Name: "Ambiguous Drive", Path: filepath.Join("relative", "path")})
	request = httptest.NewRequest(http.MethodPost, "http://localhost/api/scans", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "must be absolute") {
		t.Fatalf("expected relative scan path rejection, got %d %s", response.Code, response.Body.String())
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "needle.txt"), []byte("found"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload, _ = json.Marshal(server.ScanRequest{Name: "Test Drive", Path: root, HashMode: "full"})
	request = httptest.NewRequest(http.MethodPost, "http://localhost/api/scans", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("start scan: %d %s", response.Code, response.Body.String())
	}
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		request = httptest.NewRequest(http.MethodGet, "http://localhost/api/jobs/"+job.ID, nil)
		response = httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, request)
		var status struct{ Status, Error string }
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.Status == "complete" {
			break
		}
		if status.Status == "failed" {
			t.Fatal(status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("scan job timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
	hits, err := db.Search(context.Background(), "needle", "", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search after API scan: %#v, %v", hits, err)
	}
}
