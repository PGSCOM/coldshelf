package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/server"
)

type jobFixture struct {
	t     *testing.T
	path  string
	db    *catalog.Catalog
	drive catalog.Drive
	root  string
	srv   *server.Server
}

type jobView struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Status          string `json:"status"`
	DriveID         string `json:"drive_id"`
	SnapshotID      int64  `json:"snapshot_id"`
	RunID           int64  `json:"run_id"`
	CancelRequested bool   `json:"cancel_requested"`
	Error           string `json:"error"`
	Verify          *struct {
		Files      int64 `json:"files"`
		PriorFiles int64 `json:"prior_files"`
		TotalFiles int64 `json:"total_files"`
		TotalBytes int64 `json:"total_bytes"`
	} `json:"verify"`
}

// newJobFixture catalogs, with full hashes, a drive holding a 64 KiB file:
// at --max-rate 1Ki reading it takes about a minute, so a job is reliably
// still running when a test cancels it.
func newJobFixture(t *testing.T) *jobFixture {
	t.Helper()
	ctx := context.Background()
	f := &jobFixture{t: t, path: filepath.Join(t.TempDir(), "catalog.db"), root: filepath.Join(t.TempDir(), "drive")}
	if err := os.MkdirAll(filepath.Join(f.root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"docs/a.txt": []byte("alpha"), "big.bin": bytes.Repeat([]byte{7}, 64<<10), "z.txt": []byte("zulu")}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(f.root, filepath.FromSlash(name)), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if f.db, err = catalog.Open(f.path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.db.Close() })
	if f.drive, err = f.db.CreateDrive(ctx, catalog.NewDrive{Name: "Jobs", SourcePath: f.root}); err != nil {
		t.Fatal(err)
	}
	writer, err := f.db.StartSnapshot(ctx, f.drive.ID, f.root, "full")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, f.root, scanner.Options{HashMode: scanner.HashFull}, writer.Add, nil, writer.AddError); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if f.drive, err = f.db.GetDrive(ctx, f.drive.ID); err != nil {
		t.Fatal(err)
	}
	if f.srv, err = server.New(f.db, "test"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *jobFixture) do(method, path string, body any, target any) (int, string) {
	f.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, "http://localhost"+path, reader)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(response, request)
	if target != nil && response.Code < 300 {
		if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
			f.t.Fatal(err)
		}
	}
	return response.Code, response.Body.String()
}

func (f *jobFixture) startVerify(request map[string]any) (jobView, int, string) {
	var job jobView
	code, body := f.do(http.MethodPost, "/api/drives/"+f.drive.ID+"/verifications", request, &job)
	return job, code, body
}

// wait polls a job until it leaves its running states.
func (f *jobFixture) wait(id string) jobView {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var job jobView
		if code, body := f.do(http.MethodGet, "/api/jobs/"+id, nil, &job); code != http.StatusOK {
			f.t.Fatalf("job %s: %d %s", id, code, body)
		}
		if job.Status == "complete" || job.Status == "failed" || job.Status == "interrupted" {
			return job
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("job %s still %s", id, job.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestVerificationJobCompletesAndIsListed(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	job, code, body := f.startVerify(map[string]any{"mount_path": f.root})
	if code != http.StatusAccepted || job.Kind != "verify" || job.RunID == 0 || job.DriveID != f.drive.ID {
		t.Fatalf("start: %d %s", code, body)
	}
	done := f.wait(job.ID)
	if done.Status != "complete" || done.Verify == nil || done.Verify.Files != 3 || done.Verify.TotalFiles != 3 || done.Verify.TotalBytes != 64<<10+9 {
		t.Fatalf("finished job: %#v %#v", done, done.Verify)
	}
	run, err := f.db.GetVerifyRun(context.Background(), job.RunID)
	if err != nil || run.Status != "complete" || run.FilesOK != 3 {
		t.Fatalf("run: %#v, %v", run, err)
	}
	var jobs []jobView
	if code, _ := f.do(http.MethodGet, "/api/jobs", nil, &jobs); code != http.StatusOK || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("job list: %d %#v", code, jobs)
	}
	if code, _ := f.do(http.MethodPost, "/api/jobs/"+job.ID+"/cancel", nil, nil); code != http.StatusConflict {
		t.Fatalf("cancel of a finished job: %d", code)
	}
	if code, _ := f.do(http.MethodPost, "/api/jobs/verify_missing/cancel", nil, nil); code != http.StatusNotFound {
		t.Fatalf("cancel of an unknown job: %d", code)
	}
}

func TestCancelledVerificationIsInterruptedAndResumes(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	job, code, body := f.startVerify(map[string]any{"mount_path": f.root, "max_rate": "1Ki"})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, body)
	}
	var cancelled jobView
	if code, body := f.do(http.MethodPost, "/api/jobs/"+job.ID+"/cancel", nil, &cancelled); code != http.StatusAccepted || !cancelled.CancelRequested {
		t.Fatalf("cancel: %d %s", code, body)
	}
	stopped := f.wait(job.ID)
	run, err := f.db.GetVerifyRun(context.Background(), job.RunID)
	if stopped.Status != "interrupted" || err != nil || run.Status != "interrupted" || !run.CompletedAt.IsZero() || run.FilesOK != 0 {
		t.Fatalf("cancelled verify: job %#v, run %#v, %v", stopped, run, err)
	}
	// The cancelled file was not counted; resuming finishes the same run.
	resumed, code, body := f.startVerify(map[string]any{"mount_path": f.root, "resume": true})
	if code != http.StatusAccepted || resumed.RunID != job.RunID {
		t.Fatalf("resume: %d %s", code, body)
	}
	if done := f.wait(resumed.ID); done.Status != "complete" {
		t.Fatalf("resumed job: %#v", done)
	}
	if run, err := f.db.GetVerifyRun(context.Background(), job.RunID); err != nil || run.Status != "complete" || run.FilesOK != 3 || run.Problems() != 0 {
		t.Fatalf("resumed run: %#v, %v", run, err)
	}
}

func TestVerificationRequestsRefusedLikeTheCLI(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	for name, request := range map[string]map[string]any{
		"relative mount":    {"mount_path": "drive"},
		"missing mount":     {"mount_path": filepath.Join(f.root, "nope")},
		"other drive":       {"mount_path": t.TempDir()},
		"bad rate":          {"mount_path": f.root, "max_rate": "fast"},
		"nothing to resume": {"mount_path": f.root, "resume": true},
	} {
		if _, code, body := f.startVerify(request); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if code, body := f.do(http.MethodPost, "/api/drives/drv_missing/verifications", map[string]any{"mount_path": f.root}, nil); code != http.StatusNotFound {
		t.Errorf("unknown drive: %d %s", code, body)
	}
	if code, body := f.do(http.MethodPost, "/api/drives/"+f.drive.ID+"/verifications", map[string]any{"mount_path": f.root, "extra": 1}, nil); code != http.StatusBadRequest {
		t.Errorf("unknown field: %d %s", code, body)
	}
	if runs, err := f.db.ListVerifyRuns(context.Background(), f.drive.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("refusals created runs: %#v, %v", runs, err)
	}
	var jobs []jobView
	if f.do(http.MethodGet, "/api/jobs", nil, &jobs); len(jobs) != 0 {
		t.Fatalf("refusals left jobs: %#v", jobs)
	}
}

func TestVerificationRefusedWhileAnotherProcessVerifies(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	// A CLI verify in another process holds a run with a fresh heartbeat.
	cli, err := catalog.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	held, err := cli.StartVerifyRun(context.Background(), f.drive.ID, *f.drive.LatestSnapshotID, f.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, resume := range []bool{false, true} {
		if _, code, body := f.startVerify(map[string]any{"mount_path": f.root, "resume": resume}); code != http.StatusConflict || !strings.Contains(body, "already being verified") {
			t.Fatalf("resume=%v over a live run: %d %s", resume, code, body)
		}
	}
	if run, err := f.db.GetVerifyRun(context.Background(), held.ID); err != nil || run.Status != "running" || !run.UpdatedAt.Equal(held.UpdatedAt) {
		t.Fatalf("the other process's run changed: %#v, %v", run, err)
	}
}

func TestCancelledScanIsInterruptedAndResumes(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	scan := map[string]any{"drive_id": f.drive.ID, "path": f.root, "hash_mode": "full", "max_rate": "1Ki"}
	var job jobView
	code, body := f.do(http.MethodPost, "/api/scans", scan, &job)
	if code != http.StatusAccepted || job.Kind != "scan" || job.SnapshotID == 0 {
		t.Fatalf("scan: %d %s", code, body)
	}
	// One heavy job at a time: no verification while the scan runs, and no
	// second scan.
	if _, code, body := f.startVerify(map[string]any{"mount_path": f.root}); code != http.StatusConflict {
		t.Fatalf("verify during a scan: %d %s", code, body)
	}
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"path": f.root}, nil); code != http.StatusBadRequest || !strings.Contains(body, "another job is running") {
		t.Fatalf("second scan: %d %s", code, body)
	}
	if code, body := f.do(http.MethodPost, "/api/jobs/"+job.ID+"/cancel", nil, nil); code != http.StatusAccepted {
		t.Fatalf("cancel: %d %s", code, body)
	}
	stopped := f.wait(job.ID)
	if stopped.Status != "interrupted" || !strings.Contains(stopped.Error, "resume") {
		t.Fatalf("cancelled scan: %#v", stopped)
	}
	ctx := context.Background()
	drive, err := f.db.GetDrive(ctx, f.drive.ID)
	if err != nil || drive.LatestSnapshotID == nil || *drive.LatestSnapshotID != *f.drive.LatestSnapshotID {
		t.Fatalf("a cancelled scan replaced the latest snapshot: %#v, %v", drive, err)
	}
	if snapshot, err := f.db.GetSnapshot(ctx, job.SnapshotID); err != nil || snapshot.Status != "scanning" {
		t.Fatalf("cancelled snapshot: %#v, %v", snapshot, err)
	}
	// Resuming needs the options the scan started with.
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"drive_id": f.drive.ID, "path": f.root, "hash_mode": "quick", "resume": true}, nil); code != http.StatusBadRequest || !strings.Contains(body, "different options") {
		t.Fatalf("resume with other options: %d %s", code, body)
	}
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"path": f.root, "resume": true}, nil); code != http.StatusBadRequest || !strings.Contains(body, "drive_id") {
		t.Fatalf("resume without a drive: %d %s", code, body)
	}
	var resumed jobView
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"drive_id": f.drive.ID, "path": f.root, "hash_mode": "full", "resume": true}, &resumed); code != http.StatusAccepted || resumed.SnapshotID != job.SnapshotID {
		t.Fatalf("resume: %d %s", code, body)
	}
	if done := f.wait(resumed.ID); done.Status != "complete" {
		t.Fatalf("resumed scan: %#v", done)
	}
	if drive, err := f.db.GetDrive(ctx, f.drive.ID); err != nil || *drive.LatestSnapshotID != job.SnapshotID || drive.FileCount != f.drive.FileCount {
		t.Fatalf("resumed scan did not become the latest: %#v, %v", drive, err)
	}
	// With the scan gone, verification is allowed again.
	if again, code, body := f.startVerify(map[string]any{"mount_path": f.root}); code != http.StatusAccepted || f.wait(again.ID).Status != "complete" {
		t.Fatalf("verify after the scan: %d %s", code, body)
	}
}

func TestServerShutdownInterruptsRunningVerification(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	job, code, body := f.startVerify(map[string]any{"mount_path": f.root, "max_rate": "1Ki"})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, body)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- f.srv.ListenAndServe(ctx, "127.0.0.1:0") }()
	stop()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	run, err := f.db.GetVerifyRun(context.Background(), job.RunID)
	if err != nil || run.Status != "interrupted" {
		t.Fatalf("run after shutdown: %#v, %v", run, err)
	}
	// A request that arrives during shutdown never starts a job that could
	// outlive the process.
	if _, code, body := f.startVerify(map[string]any{"mount_path": f.root, "resume": true}); code != http.StatusServiceUnavailable {
		t.Fatalf("verify after shutdown: %d %s", code, body)
	}
	if code, body := f.do(http.MethodPost, "/api/scans", map[string]any{"path": f.root}, nil); code != http.StatusBadRequest || !strings.Contains(body, "shutting down") {
		t.Fatalf("scan after shutdown: %d %s", code, body)
	}
	if run, err := f.db.GetVerifyRun(context.Background(), job.RunID); err != nil || run.Status != "interrupted" {
		t.Fatalf("refused request touched the run: %#v, %v", run, err)
	}
}

func TestVerificationStoppedWhileTheCatalogIsLocked(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	job, code, body := f.startVerify(map[string]any{"mount_path": f.root, "max_rate": "1Ki"})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, body)
	}
	// A writer in another process takes the catalog's write lock.
	holdWriteLock(t, f.path)
	// Stop cannot record the interruption, yet the job is reported
	// interrupted and says how long the run stays locked.
	if code, body := f.do(http.MethodPost, "/api/jobs/"+job.ID+"/cancel", nil, nil); code != http.StatusAccepted {
		t.Fatalf("cancel: %d %s", code, body)
	}
	stopped := f.wait(job.ID)
	if stopped.Status != "interrupted" || !strings.Contains(stopped.Error, "could not be released") {
		t.Fatalf("cancel under a locked catalog: %#v", stopped)
	}
}

// holdWriteLock takes the catalog's write lock in another connection, as a
// writer in another process does, until release is called.
func holdWriteLock(t *testing.T, path string) (release func()) {
	t.Helper()
	ctx := context.Background()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			conn.ExecContext(ctx, "ROLLBACK")
			conn.Close()
			raw.Close()
		}
	}
	t.Cleanup(release)
	return release
}
