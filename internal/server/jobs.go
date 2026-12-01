package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/throttle"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

type ScanRequest struct {
	DriveID  string   `json:"drive_id"`
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Location string   `json:"location"`
	Notes    string   `json:"notes"`
	Tags     []string `json:"tags"`
	HashMode string   `json:"hash_mode"`
	Exclude  []string `json:"exclude"`
	MaxRate  string   `json:"max_rate"`
	// ForceIdentity scans even if the root's physical identity belongs to
	// another drive (clones, USB adapters with one serial for every disk).
	ForceIdentity bool `json:"force_identity"`
}

// VerifyRequest starts a verification of a mounted drive. MaxRate is in bytes
// per second ("50M", "1G"); empty means unlimited. ForceIdentity verifies
// even if the mount's physical identity says it is another drive (the
// top-level entries check still applies; identities are not recorded).
type VerifyRequest struct {
	MountPath     string `json:"mount_path"`
	Resume        bool   `json:"resume"`
	MaxRate       string `json:"max_rate"`
	ForceIdentity bool   `json:"force_identity"`
}

// Job is a scan or verification running in this server process. Scan
// progress is in Progress, verification progress in Verify.
type Job struct {
	ID              string           `json:"id"`
	Kind            string           `json:"kind"`
	Status          string           `json:"status"`
	DriveID         string           `json:"drive_id"`
	SnapshotID      int64            `json:"snapshot_id,omitempty"`
	RunID           int64            `json:"run_id,omitempty"`
	Progress        scanner.Progress `json:"progress"`
	Verify          *verify.Progress `json:"verify,omitempty"`
	CancelRequested bool             `json:"cancel_requested,omitempty"`
	Error           string           `json:"error,omitempty"`
	StartedAt       time.Time        `json:"started_at"`
	CompletedAt     time.Time        `json:"completed_at,omitzero"`

	cancel context.CancelFunc
}

func (j *Job) finished() bool {
	return j.Status == "complete" || j.Status == "failed" || j.Status == "interrupted"
}

var (
	errJobNotFound = errors.New("job not found")
	// errJobsBusy refuses a job that would fight a running one for the
	// catalog's write lock: a scan holds it for its whole duration.
	errJobsBusy = errors.New("another job is running")
	errJobDone  = errors.New("job already finished")
	// errShuttingDown refuses jobs once Shutdown began: they could outlive
	// the process and leave a run locked.
	errShuttingDown = errors.New("the server is shutting down")
)

type jobManager struct {
	catalog *catalog.Catalog
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.RWMutex
	jobs    map[string]*Job
}

func newJobManager(c *catalog.Catalog) *jobManager {
	ctx, stop := context.WithCancel(context.Background())
	return &jobManager{catalog: c, ctx: ctx, stop: stop, jobs: make(map[string]*Job)}
}

// admit registers a new queued job unless it would run alongside a scan:
// one scan at a time, and no verification while a scan runs (or the other
// way round). Verifications of different drives may run together; the same
// drive is guarded by the catalog's verify lock.
func (m *jobManager) admit(kind string) (*Job, context.Context, error) {
	id, err := randomID(kind + "_")
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return nil, nil, errShuttingDown
	}
	for _, other := range m.jobs {
		if !other.finished() && (kind == "scan" || other.Kind == "scan") {
			return nil, nil, fmt.Errorf("%w: %s job %s; wait for it or cancel it first", errJobsBusy, other.Kind, other.ID)
		}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	job := &Job{ID: id, Kind: kind, Status: "queued", StartedAt: time.Now().UTC(), cancel: cancel}
	m.jobs[id] = job
	// Counted from admission, under the lock Shutdown takes, so Shutdown
	// waits for every job it did not refuse.
	m.wg.Add(1)
	return job, ctx, nil
}

// drop forgets a job that was refused before it started.
func (m *jobManager) drop(job *Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job.cancel()
	delete(m.jobs, job.ID)
	m.wg.Done()
}

// done releases a finished job's context and its Shutdown slot.
func (m *jobManager) done(id string) {
	m.mu.Lock()
	if job := m.jobs[id]; job != nil {
		job.cancel()
	}
	m.mu.Unlock()
	m.wg.Done()
}

// cleanPath validates a path typed in the UI: absolute, no NUL byte.
func cleanPath(raw, what string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%s is required", what)
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("%s contains an invalid NUL byte", what)
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%s must be absolute", what)
	}
	return filepath.Clean(raw), nil
}

func (m *jobManager) Start(input ScanRequest) (Job, error) {
	root, err := cleanPath(input.Path, "scan path")
	if err != nil {
		return Job{}, err
	}
	if input.HashMode == "" {
		input.HashMode = string(scanner.HashNone)
	}
	info, err := os.Stat(root)
	if err != nil {
		return Job{}, fmt.Errorf("open scan path: %w", err)
	}
	if !info.IsDir() {
		return Job{}, fmt.Errorf("scan path must be a directory or mounted volume")
	}
	mode := scanner.HashMode(input.HashMode)
	if mode != scanner.HashNone && mode != scanner.HashQuick && mode != scanner.HashFull {
		return Job{}, fmt.Errorf("hash_mode must be none, quick, or full")
	}
	maxRate, err := throttle.ParseRate(input.MaxRate)
	if err != nil {
		return Job{}, err
	}

	job, ctx, err := m.admit("scan")
	if err != nil {
		return Job{}, err
	}
	driveID := strings.TrimSpace(input.DriveID)
	var existing catalog.Drive
	if driveID != "" {
		if existing, err = m.catalog.ResolveDrive(ctx, driveID); err != nil {
			m.drop(job)
			return Job{}, err
		}
	}
	if err := checkScanIdentity(ctx, m.catalog, existing, root, input.ForceIdentity); err != nil {
		m.drop(job)
		return Job{}, err
	}
	if driveID == "" {
		name := strings.TrimSpace(input.Name)
		if name == "" {
			name = filepath.Base(root)
		}
		drive, err := m.catalog.CreateDrive(ctx, catalog.NewDrive{
			Name: name, SourcePath: root, Location: input.Location, Notes: input.Notes, Tags: input.Tags,
		})
		if err != nil {
			m.drop(job)
			return Job{}, err
		}
		driveID = drive.ID
	} else {
		driveID = existing.ID
	}
	m.update(job.ID, func(job *Job) { job.DriveID = driveID })

	go m.run(ctx, job.ID, driveID, root, scanner.Options{HashMode: mode, Exclude: input.Exclude, MaxRate: maxRate}, !input.ForceIdentity)
	return m.Get(job.ID)
}

// run scans; a cancelled scan ends failed and its snapshot is recorded
// failed, so the drive keeps its previous complete snapshot.
func (m *jobManager) run(ctx context.Context, jobID, driveID, root string, options scanner.Options, recordIdentity bool) {
	defer m.done(jobID)
	m.update(jobID, func(job *Job) { job.Status = "scanning" })

	writer, err := m.catalog.StartSnapshot(ctx, driveID, root, string(options.HashMode))
	if err != nil {
		m.fail(jobID, scanFailure(ctx, err))
		return
	}
	m.update(jobID, func(job *Job) { job.SnapshotID = writer.ID() })

	_, scanErr := scanner.Scan(ctx, root, options,
		writer.Add,
		func(progress scanner.Progress) {
			m.update(jobID, func(job *Job) { job.Progress = progress })
		},
		writer.AddError,
	)
	if scanErr != nil || ctx.Err() != nil { // cancelled after the walk: still never complete
		scanErr = scanFailure(ctx, scanErr)
		_ = writer.Fail(scanErr)
		m.fail(jobID, scanErr)
		return
	}
	if _, err := writer.Complete(); err != nil {
		m.fail(jobID, err)
		return
	}
	if recordIdentity { // never after a forced scan: it would teach the drive another disk's identity
		recordScanIdentity(m.catalog, driveID, root)
	}
	m.update(jobID, func(job *Job) {
		job.Status = "complete"
		job.CompletedAt = time.Now().UTC()
	})
}

func scanFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.New("scan cancelled; nothing it read replaces the drive's latest complete snapshot")
	}
	return err
}

// StartVerify runs every check of `coldshelf verify` synchronously, so a
// refusal is the request's error, then verifies in the background.
func (m *jobManager) StartVerify(driveRef string, input VerifyRequest) (Job, error) {
	mount, err := cleanPath(input.MountPath, "mount_path")
	if err != nil {
		return Job{}, err
	}
	maxRate, err := throttle.ParseRate(input.MaxRate)
	if err != nil {
		return Job{}, err
	}
	drive, err := m.catalog.ResolveDrive(context.Background(), driveRef)
	if err != nil {
		return Job{}, err
	}
	job, ctx, err := m.admit("verify")
	if err != nil {
		return Job{}, err
	}
	m.update(job.ID, func(job *Job) { job.DriveID = drive.ID })
	session, err := verify.Start(ctx, m.catalog, drive.ID, verify.Options{
		Mount: mount, Resume: input.Resume, MaxRate: maxRate, ForceIdentity: input.ForceIdentity,
		OnProgress: func(progress verify.Progress) {
			m.update(job.ID, func(job *Job) { job.Verify = &progress })
		},
	})
	if err != nil {
		m.drop(job)
		return Job{}, err
	}
	m.update(job.ID, func(job *Job) {
		job.Status, job.RunID = "verifying", session.Run().ID
		job.Verify = &verify.Progress{PriorFiles: session.Run().FilesOK + session.Run().Problems() + session.Run().FilesUnhashed,
			PriorBytes: session.Run().BytesRead}
	})
	go m.runVerify(ctx, job.ID, session)
	return m.Get(job.ID)
}

// runVerify ends complete, interrupted (cancelled or drive lost: the run is
// resumable) or failed. A cancelled verify is reported interrupted even if
// a locked catalog kept it from recording that; its error then says how
// long the run stays locked.
func (m *jobManager) runVerify(ctx context.Context, jobID string, session *verify.Session) {
	defer m.done(jobID)
	run, err := session.Verify(ctx)
	m.update(jobID, func(job *Job) {
		job.CompletedAt = time.Now().UTC()
		switch {
		case err == nil:
			job.Status = "complete"
		case run.Status == "interrupted" || job.CancelRequested:
			job.Status, job.Error = "interrupted", err.Error()
		default:
			job.Status, job.Error = "failed", err.Error()
		}
	})
}

// Cancel asks a running job to stop. It returns once the request is
// recorded; the job reaches its final status shortly after.
func (m *jobManager) Cancel(id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := m.jobs[id]
	if job == nil {
		return Job{}, errJobNotFound
	}
	if job.finished() {
		return *job, errJobDone
	}
	job.CancelRequested = true
	job.cancel()
	return *job, nil
}

// Shutdown cancels every job and waits, up to timeout, for them to record
// their final state (a failed snapshot, an interrupted verification).
func (m *jobManager) Shutdown(timeout time.Duration) {
	m.mu.Lock()
	m.stop() // under the lock: no admit can slip in after the Wait starts
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (m *jobManager) Get(id string) (Job, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	job := m.jobs[id]
	if job == nil {
		return Job{}, errJobNotFound
	}
	return *job, nil
}

// List returns every job of this server process, newest first.
func (m *jobManager) List() []Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		out = append(out, *job)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

func (m *jobManager) update(id string, mutate func(*Job)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if job := m.jobs[id]; job != nil {
		mutate(job)
	}
}

func (m *jobManager) fail(id string, err error) {
	m.update(id, func(job *Job) {
		job.Status = "failed"
		job.Error = err.Error()
		job.CompletedAt = time.Now().UTC()
	})
}

func randomID(prefix string) (string, error) {
	value := make([]byte, 8)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(value), nil
}
