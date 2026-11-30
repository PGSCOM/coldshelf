package server_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestOriginHeaderBoundary(t *testing.T) {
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
	handler := srv.Handler()

	tests := []struct {
		name     string
		origin   string
		rejected bool
	}{
		{"malformed", "http://[::1", true},
		{"loopback IP", "http://127.0.0.1:4877", false},
		{"localhost", "http://localhost:4877", false},
		{"foreign", "https://evil.example", true},
		{"absent", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://localhost/api/health", nil)
			if tt.origin != "" {
				request.Header.Set("Origin", tt.origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request) // a panic here fails the test
			body := response.Body.String()
			if tt.rejected {
				if response.Code != http.StatusForbidden || !strings.Contains(body, "cross-origin requests are not allowed") {
					t.Fatalf("origin %q: want 403 cross-origin error, got %d %s", tt.origin, response.Code, body)
				}
				return
			}
			if response.Code != http.StatusOK {
				t.Fatalf("origin %q: want 200, got %d %s", tt.origin, response.Code, body)
			}
		})
	}
}
