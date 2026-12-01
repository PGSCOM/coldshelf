//go:build linux

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device/devicetest"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/server"
)

func TestScanJobChecksAndRecordsIdentity(t *testing.T) {
	ctx := context.Background()
	mountA, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mountB, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", devicetest.FakeHost(t, map[string]string{mountA: "uuid-a", mountB: "uuid-b"}))
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	scan := func(input server.ScanRequest) (int, string) {
		payload, _ := json.Marshal(input)
		request := httptest.NewRequest(http.MethodPost, "http://localhost/api/scans", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			return response.Code, response.Body.String()
		}
		var job server.Job
		if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if job, _ = srvJob(t, srv, job.ID); job.Status == "complete" || job.Status == "failed" {
				return response.Code, job.Status
			}
		}
		t.Fatal("scan job timed out")
		return 0, ""
	}

	if code, status := scan(server.ScanRequest{Name: "A", Path: mountA}); code != http.StatusAccepted || status != "complete" {
		t.Fatalf("scan A: %d %s", code, status)
	}
	drive, err := db.ResolveDrive(ctx, "A")
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := db.DriveIdentities(ctx, drive.ID); err != nil || len(stored) != 1 || stored[0].Value != "uuid-a" {
		t.Fatalf("identity not recorded by the scan job: %#v, %v", stored, err)
	}
	if code, body := scan(server.ScanRequest{DriveID: drive.ID, Path: mountB}); code != http.StatusBadRequest || !strings.Contains(body, `is not drive \"A\"`) {
		t.Fatalf("rescan of A from B: %d %s", code, body)
	}
	if code, body := scan(server.ScanRequest{Name: "Again", Path: mountA}); code != http.StatusBadRequest || !strings.Contains(body, "already cataloged") || !strings.Contains(body, "force_identity") {
		t.Fatalf("A as a new drive: %d %s", code, body)
	}
	if drives, _ := db.ListDrives(ctx); len(drives) != 1 {
		t.Fatalf("a refused scan created a drive: %#v", drives)
	}
	if code, status := scan(server.ScanRequest{Name: "Again", Path: mountA, ForceIdentity: true}); code != http.StatusAccepted || status != "complete" {
		t.Fatalf("forced scan: %d %s", code, status)
	}
	again, err := db.ResolveDrive(ctx, "Again")
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := db.DriveIdentities(ctx, again.ID); err != nil || len(stored) != 0 {
		t.Fatalf("a forced scan job recorded identities: %#v, %v", stored, err)
	}
}

func TestVerifyJobChecksAndRecordsIdentity(t *testing.T) {
	ctx := context.Background()
	mountA, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mountB, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// B holds the same files (a clone), so only the identity tells them apart.
	for _, mount := range []string{mountA, mountB} {
		if err := os.WriteFile(filepath.Join(mount, "a.txt"), []byte("alpha"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", devicetest.FakeHost(t, map[string]string{mountA: "uuid-a", mountB: "uuid-b"}))
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Cataloged without recording an identity: the first verify records it.
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, mountA, "full")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, mountA, scanner.Options{HashMode: scanner.HashFull}, writer.Add, nil, writer.AddError); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	verifyFrom := func(request map[string]any) (int, string) {
		payload, _ := json.Marshal(request)
		post := httptest.NewRequest(http.MethodPost, "http://localhost/api/drives/"+drive.ID+"/verifications", bytes.NewReader(payload))
		post.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, post)
		if response.Code != http.StatusAccepted {
			return response.Code, response.Body.String()
		}
		var job server.Job
		if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if job, _ = srvJob(t, srv, job.ID); job.Status == "complete" || job.Status == "failed" || job.Status == "interrupted" {
				return response.Code, job.Status
			}
		}
		t.Fatal("verify job timed out")
		return 0, ""
	}
	storedValues := func() []string {
		stored, err := db.DriveIdentities(ctx, drive.ID)
		if err != nil {
			t.Fatal(err)
		}
		var values []string
		for _, item := range stored {
			values = append(values, item.Value)
		}
		return values
	}

	if code, status := verifyFrom(map[string]any{"mount_path": mountA}); code != http.StatusAccepted || status != "complete" {
		t.Fatalf("verify A: %d %s", code, status)
	}
	if got := storedValues(); len(got) != 1 || got[0] != "uuid-a" {
		t.Fatalf("a server verify must record the identity like the CLI: %v", got)
	}
	code, body := verifyFrom(map[string]any{"mount_path": mountB})
	if code != http.StatusBadRequest || !strings.Contains(body, `"identity_refused":true`) || !strings.Contains(body, "force_identity") {
		t.Fatalf("verify A from the clone B: %d %s", code, body)
	}
	if runs, err := db.ListVerifyRuns(ctx, drive.ID, 10); err != nil || len(runs) != 1 {
		t.Fatalf("an identity refusal created a run: %#v, %v", runs, err)
	}
	// Other refusals are not flagged as identity refusals.
	if code, body := verifyFrom(map[string]any{"mount_path": mountA, "resume": true}); code != http.StatusBadRequest || strings.Contains(body, "identity_refused") {
		t.Fatalf("nothing to resume: %d %s", code, body)
	}
	if code, status := verifyFrom(map[string]any{"mount_path": mountB, "force_identity": true}); code != http.StatusAccepted || status != "complete" {
		t.Fatalf("forced verify from B: %d %s", code, status)
	}
	if got := storedValues(); len(got) != 1 || got[0] != "uuid-a" {
		t.Fatalf("a forced verify recorded the clone's identity: %v", got)
	}
}

func srvJob(t *testing.T, srv *server.Server, id string) (server.Job, error) {
	t.Helper()
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/api/jobs/"+id, nil))
	var job server.Job
	return job, json.Unmarshal(response.Body.Bytes(), &job)
}
