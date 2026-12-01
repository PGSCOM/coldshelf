package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"
)

// legacyExportJSON is the pre-streaming ExportJSON, kept verbatim as the
// reference the streaming version must match byte for byte.
func (c *Catalog) legacyExportJSON(ctx context.Context, w io.Writer) error {
	drives, err := c.ListDrives(ctx)
	if err != nil {
		return err
	}
	export := struct {
		Version    int           `json:"version"`
		ExportedAt time.Time     `json:"exported_at"`
		Drives     []exportDrive `json:"drives"`
	}{Version: exportFormatVersion, ExportedAt: exportNow().UTC(), Drives: []exportDrive{}}
	for _, drive := range drives {
		item := exportDrive{Drive: drive, Entries: []Entry{}}
		item.Snapshots, err = c.ListSnapshots(ctx, drive.ID)
		if err != nil {
			return err
		}
		if drive.LatestSnapshotID != nil {
			rows, err := c.db.QueryContext(ctx, `SELECT id, snapshot_id, path, parent_path, name, extension,
				kind, size, modified_at, hash, hidden FROM entries WHERE snapshot_id=? ORDER BY path`, *drive.LatestSnapshotID)
			if err != nil {
				return err
			}
			for rows.Next() {
				e, err := scanEntry(rows)
				if err != nil {
					rows.Close()
					return err
				}
				item.Entries = append(item.Entries, e)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		export.Drives = append(export.Drives, item)
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(export)
}

func assertExportMatchesLegacy(t *testing.T, c *Catalog) []byte {
	t.Helper()
	var got, want bytes.Buffer
	if err := c.ExportJSON(context.Background(), &got); err != nil {
		t.Fatal(err)
	}
	if err := c.legacyExportJSON(context.Background(), &want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("streaming export differs from legacy export\n--- got ---\n%s\n--- want ---\n%s", got.String(), want.String())
	}
	return got.Bytes()
}

// Not parallel: it pins the package-level clock.
func TestExportJSONStreamingMatchesLegacy(t *testing.T) {
	previous := exportNow
	exportNow = func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 123, time.FixedZone("x", 3600)) }
	defer func() { exportNow = previous }()
	ctx := context.Background()
	c, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Empty catalog.
	assertExportMatchesLegacy(t, c)

	// A drive with no snapshots, one whose only scan failed, and one with
	// entries whose strings exercise HTML and Unicode escaping.
	if _, err := c.CreateDrive(ctx, NewDrive{Name: "Empty <drive>", Location: "shelf & co", Tags: []string{"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	failed, err := c.CreateDrive(ctx, NewDrive{Name: "Failed"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(ctx, failed.ID, "/mnt/f", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Fail(errors.New("drive unplugged")); err != nil {
		t.Fatal(err)
	}
	full, err := c.CreateDrive(ctx, NewDrive{Name: "Full", Notes: "line\nnext   \"quoted\""})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		writer, err := c.StartSnapshot(ctx, full.ID, "/mnt/full", "full")
		if err != nil {
			t.Fatal(err)
		}
		entries := []Entry{
			{Path: "dir", Name: "dir", Kind: "directory"},
			{Path: "dir/<b>&amp;.txt", ParentPath: "dir", Name: "<b>&amp;.txt", Extension: "txt", Kind: "file", Size: 3, ModifiedAt: time.Unix(1700000000, 0), Hash: "sha256:" + fmt.Sprint(round)},
			{Path: "dir/ñandú \\ back", ParentPath: "dir", Name: "ñandú \\ back", Kind: "file", Size: 0},
			{Path: "link", Name: "link", Kind: "symlink"},
			{Path: ".hidden", Name: ".hidden", Kind: "file", Hidden: true, Hash: "quick:abc"},
		}
		for _, entry := range entries {
			if err := writer.Add(entry); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := writer.Complete(); err != nil {
			t.Fatal(err)
		}
	}
	out := assertExportMatchesLegacy(t, c)
	var decoded struct {
		Drives []exportDrive `json:"drives"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil || len(decoded.Drives) != 3 || len(decoded.Drives[2].Entries) != 5 {
		t.Fatalf("export does not decode as expected: %v %+v", err, decoded)
	}
}

func TestExportJSONStopsOnCancelledContext(t *testing.T) {
	t.Parallel()
	c, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.CreateDrive(context.Background(), NewDrive{Name: "A"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.ExportJSON(ctx, io.Discard); err == nil {
		t.Fatal("export with a cancelled context succeeded")
	}
}
