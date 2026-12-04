package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/CAOShurong/coldshelf/internal/device"
)

// DriveCapacity is the size of a drive's volume when it was last scanned or
// verified successfully.
type DriveCapacity struct {
	DriveID    string    `json:"drive_id"`
	TotalBytes int64     `json:"total_bytes"`
	FreeBytes  int64     `json:"free_bytes"`
	ObservedAt time.Time `json:"observed_at"`
}

// RecordCapacity stores the volume size read on a drive's mount, replacing
// the previous reading. An empty or inconsistent reading is ignored.
func (c *Catalog) RecordCapacity(ctx context.Context, driveID string, space device.Space) error {
	if space.Total == 0 || space.Free > space.Total || space.Total > math.MaxInt64 {
		return nil
	}
	return c.inTx(ctx, "capacity record", func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_capacity(drive_id, total_bytes, free_bytes, observed_at) VALUES(?,?,?,?)
			ON CONFLICT(drive_id) DO UPDATE SET total_bytes=excluded.total_bytes, free_bytes=excluded.free_bytes, observed_at=excluded.observed_at`,
			driveID, int64(space.Total), int64(space.Free), time.Now().Unix()); err != nil {
			return fmt.Errorf("record capacity: %w", err)
		}
		return nil
	})
}

// DriveCapacities lists every recorded volume size. A drive without one has
// never been scanned or verified by a version that reads it.
func (c *Catalog) DriveCapacities(ctx context.Context) ([]DriveCapacity, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT drive_id, total_bytes, free_bytes, observed_at FROM drive_capacity ORDER BY drive_id`)
	if err != nil {
		return nil, fmt.Errorf("list capacities: %w", err)
	}
	defer rows.Close()
	out := []DriveCapacity{}
	for rows.Next() {
		var item DriveCapacity
		var observed int64
		if err := rows.Scan(&item.DriveID, &item.TotalBytes, &item.FreeBytes, &observed); err != nil {
			return nil, fmt.Errorf("read capacity: %w", err)
		}
		item.ObservedAt = time.Unix(observed, 0).UTC()
		out = append(out, item)
	}
	return out, rows.Err()
}
