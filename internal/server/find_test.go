package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/label"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestDriveFindRoutes(t *testing.T) {
	t.Parallel()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(context.Background(), catalog.NewDrive{Name: "Shelf"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
		return response
	}
	if r := get("/api/drives/" + drive.ID + "/find.svg"); r.Code != http.StatusOK || !strings.HasPrefix(r.Header().Get("Content-Type"), "image/svg+xml") || !strings.Contains(r.Body.String(), "<svg") {
		t.Fatalf("find.svg: %d %v", r.Code, r.Header())
	}
	if r := get("/api/drives/" + drive.ID + "/find"); r.Code != http.StatusFound || r.Header().Get("Location") != label.FindURL(drive.ID) {
		t.Fatalf("find: %d location=%q", r.Code, r.Header().Get("Location"))
	}
	for _, path := range []string{"/api/drives/nope/find", "/api/drives/nope/find.svg"} {
		if r := get(path); r.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, r.Code)
		}
	}
}
