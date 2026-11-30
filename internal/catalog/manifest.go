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

// MaxListedUnhashed caps the unhashed paths kept in a ManifestSummary; the
// count is always exact.
const MaxListedUnhashed = 100

type ManifestSummary struct {
	DriveID       string   `json:"drive_id"`
	SnapshotID    int64    `json:"snapshot_id"`
	Files         int64    `json:"files"`
	Bytes         int64    `json:"bytes"`
	Unhashed      int64    `json:"unhashed"`
	UnhashedPaths []string `json:"unhashed_paths"`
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
	summary := ManifestSummary{DriveID: drive.ID, SnapshotID: snapshotID, UnhashedPaths: []string{}}
	rows, err := c.db.QueryContext(ctx, `SELECT path, size, hash FROM entries
		WHERE snapshot_id=? AND kind='file' ORDER BY path COLLATE BINARY`, snapshotID)
	if err != nil {
		return ManifestSummary{}, fmt.Errorf("read manifest entries: %w", err)
	}
	defer rows.Close()
	out := bufio.NewWriter(w)
	for rows.Next() {
		var path, hash string
		var size int64
		if err := rows.Scan(&path, &size, &hash); err != nil {
			return ManifestSummary{}, err
		}
		digest, ok := sha256Hex(hash)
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

// ManifestLine formats one line the way GNU sha256sum does: a name holding a
// backslash or newline is escaped and the line starts with a backslash.
func ManifestLine(digest, path string) string {
	if strings.ContainsAny(path, "\\\n") {
		path = strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(path)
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
