package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/smart"
)

func TestDriveSmartAndEventsEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive 03"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"healthy.json", "failing.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "smart", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		report, err := smart.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.AddSmartReport(ctx, drive.ID, report, raw); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, into any) int {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), into); err != nil {
				t.Fatalf("%s: %v %s", path, err, response.Body.String())
			}
		}
		return response.Code
	}
	var reports []catalog.SmartReport
	if code := get("/api/drives/"+drive.ID+"/smart?limit=1", &reports); code != http.StatusOK || len(reports) != 1 ||
		len(reports[0].Warnings) != 5 || reports[0].Passed == nil || *reports[0].Passed {
		t.Fatalf("smart: %d %#v", code, reports)
	}
	var events []catalog.DriveEvent
	if code := get("/api/drives/"+drive.ID+"/events", &events); code != http.StatusOK || len(events) != 2 || events[1].Summary != "SMART: no warnings" {
		t.Fatalf("events: %d %#v", code, events)
	}
	for _, path := range []string{"/api/drives/drv_missing/smart", "/api/drives/drv_missing/events"} {
		if code := get(path, nil); code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, code)
		}
	}
}
