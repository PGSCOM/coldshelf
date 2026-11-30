package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

func TestVerificationEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	root := t.TempDir()
	for _, name := range []string{"keep.txt", "gone.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "API verify"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, root, "full")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, root, scanner.Options{HashMode: scanner.HashFull}, writer.Add, nil, writer.AddError); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	run, err := verify.Run(ctx, db, drive.ID, verify.Options{Mount: root})
	if err != nil || run.FilesMissing != 1 {
		t.Fatalf("verify: %#v, %v", run, err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, target any) int {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
		if target != nil && response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
				t.Fatal(err)
			}
		}
		return response.Code
	}

	var runs []catalog.VerifyRun
	if code := get("/api/drives/"+drive.ID+"/verifications", &runs); code != http.StatusOK || len(runs) != 1 || runs[0].ID != run.ID || runs[0].FilesMissing != 1 {
		t.Fatalf("runs: %d %#v", code, runs)
	}
	var body struct {
		Run     catalog.VerifyRun      `json:"run"`
		Total   int64                  `json:"total"`
		Results []catalog.VerifyResult `json:"results"`
	}
	if code := get(fmt.Sprintf("/api/verifications/%d/results?limit=5", run.ID), &body); code != http.StatusOK ||
		body.Run.ID != run.ID || body.Total != 1 || body.Results[0].Path != "gone.txt" || body.Results[0].Outcome != "missing" {
		t.Fatalf("results: %d %#v", code, body)
	}
	if code := get("/api/verifications/999/results", nil); code != http.StatusNotFound {
		t.Fatalf("missing run: %d", code)
	}
	if code := get("/api/verifications/x/results", nil); code != http.StatusBadRequest {
		t.Fatalf("invalid run id: %d", code)
	}
}
