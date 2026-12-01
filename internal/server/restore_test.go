package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestRestoreEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "API restore"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/a", "full")
	if err != nil {
		t.Fatal(err)
	}
	const hash = "sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
	if err := writer.Add(catalog.Entry{Path: "gone.txt", Name: "gone.txt", Kind: "file", Size: 3, Hash: hash}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	run, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: snapshot.ID, MountPath: "/mnt/a", DestPath: "/srv/out"})
	if err != nil {
		t.Fatal(err)
	}
	next := run
	next.Status, next.FilesMissing, next.UpdatedAt = "complete", 1, time.Now().UTC().Truncate(time.Second)
	next.CompletedAt = next.UpdatedAt
	if err := db.SaveRestoreProgress(ctx, run.UpdatedAt, next, []catalog.RestoreItem{{Path: "gone.txt", Outcome: "missing", ExpectedHash: hash, Size: 3}}); err != nil {
		t.Fatal(err)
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
	var runs []catalog.RestoreRun
	if code := get("/api/drives/"+drive.ID+"/restores", &runs); code != http.StatusOK || len(runs) != 1 || runs[0].FilesMissing != 1 || runs[0].DestPath != "/srv/out" {
		t.Fatalf("restores: %d %#v", code, runs)
	}
	var items struct {
		Run   catalog.RestoreRun    `json:"run"`
		Total int64                 `json:"total"`
		Items []catalog.RestoreItem `json:"items"`
	}
	if code := get(fmt.Sprintf("/api/restores/%d/items", run.ID), &items); code != http.StatusOK || items.Total != 1 || items.Items[0].Outcome != "missing" || items.Run.ID != run.ID {
		t.Fatalf("items: %d %#v", code, items)
	}
	if code := get("/api/restores/999/items", nil); code != http.StatusNotFound {
		t.Fatalf("unknown run: %d", code)
	}
	if code := get("/api/restores/x/items", nil); code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", code)
	}
}
