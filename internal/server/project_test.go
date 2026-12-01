package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestProjectEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/alpha", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "work/a.txt", ParentPath: "work", Name: "a.txt", Kind: "file", Size: 3, Hash: "sha256:aa"}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "Thesis"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddProjectRoot(ctx, project.ID, drive.ID, "work", "master"); err != nil {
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

	response := get("/api/projects")
	var list []catalog.Project
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil || response.Code != http.StatusOK ||
		len(list) != 1 || len(list[0].Roots) != 1 || list[0].Roots[0].Drive.Name != "Alpha" {
		t.Fatalf("list: %d %s %v", response.Code, response.Body.String(), err)
	}
	response = get("/api/projects/" + project.ID + "?limit=5")
	var report catalog.ProjectReport
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil || response.Code != http.StatusOK ||
		report.Total.Files != 1 || report.Copies.UnderMin.Contents != 1 || len(report.Copies.Under) != 1 {
		t.Fatalf("report: %d %s %v", response.Code, response.Body.String(), err)
	}
	if response := get("/api/projects/prj_missing"); response.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d", response.Code)
	}
	response = httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "http://localhost/api/projects/"+project.ID, nil))
	if _, err := db.ResolveProject(ctx, project.ID); err != nil {
		t.Fatalf("the projects API must be read-only: DELETE answered %d and %v", response.Code, err)
	}
}
