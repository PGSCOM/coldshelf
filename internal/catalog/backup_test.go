package catalog_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func seedBackupCatalog(t *testing.T, path string) *catalog.Catalog {
	t.Helper()
	ctx := context.Background()
	db, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	full, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive A", Location: "Shelf 1"})
	if err != nil {
		t.Fatal(err)
	}
	quick, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive B"})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, db, full.ID, []catalog.Entry{
		{Path: "Photos", Name: "Photos", Kind: "directory"},
		{Path: "Photos/beach.jpg", ParentPath: "Photos", Name: "beach.jpg", Extension: "jpg", Kind: "file", Size: 42, ModifiedAt: time.Unix(100, 0), Hash: "sha256:" + strings.Repeat("a", 64)},
		{Path: "Photos/beach-copy.jpg", ParentPath: "Photos", Name: "beach-copy.jpg", Extension: "jpg", Kind: "file", Size: 42, ModifiedAt: time.Unix(100, 0), Hash: "sha256:" + strings.Repeat("a", 64)},
	})
	writer, err := db.StartSnapshot(ctx, quick.ID, "/mnt/b", "quick")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "notes.txt", Name: "notes.txt", Extension: "txt", Kind: "file", Size: 7, ModifiedAt: time.Unix(200, 0), Hash: "quick:abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	return db
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

type catalogView struct {
	Drives     []catalog.Drive
	Snapshots  [][]catalog.Snapshot
	Search     []catalog.SearchHit
	Duplicates []catalog.DuplicateGroup
}

func viewCatalog(t *testing.T, db *catalog.Catalog) catalogView {
	t.Helper()
	ctx := context.Background()
	var view catalogView
	var err error
	if view.Drives, err = db.ListDrives(ctx); err != nil {
		t.Fatal(err)
	}
	for _, drive := range view.Drives {
		snapshots, err := db.ListSnapshots(ctx, drive.ID)
		if err != nil {
			t.Fatal(err)
		}
		view.Snapshots = append(view.Snapshots, snapshots)
	}
	if view.Search, err = db.Search(ctx, "beach", "", 50); err != nil {
		t.Fatal(err)
	}
	if view.Duplicates, err = db.Duplicates(ctx, "", 50); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestBackupRestoresIdenticalCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := seedBackupCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	outDir := t.TempDir()
	out := filepath.Join(outDir, "backup.db")

	result, err := db.Backup(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != out || result.Drives != 2 || result.CompleteSnapshots != 2 || result.Entries != 4 || result.SchemaVersion != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	info, err := os.Stat(out)
	if err != nil || info.Size() != result.SizeBytes || sha256File(t, out) != result.SHA256 {
		t.Fatalf("reported size/hash do not match the file: %+v, %v", result, err)
	}
	// Only the backup itself: no temporary file and no -wal/-shm/-journal sidecars.
	if names := dirNames(t, outDir); !reflect.DeepEqual(names, []string{"backup.db"}) {
		t.Fatalf("unexpected files beside backup: %v", names)
	}
	verified, err := catalog.VerifyBackup(ctx, out)
	if err != nil || verified.SHA256 != result.SHA256 {
		t.Fatalf("verify: %+v, %v", verified, err)
	}
	if names := dirNames(t, outDir); len(names) != 1 {
		t.Fatalf("VerifyBackup created sidecars: %v", names)
	}

	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	copyFile(t, out, restoredPath)
	restored, err := catalog.Open(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	want, got := viewCatalog(t, db), viewCatalog(t, restored)
	if len(want.Duplicates) != 1 || !strings.HasPrefix(want.Duplicates[0].Hash, "sha256:") || len(want.Search) != 2 {
		t.Fatalf("fixture lost its duplicates or search hits: %+v", want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored catalog differs:\n got %+v\nwant %+v", got, want)
	}
}

func TestBackupRefusesExistingDestination(t *testing.T) {
	t.Parallel()
	db := seedBackupCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	for name, content := range map[string][]byte{"empty": {}, "non-empty": []byte("precious data")} {
		dir := t.TempDir()
		out := filepath.Join(dir, "backup.db")
		if err := os.WriteFile(out, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Backup(context.Background(), out); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("%s: expected refusal, got %v", name, err)
		}
		after, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(after, content) {
			t.Fatalf("%s: destination changed: %q, %v", name, after, err)
		}
		if names := dirNames(t, dir); len(names) != 1 {
			t.Fatalf("%s: temporary files left: %v", name, names)
		}
	}
}

func TestBackupWhileSnapshotWriterIsOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	seedBackupCatalog(t, path)
	// The scan runs in one handle (the server process); the backup opens the
	// catalog afresh while that write transaction is held, like the CLI does.
	scanner, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer scanner.Close()
	drives, err := scanner.ListDrives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := scanner.StartSnapshot(ctx, drives[0].ID, "/mounted", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "uncommitted.bin", Name: "uncommitted.bin", Extension: "bin", Kind: "file", Size: 1}); err != nil {
		t.Fatal(err)
	}

	fresh, err := catalog.Open(path)
	if err != nil {
		t.Fatalf("open during scan: %v", err)
	}
	defer fresh.Close()
	out := filepath.Join(t.TempDir(), "backup.db")
	result, err := fresh.Backup(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if result.Entries != 4 || result.CompleteSnapshots != 2 {
		t.Fatalf("backup included uncommitted work: %+v", result)
	}
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	copyFile(t, out, restoredPath)
	restored, err := catalog.Open(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if hits, err := restored.Search(ctx, "uncommitted", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("uncommitted entry in backup: %+v, %v", hits, err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatalf("writer could not complete after backup: %v", err)
	}
}

func TestVerifyBackupDetectsCorruption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := seedBackupCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	out := filepath.Join(t.TempDir(), "backup.db")
	if _, err := db.Backup(ctx, out); err != nil {
		t.Fatal(err)
	}

	// Locate the root page of the entries b-tree in the valid backup.
	probe, err := sql.Open("sqlite", "file:"+filepath.ToSlash(out)+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	var pageSize, rootPage int64
	if err := probe.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if err := probe.QueryRow(`SELECT rootpage FROM sqlite_master WHERE type='table' AND name='entries'`).Scan(&rootPage); err != nil {
		t.Fatal(err)
	}
	probe.Close()

	corrupt := filepath.Join(t.TempDir(), "corrupt.db")
	copyFile(t, out, corrupt)
	data, err := os.ReadFile(corrupt)
	if err != nil {
		t.Fatal(err)
	}
	// Overwrite the b-tree page header (page type, freeblock, cell count) so
	// the page is structurally invalid, not just carrying different values.
	offset := (rootPage - 1) * pageSize
	for i := int64(0); i < 8; i++ {
		data[offset+i] ^= 0xFF
	}
	if err := os.WriteFile(corrupt, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.VerifyBackup(ctx, corrupt); err == nil {
		t.Fatal("corrupted backup passed verification")
	}
	if _, err := catalog.VerifyBackup(ctx, out); err != nil {
		t.Fatalf("original backup no longer verifies: %v", err)
	}
}

func TestBackupRemovesTemporaryFileOnFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := seedBackupCatalog(t, path)
	// A dangling snapshot row survives VACUUM INTO and fails foreign_key_check
	// on the copy, after the temporary file has been fully written.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO snapshots(drive_id, source_path, status, started_at) VALUES('missing-drive', '/x', 'failed', 1)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	dir := t.TempDir()
	if _, err := db.Backup(ctx, filepath.Join(dir, "backup.db")); err == nil || !strings.Contains(err.Error(), "foreign-key") {
		t.Fatalf("expected verification failure, got %v", err)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("files left after failed backup: %v", names)
	}
}

// Not parallel: it swaps the package-level link function.
func TestBackupCopyFallbackWithoutHardLinks(t *testing.T) {
	ctx := context.Background()
	db := seedBackupCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	errNoLinks := errors.New("hard links not supported")

	restore := catalog.SetLinkFileForTest(func(string, string) error { return errNoLinks })
	dir := t.TempDir()
	out := filepath.Join(dir, "backup.db")
	result, err := db.Backup(ctx, out)
	restore()
	if err != nil {
		t.Fatal(err)
	}
	if sha256File(t, out) != result.SHA256 {
		t.Fatal("copied backup does not match the verified hash")
	}
	if _, err := catalog.VerifyBackup(ctx, out); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"backup.db"}) {
		t.Fatalf("unexpected files: %v", names)
	}

	// The destination appears between the early check and publishing.
	dir = t.TempDir()
	out = filepath.Join(dir, "backup.db")
	intruder := []byte("someone else's file")
	restore = catalog.SetLinkFileForTest(func(string, string) error {
		if err := os.WriteFile(out, intruder, 0o600); err != nil {
			t.Error(err)
		}
		return errNoLinks
	})
	_, err = db.Backup(ctx, out)
	restore()
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected refusal, got %v", err)
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, intruder) {
		t.Fatalf("existing file changed: %q, %v", got, err)
	}
	if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"backup.db"}) {
		t.Fatalf("temporary files left: %v", names)
	}
}
