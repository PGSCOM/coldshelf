package catalog

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MaxListedUnhashed caps the unhashed and special paths kept in a
// ManifestSummary; the counts are always exact.
const MaxListedUnhashed = 100

type ManifestSummary struct {
	DriveID       string   `json:"drive_id"`
	SnapshotID    int64    `json:"snapshot_id"`
	Files         int64    `json:"files"`
	Bytes         int64    `json:"bytes"`
	Unhashed      int64    `json:"unhashed"`
	UnhashedPaths []string `json:"unhashed_paths"`
	// Special files (FIFOs, sockets, devices) have no content to hash.
	Special      int64    `json:"special"`
	SpecialPaths []string `json:"special_paths"`
}

// WriteManifest writes one GNU sha256sum line per file of a complete snapshot,
// in path order (BINARY collation). Files without a full SHA-256 are left out
// and counted in the summary. snapshotID 0 means the drive's latest snapshot.
func (c *Catalog) WriteManifest(ctx context.Context, driveID string, snapshotID int64, w io.Writer) (ManifestSummary, error) {
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return ManifestSummary{}, err
	}
	if snapshotID == 0 {
		if drive.LatestSnapshotID == nil {
			return ManifestSummary{}, fmt.Errorf("drive %s has no complete snapshot", drive.Name)
		}
		snapshotID = *drive.LatestSnapshotID
	}
	snapshot, err := c.GetSnapshot(ctx, snapshotID)
	if err != nil {
		return ManifestSummary{}, fmt.Errorf("snapshot %d: %w", snapshotID, err)
	}
	if snapshot.DriveID != drive.ID {
		return ManifestSummary{}, fmt.Errorf("snapshot %d does not belong to drive %s", snapshotID, drive.Name)
	}
	if snapshot.Status != "complete" {
		return ManifestSummary{}, fmt.Errorf("snapshot %d is %s, not complete; a manifest of it would look complete", snapshotID, snapshot.Status)
	}
	// The catalog does not store file types. A full-hash scan hashes every
	// regular file and records each failure in scan_errors, so a file it left
	// without a hash and without a hash error was a special file (the scanner
	// never opens those). That holds only if every error of the scan is stored.
	var storedErrors int64
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_errors WHERE snapshot_id=?`, snapshotID).Scan(&storedErrors); err != nil {
		return ManifestSummary{}, fmt.Errorf("count scan errors: %w", err)
	}
	detectSpecial := snapshot.HashMode == "full" && snapshot.ErrorCount <= storedErrors
	summary := ManifestSummary{DriveID: drive.ID, SnapshotID: snapshotID, UnhashedPaths: []string{}, SpecialPaths: []string{}}
	rows, err := c.db.QueryContext(ctx, `SELECT e.path, e.size, e.hash, EXISTS(SELECT 1 FROM scan_errors s
		WHERE s.snapshot_id=e.snapshot_id AND s.path=e.path AND s.op='hash')
		FROM entries e WHERE e.snapshot_id=? AND e.kind='file' ORDER BY e.path COLLATE BINARY`, snapshotID)
	if err != nil {
		return ManifestSummary{}, fmt.Errorf("read manifest entries: %w", err)
	}
	defer rows.Close()
	out := bufio.NewWriter(w)
	for rows.Next() {
		var path, hash string
		var size int64
		var hashFailed bool
		if err := rows.Scan(&path, &size, &hash, &hashFailed); err != nil {
			return ManifestSummary{}, err
		}
		digest, ok := sha256Hex(hash)
		if !ok && hash == "" && detectSpecial && !hashFailed {
			summary.Special++
			if len(summary.SpecialPaths) < MaxListedUnhashed {
				summary.SpecialPaths = append(summary.SpecialPaths, path)
			}
			continue
		}
		if !ok {
			summary.Unhashed++
			if len(summary.UnhashedPaths) < MaxListedUnhashed {
				summary.UnhashedPaths = append(summary.UnhashedPaths, path)
			}
			continue
		}
		if _, err := out.WriteString(ManifestLine(digest, path)); err != nil {
			return ManifestSummary{}, err
		}
		summary.Files++
		summary.Bytes += size
	}
	if err := rows.Err(); err != nil {
		return ManifestSummary{}, err
	}
	return summary, out.Flush()
}

// ManifestLine formats one line the way GNU sha256sum (9.x) does: a name
// holding a backslash, newline or carriage return is escaped and the line
// starts with a backslash. An unescaped trailing CR would be stripped by
// sha256sum -c (macOS "Icon\r" files).
func ManifestLine(digest, path string) string {
	if strings.ContainsAny(path, "\\\n\r") {
		path = strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`).Replace(path)
		return `\` + digest + "  " + path + "\n"
	}
	return digest + "  " + path + "\n"
}

func sha256Hex(hash string) (string, bool) {
	digest, ok := strings.CutPrefix(hash, "sha256:")
	if !ok || len(digest) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}
	return strings.ToLower(digest), true
}

// CreateFileNoReplace writes a new file at path through write. The content goes
// to a temporary file in the same directory, is synced, and only then appears
// at path, so a crash never leaves a partial file there. An existing path is
// never replaced. If write fails, nothing is published.
func CreateFileNoReplace(path string, write func(io.Writer) error) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s already exists; choose a new file", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = write(temp)
	if err = errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return publishNoReplace(temp.Name(), path)
}
