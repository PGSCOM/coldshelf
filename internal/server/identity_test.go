package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestDriveIdentityEndpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	original, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Original"})
	if err != nil {
		t.Fatal(err)
	}
	clone, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Clone"})
	if err != nil {
		t.Fatal(err)
	}
	shared := device.Identity{Kind: device.FSUUID, Value: "uuid-1"}
	if err := db.RecordIdentities(ctx, original.ID, []device.Identity{{Kind: device.WWN, Value: "0x1"}, shared}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordIdentities(ctx, clone.ID, []device.Identity{shared}); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	get := func(id string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/api/drives/"+id+"/identity", nil))
		return response
	}
	response := get(original.ID)
	var report server.DriveIdentityReport
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil || response.Code != http.StatusOK {
		t.Fatalf("identity: %d %s %v", response.Code, response.Body.String(), err)
	}
	if report.DriveID != original.ID || len(report.Stored) != 2 || report.Conflicts != 1 || !report.Stored[1].Conflict ||
		report.Stored[0].Kind != device.WWN || report.Stored[1].SharedWith[0].Name != "Clone" {
		t.Fatalf("identity report: %#v", report)
	}
	if response := get("drv_missing"); response.Code != http.StatusNotFound {
		t.Fatalf("unknown drive: %d", response.Code)
	}
	unseen, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Unseen"})
	if err != nil {
		t.Fatal(err)
	}
	if body := get(unseen.ID).Body.String(); body != `{"drive_id":"`+unseen.ID+`","stored":[],"conflicts":0}`+"\n" {
		t.Fatalf("drive without identities: %s", body)
	}
}
