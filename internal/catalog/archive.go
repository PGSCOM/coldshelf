package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ArchiveMember is one file inside an archive (.zip, .tar, .tar.gz) that a
// scan indexed with --index-archives. MemberPath is verbatim from the archive
// and is data only. CRC32 is set for zip members.
type ArchiveMember struct {
	ContainerPath string    `json:"container_path"`
	MemberPath    string    `json:"member_path"`
	Size          int64     `json:"size"`
	ModifiedAt    time.Time `json:"modified_at"`
	CRC32         uint32    `json:"crc32,omitempty"`
}

// ArchiveHit is a member found by SearchArchiveMembers.
type ArchiveHit struct {
	ArchiveMember
	DriveID   string `json:"drive_id"`
	DriveName string `json:"drive_name"`
	Location  string `json:"location"`
}

// AddWithMembers stores an archive file's entry together with its members:
// both sit in the same buffer and commit in the same transaction, so a
// resumed scan that finds the container stored also finds its members.
func (w *SnapshotWriter) AddWithMembers(entry Entry, members []ArchiveMember) error {
	w.mu.Lock()
	w.pendingMembers = append(w.pendingMembers, members...)
	w.mu.Unlock()
	return w.Add(entry)
}

func insertArchiveMembers(ctx context.Context, tx *sql.Tx, snapshotID int64, items []ArchiveMember) error {
	if len(items) == 0 {
		return nil
	}
	statement, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO archive_members
		(snapshot_id, container_path, member_path, size, modified_at, crc32) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return fmt.Errorf("prepare archive members: %w", err)
	}
	defer statement.Close()
	for _, m := range items {
		var modified int64
		if !m.ModifiedAt.IsZero() {
			modified = m.ModifiedAt.Unix()
		}
		if _, err := statement.ExecContext(ctx, snapshotID, m.ContainerPath, m.MemberPath, m.Size, modified, int64(m.CRC32)); err != nil {
			return fmt.Errorf("store member %q of %q: %w", m.MemberPath, m.ContainerPath, err)
		}
	}
	return nil
}

// ListArchiveMembers lists the indexed members of one archive in the drive's
// latest snapshot, in name order.
func (c *Catalog) ListArchiveMembers(ctx context.Context, driveID, container string, limit int) ([]ArchiveMember, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := c.db.QueryContext(ctx, `SELECT m.container_path, m.member_path, m.size, m.modified_at, m.crc32
		FROM archive_members m JOIN drives d ON d.latest_snapshot_id=m.snapshot_id
		WHERE d.id=? AND m.container_path=? ORDER BY m.member_path COLLATE BINARY LIMIT ?`, driveID, container, limit)
	if err != nil {
		return nil, fmt.Errorf("list archive members: %w", err)
	}
	defer rows.Close()
	out := []ArchiveMember{}
	for rows.Next() {
		m, err := scanMember(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanMember(scan func(...any) error, extra ...any) (ArchiveMember, error) {
	var m ArchiveMember
	var modified, crc int64
	if err := scan(append([]any{&m.ContainerPath, &m.MemberPath, &m.Size, &modified, &crc}, extra...)...); err != nil {
		return m, fmt.Errorf("read archive member: %w", err)
	}
	if modified != 0 {
		m.ModifiedAt = time.Unix(modified, 0).UTC()
	}
	m.CRC32 = uint32(crc)
	return m, nil
}

// SearchArchiveMembers is a full-text search over member paths in each
// drive's latest snapshot (an FTS5 index, so millions of members stay fast).
func (c *Catalog) SearchArchiveMembers(ctx context.Context, query, driveID string, limit int) ([]ArchiveHit, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	fts := makeFTSQuery(query)
	if fts == "" {
		return []ArchiveHit{}, nil
	}
	statement := `SELECT m.container_path, m.member_path, m.size, m.modified_at, m.crc32, d.id, d.name, d.location
		FROM archive_members_fts JOIN archive_members m ON m.rowid=archive_members_fts.rowid
		JOIN drives d ON d.latest_snapshot_id=m.snapshot_id
		WHERE archive_members_fts MATCH ?`
	args := []any{fts}
	if driveID != "" {
		statement += ` AND d.id=?`
		args = append(args, driveID)
	}
	rows, err := c.db.QueryContext(ctx, statement+` ORDER BY rank LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("search archive members: %w", err)
	}
	defer rows.Close()
	out := []ArchiveHit{}
	for rows.Next() {
		var h ArchiveHit
		var modified, crc int64
		if err := rows.Scan(&h.ContainerPath, &h.MemberPath, &h.Size, &modified, &crc, &h.DriveID, &h.DriveName, &h.Location); err != nil {
			return nil, fmt.Errorf("read archive hit: %w", err)
		}
		if modified != 0 {
			h.ModifiedAt = time.Unix(modified, 0).UTC()
		}
		h.CRC32 = uint32(crc)
		out = append(out, h)
	}
	return out, rows.Err()
}

// deleteMembersBatched drops a snapshot's members in bounded batches (the
// archive_members_ad trigger removes their FTS rows), like its entries.
func (c *Catalog) deleteMembersBatched(ctx context.Context, where string, args ...any) error {
	for {
		result, err := c.db.ExecContext(ctx, `DELETE FROM archive_members WHERE rowid IN
			(SELECT m.rowid FROM archive_members m WHERE `+where+` LIMIT 5000)`, args...)
		if err != nil {
			return fmt.Errorf("delete archive members: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
	}
}
