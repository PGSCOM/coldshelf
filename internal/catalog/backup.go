package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BackupResult describes a verified catalog backup file.
type BackupResult struct {
	Path              string `json:"path"`
	SizeBytes         int64  `json:"size_bytes"`
	SHA256            string `json:"sha256"`
	SchemaVersion     int    `json:"schema_version"`
	Drives            int64  `json:"drives"`
	CompleteSnapshots int64  `json:"complete_snapshots"`
	Entries           int64  `json:"entries"`
	DurationMillis    int64  `json:"duration_ms"`
}

type catalogCounts struct {
	schemaVersion int
	drives        int64
	snapshots     int64
	entries       int64
}

// Backup writes a consistent copy of the live catalog to dest with VACUUM INTO,
// verifies it, and publishes it only if dest still does not exist. An existing
// dest is never modified, and a copy that fails verification is removed.
func (c *Catalog) Backup(ctx context.Context, dest string) (BackupResult, error) {
	started := time.Now()
	if strings.TrimSpace(dest) == "" {
		return BackupResult{}, errors.New("backup path cannot be empty")
	}
	final, err := filepath.Abs(dest)
	if err != nil {
		return BackupResult{}, fmt.Errorf("resolve backup path: %w", err)
	}
	if _, err := os.Lstat(final); err == nil {
		return BackupResult{}, fmt.Errorf("backup %s already exists; choose a new file", final)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return BackupResult{}, fmt.Errorf("inspect backup path: %w", err)
	}

	temp, err := os.CreateTemp(filepath.Dir(final), "."+filepath.Base(final)+".partial-*")
	if err != nil {
		return BackupResult{}, fmt.Errorf("create temporary backup: %w", err)
	}
	tempPath := temp.Name()
	// The temporary file is our own output. After a successful link it is a
	// second name for the published backup; after a rename it is already gone.
	defer os.Remove(tempPath + "-journal")
	defer os.Remove(tempPath)
	if err := temp.Close(); err != nil {
		return BackupResult{}, fmt.Errorf("create temporary backup: %w", err)
	}

	conn, err := c.db.Conn(ctx)
	if err != nil {
		return BackupResult{}, fmt.Errorf("connect to catalog: %w", err)
	}
	defer conn.Close()
	before, err := dataVersion(ctx, conn)
	if err != nil {
		return BackupResult{}, err
	}
	source, err := readCatalogCounts(ctx, conn)
	if err != nil {
		return BackupResult{}, err
	}
	// VACUUM INTO accepts the empty file created above and refuses any non-empty one.
	if _, err := conn.ExecContext(ctx, `VACUUM INTO ?`, tempPath); err != nil {
		return BackupResult{}, fmt.Errorf("write catalog backup: %w", err)
	}
	after, err := dataVersion(ctx, conn)
	if err != nil {
		return BackupResult{}, err
	}
	if err := conn.Close(); err != nil {
		return BackupResult{}, fmt.Errorf("release catalog connection: %w", err)
	}

	if err := syncPath(tempPath); err != nil {
		return BackupResult{}, fmt.Errorf("flush catalog backup: %w", err)
	}
	result, err := VerifyBackup(ctx, tempPath)
	if err != nil {
		return BackupResult{}, err
	}
	// data_version changes only when another connection commits. When it is
	// unchanged, the counts and VACUUM INTO saw the same catalog state, so the
	// backup must match exactly. Otherwise a concurrent commit (a finished scan)
	// landed in between and VerifyBackup's internal checks are what remain.
	if before == after {
		got := catalogCounts{result.SchemaVersion, result.Drives, result.CompleteSnapshots, result.Entries}
		if got != source {
			return BackupResult{}, fmt.Errorf("catalog backup does not match the catalog: backup %+v, catalog %+v", got, source)
		}
	}

	if err := PublishNoReplace(tempPath, final); err != nil {
		return BackupResult{}, err
	}
	result.Path = final
	result.DurationMillis = time.Since(started).Milliseconds()
	return result, nil
}

// VerifyBackup checks a closed catalog file read-only, without creating SQLite
// sidecars: full integrity check, foreign keys, supported schema version, and
// counts. It also reports the file's size and SHA-256.
func VerifyBackup(ctx context.Context, path string) (BackupResult, error) {
	started := time.Now()
	abs, err := filepath.Abs(path)
	if err != nil {
		return BackupResult{}, fmt.Errorf("resolve backup path: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return BackupResult{}, fmt.Errorf("inspect backup: %w", err)
	}
	if !info.Mode().IsRegular() {
		return BackupResult{}, errors.New("backup must be a regular file")
	}
	if err := requireStaticCatalog(abs, "backup"); err != nil {
		return BackupResult{}, err
	}
	counts, err := verifyBackupDatabase(ctx, abs)
	if err != nil {
		return BackupResult{}, err
	}
	file, err := os.Open(abs)
	if err != nil {
		return BackupResult{}, fmt.Errorf("open backup: %w", err)
	}
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return BackupResult{}, fmt.Errorf("hash backup: %w", err)
	}
	return BackupResult{
		Path:              abs,
		SizeBytes:         size,
		SHA256:            hex.EncodeToString(hasher.Sum(nil)),
		SchemaVersion:     counts.schemaVersion,
		Drives:            counts.drives,
		CompleteSnapshots: counts.snapshots,
		Entries:           counts.entries,
		DurationMillis:    time.Since(started).Milliseconds(),
	}, nil
}

func verifyBackupDatabase(ctx context.Context, abs string) (catalogCounts, error) {
	db, err := sql.Open("sqlite", readOnlyCatalogURI(abs, true))
	if err != nil {
		return catalogCounts{}, fmt.Errorf("open backup read-only: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return catalogCounts{}, fmt.Errorf("check backup integrity: %w", err)
	}
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return catalogCounts{}, fmt.Errorf("check backup integrity: %w", err)
		}
		problems = append(problems, line)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return catalogCounts{}, fmt.Errorf("check backup integrity: %w", err)
	}
	if len(problems) != 1 || problems[0] != "ok" {
		return catalogCounts{}, fmt.Errorf("backup integrity check failed: %s", strings.Join(problems, "; "))
	}
	rows, err = db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return catalogCounts{}, fmt.Errorf("check backup relationships: %w", err)
	}
	broken := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return catalogCounts{}, fmt.Errorf("check backup relationships: %w", err)
	}
	if broken {
		return catalogCounts{}, errors.New("backup contains broken foreign-key relationships")
	}
	return readCatalogCounts(ctx, db)
}

// readCatalogCounts reads every count in one statement, so one read snapshot.
func readCatalogCounts(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (catalogCounts, error) {
	var counts catalogCounts
	var rawVersion sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT value FROM metadata WHERE key='schema_version'),
		(SELECT COUNT(*) FROM drives),
		(SELECT COUNT(*) FROM snapshots WHERE status='complete'),
		(SELECT COUNT(*) FROM entries)`).Scan(&rawVersion, &counts.drives, &counts.snapshots, &counts.entries); err != nil {
		return catalogCounts{}, fmt.Errorf("count catalog contents: %w", err)
	}
	version, err := strconv.Atoi(rawVersion.String)
	if err != nil || version < 1 || version > databaseSchemaVersion {
		return catalogCounts{}, fmt.Errorf("unsupported catalog schema version %q", rawVersion.String)
	}
	counts.schemaVersion = version
	return counts, nil
}

func dataVersion(ctx context.Context, conn *sql.Conn) (int64, error) {
	var version int64
	if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read catalog data version: %w", err)
	}
	return version, nil
}

func syncPath(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// renameNoReplace and linkFile are variables so tests can force the fallbacks.
var (
	renameNoReplace = renameNoReplaceOS
	linkFile        = os.Link
)

// existsError reports a publish refused because the final path exists; it
// matches fs.ErrExist.
type existsError struct{ path string }

func (e existsError) Error() string        { return e.path + " already exists; choose a new file" }
func (e existsError) Is(target error) bool { return target == fs.ErrExist }

// PublishNoReplace gives temp the name final only if final does not exist
// (otherwise an error matching fs.ErrExist), trying in order:
//  1. an atomic rename that refuses to replace (Linux renameat2
//     RENAME_NOREPLACE, macOS renamex_np RENAME_EXCL, Windows MoveFileEx
//     without MOVEFILE_REPLACE_EXISTING); temp is gone afterwards;
//  2. a hard link, which also fails atomically when final exists;
//  3. a copy into final created with O_EXCL. It never replaces either, but it
//     is not atomic: a crash or kill during the copy can leave a partial file
//     at final. Only reached where neither 1 nor 2 works (for example FAT/exFAT
//     on BSDs, or a filesystem that rejects renameat2 flags and links). The
//     copy keeps temp's permissions and modification time.
//
// After 2 or 3 temp still exists; removing it is the caller's job.
func PublishNoReplace(temp, final string) error {
	err := PublishNoReplaceAtomic(temp, final)
	if errors.Is(err, ErrNoAtomicPublish) {
		err = copyNoReplace(temp, final)
	}
	if err != nil {
		return err
	}
	// Persist the new directory entry where the platform supports syncing a
	// directory; Windows and some filesystems reject it, which is harmless here.
	if dir, err := os.Open(filepath.Dir(final)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// ErrNoAtomicPublish reports a filesystem where neither the no-replace rename
// nor a hard link works.
var ErrNoAtomicPublish = errors.New("the destination filesystem supports neither a no-replace rename nor hard links, so a file cannot be published without risking a partial file")

// PublishNoReplaceAtomic is steps 1 and 2 of PublishNoReplace: it never
// copies and never syncs the directory (the caller does). Where neither step
// works it returns ErrNoAtomicPublish, wrapping the hard-link error.
func PublishNoReplaceAtomic(temp, final string) error {
	err := renameNoReplace(temp, final)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		if err = linkFile(temp, final); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %w", ErrNoAtomicPublish, err)
		}
	}
	if errors.Is(err, fs.ErrExist) {
		return existsError{final}
	}
	return nil
}

func copyNoReplace(temp, final string) error {
	source, err := os.Open(temp)
	if err != nil {
		return fmt.Errorf("publish %s: %w", final, err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("publish %s: %w", final, err)
	}
	target, err := os.OpenFile(final, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if errors.Is(err, fs.ErrExist) {
		return existsError{final}
	}
	if err != nil {
		return fmt.Errorf("publish %s: %w", final, err)
	}
	_, err = io.Copy(target, source)
	if err == nil {
		// final is the file created above with O_EXCL, so this touches only it.
		err = os.Chtimes(final, info.ModTime(), info.ModTime())
	}
	if err = errors.Join(err, target.Sync(), target.Close()); err != nil {
		// O_EXCL succeeded, so this partial file is ours.
		_ = os.Remove(final)
		return fmt.Errorf("publish %s: %w", final, err)
	}
	return nil
}
