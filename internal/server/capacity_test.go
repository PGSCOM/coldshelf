//go:build linux || darwin || windows

package server_test

import (
	"net/http"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestVerificationRecordsTheVolumeSize(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	var before []catalog.DriveCapacity
	if code, body := f.do(http.MethodGet, "/api/capacity", nil, &before); code != http.StatusOK || len(before) != 0 {
		t.Fatalf("capacity before: %d %s", code, body)
	}
	job, code, body := f.startVerify(map[string]any{"mount_path": f.root})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, body)
	}
	if done := f.wait(job.ID); done.Status != "complete" {
		t.Fatalf("verify: %#v", done)
	}
	var after []catalog.DriveCapacity
	if code, body := f.do(http.MethodGet, "/api/capacity", nil, &after); code != http.StatusOK || len(after) != 1 {
		t.Fatalf("capacity after: %d %s", code, body)
	}
	if got := after[0]; got.DriveID != f.drive.ID || got.TotalBytes <= 0 || got.FreeBytes > got.TotalBytes {
		t.Fatalf("capacity = %#v", got)
	}
}

func TestCompleteScanRecordsTheVolumeSize(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	var job jobView
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"drive_id": f.drive.ID, "path": f.root}, &job); code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", code, body)
	}
	if done := f.wait(job.ID); done.Status != "complete" {
		t.Fatalf("scan: %#v", done)
	}
	var after []catalog.DriveCapacity
	if code, body := f.do(http.MethodGet, "/api/capacity", nil, &after); code != http.StatusOK || len(after) != 1 || after[0].DriveID != f.drive.ID {
		t.Fatalf("capacity after scan: %d %s", code, body)
	}
}
