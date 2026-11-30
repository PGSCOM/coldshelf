package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestSnapshotErrorsEndpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "API errors"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/api", "full")
	if err != nil {
		t.Fatal(err)
	}
	writer.AddError("a/<b>.txt", "hash", errors.New("permission denied"))
	writer.AddError("c.txt", "stat", errors.New("no such device"))
	if err := writer.Fail(errors.New("scan root is no longer available")); err != nil {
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

	response := get(fmt.Sprintf("/api/snapshots/%d/errors?limit=1", writer.ID()))
	if response.Code != http.StatusOK {
		t.Fatalf("errors endpoint: %d %s", response.Code, response.Body.String())
	}
	var body struct {
		SnapshotID int64  `json:"snapshot_id"`
		Status     string `json:"status"`
		ErrorCount int64  `json:"error_count"`
		Stored     int64  `json:"stored"`
		Errors     []struct {
			Path, Op, Message string
		} `json:"errors"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.SnapshotID != writer.ID() || body.Status != "failed" || body.ErrorCount != 2 || body.Stored != 2 ||
		len(body.Errors) != 1 || body.Errors[0].Path != "a/<b>.txt" || body.Errors[0].Op != "hash" {
		t.Fatalf("unexpected body: %+v", body)
	}
	if code := get("/api/snapshots/999/errors").Code; code != http.StatusNotFound {
		t.Fatalf("missing snapshot: %d", code)
	}
	if code := get("/api/snapshots/abc/errors").Code; code != http.StatusBadRequest {
		t.Fatalf("invalid snapshot id: %d", code)
	}
}
