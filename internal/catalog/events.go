package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Drive event kinds (drive_events.kind).
const (
	EventConnected = "connected"
	EventScanned   = "scanned"
	EventVerified  = "verified"
	EventSmart     = "smart"
	EventRestored  = "restored"
	EventRetired   = "retired"
	EventNote      = "note"
)

// DriveEvent is one entry of a drive's history. Detail is the stored JSON
// object; Summary is its one-line human description.
type DriveEvent struct {
	ID      int64           `json:"id"`
	DriveID string          `json:"drive_id"`
	Kind    string          `json:"kind"`
	At      time.Time       `json:"at"`
	Summary string          `json:"summary"`
	Detail  json.RawMessage `json:"detail"`
}

func insertDriveEvent(ctx context.Context, tx *sql.Tx, driveID, kind, summary string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["summary"] = summary
	encoded, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("encode %s event: %w", kind, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_events(drive_id, kind, at, detail) VALUES(?,?,?,?)`,
		driveID, kind, time.Now().Unix(), string(encoded)); err != nil {
		return fmt.Errorf("record %s event: %w", kind, err)
	}
	return nil
}

// RecordDriveEvent adds an event to a drive's history in its own short
// transaction. Events that belong to a state change (a completed scan, a
// finished verification) are written in that change's transaction instead.
func (c *Catalog) RecordDriveEvent(ctx context.Context, driveID, kind, summary string, detail map[string]any) error {
	return c.inTx(ctx, "drive event", func(ctx context.Context, tx *sql.Tx) error {
		return insertDriveEvent(ctx, tx, driveID, kind, summary, detail)
	})
}

// DriveEvents lists a drive's most recent events, newest first.
func (c *Catalog) DriveEvents(ctx context.Context, driveID string, limit int) ([]DriveEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := c.db.QueryContext(ctx, `SELECT id, drive_id, kind, at, COALESCE(json_extract(detail, '$.summary'), ''), detail
		FROM drive_events WHERE drive_id=? ORDER BY id DESC LIMIT ?`, driveID, limit)
	if err != nil {
		return nil, fmt.Errorf("list drive events: %w", err)
	}
	defer rows.Close()
	out := []DriveEvent{}
	for rows.Next() {
		var event DriveEvent
		var at int64
		var detail string
		if err := rows.Scan(&event.ID, &event.DriveID, &event.Kind, &at, &event.Summary, &detail); err != nil {
			return nil, fmt.Errorf("read drive event: %w", err)
		}
		event.At, event.Detail = time.Unix(at, 0).UTC(), json.RawMessage(detail)
		out = append(out, event)
	}
	return out, rows.Err()
}
