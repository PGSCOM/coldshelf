package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

// cancelOnWrite simulates a client disconnect on the first body write.
type cancelOnWrite struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (c cancelOnWrite) Write(p []byte) (int, error) {
	c.cancel()
	n, err := c.ResponseRecorder.Write(p)
	if err != nil {
		return n, err
	}
	return n, context.Canceled
}

func TestExportAbortsConnectionOnMidStreamError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Big"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/big", "none")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		name := fmt.Sprintf("file-%05d.txt", i)
		if err := writer.Add(catalog.Entry{Path: name, Name: name, Kind: "file", Size: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}

	for _, format := range []string{"json", "csv"} {
		requestCtx, cancel := context.WithCancel(ctx)
		request := httptest.NewRequest(http.MethodGet, "http://localhost/api/export?format="+format, nil).WithContext(requestCtx)
		recorder := httptest.NewRecorder()
		panicked := func() (value any) {
			defer func() { value = recover() }()
			srv.Handler().ServeHTTP(cancelOnWrite{recorder, cancel}, request)
			return nil
		}()
		cancel()
		if panicked != http.ErrAbortHandler {
			t.Fatalf("%s: handler did not abort the connection: %v", format, panicked)
		}
		if strings.Contains(recorder.Body.String(), `"error"`) {
			t.Fatalf("%s: error JSON appended to a partial export", format)
		}
	}
}
