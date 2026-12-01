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

func TestDueRedundancyAndPolicyEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Lonely"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "a.bin", Name: "a.bin", Kind: "file", Size: 9, Hash: "sha256:aa"}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	offsite := "offsite"
	if _, err := db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Site: &offsite}); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, target any) int {
		t.Helper()
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
		return response.Code
	}

	var due server.DueReport
	if code := get("/api/due?within=30", &due); code != http.StatusOK || due.WithinDays != 30 || len(due.Due) != 1 ||
		due.Due[0].Reasons[0] != catalog.DueNeverVerified {
		t.Fatalf("due: %d %+v", code, due)
	}
	var report catalog.RedundancyReport
	if code := get("/api/redundancy?min_copies=2&limit=5", &report); code != http.StatusOK || report.SingleCopy.Contents != 1 ||
		len(report.Under) != 1 || report.Under[0].Locations[0].Path != "a.bin" || report.OffsiteDrives != 1 {
		t.Fatalf("redundancy: %d %+v", code, report)
	}
	var schedule catalog.DriveDue
	if code := get("/api/drives/"+drive.ID+"/policy", &schedule); code != http.StatusOK || schedule.Policy.Site != "offsite" ||
		schedule.CadenceDays != catalog.DefaultVerifyEveryDays {
		t.Fatalf("policy: %d %+v", code, schedule)
	}
	// The summary (limit 0) is cached until the catalog changes.
	var summary catalog.RedundancyReport
	if code := get("/api/redundancy?limit=0", &summary); code != http.StatusOK || len(summary.Under) != 0 || summary.OffsiteDrives != 1 {
		t.Fatalf("summary: %d %+v", code, summary)
	}
	onsite := "onsite"
	if _, err := db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Site: &onsite}); err != nil {
		t.Fatal(err)
	}
	if code := get("/api/redundancy?limit=0", &summary); code != http.StatusOK || summary.OffsiteDrives != 0 {
		t.Fatalf("stale summary after a policy change: %d %+v", code, summary)
	}
	for path, want := range map[string]int{
		"/api/redundancy?limit=1001":      http.StatusBadRequest,
		"/api/drives/drv_missing/policy":  http.StatusNotFound,
		"/api/due?within=-1":              http.StatusBadRequest,
		"/api/redundancy?min_copies=0":    http.StatusBadRequest,
		"/api/redundancy?limit=many":      http.StatusBadRequest,
		"/api/redundancy?limit=100000000": http.StatusBadRequest,
	} {
		var ignored any
		if code := get(path, &ignored); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}
