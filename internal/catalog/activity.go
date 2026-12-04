package catalog

import (
	"context"
	"fmt"
	"time"
)

// SpaceBucket is the files of the latest snapshots whose modification time
// falls in one day, month or year (Start, in the local calendar).
type SpaceBucket struct {
	Start string `json:"start"` // 2006-01-02, 2006-01 or 2006
	Files int64  `json:"files"`
	Bytes int64  `json:"bytes"`
}

// SpacePeriods are the periods SpaceOverTime accepts.
var SpacePeriods = []string{"7d", "15d", "30d", "60d", "12m", "all"}

// SpaceOverTime groups the files of every drive's latest snapshot by
// modification time: one bucket per day for "7d" to "60d", per month for
// "12m", per year for "all", oldest first, with empty buckets included.
// Days follow now's zone at now's UTC offset. Files without a modification
// time, or dated after now, are left out.
func (c *Catalog) SpaceOverTime(ctx context.Context, period string, now time.Time) ([]SpaceBucket, error) {
	_, offset := now.Zone()
	var layout, key string
	var from time.Time
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch period {
	case "7d", "15d", "30d", "60d":
		var days int
		fmt.Sscanf(period, "%dd", &days)
		layout, key, from = "2006-01-02", "%Y-%m-%d", today.AddDate(0, 0, 1-days)
	case "12m":
		layout, key, from = "2006-01", "%Y-%m", time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -11, 0)
	case "all":
		layout, key = "2006", "%Y"
	default:
		return nil, fmt.Errorf("unknown period %q: use one of %v", period, SpacePeriods)
	}
	lower := int64(1) // 0 means "no modification time"
	if !from.IsZero() {
		lower = from.Unix()
	}
	rows, err := c.db.QueryContext(ctx, `SELECT strftime(?, e.modified_at + ?, 'unixepoch'), COUNT(*), COALESCE(SUM(e.size), 0)
		FROM entries e JOIN drives d ON d.latest_snapshot_id=e.snapshot_id
		WHERE e.kind='file' AND e.modified_at >= ? AND e.modified_at <= ?
		GROUP BY 1`, key, offset, lower, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("space over time: %w", err)
	}
	defer rows.Close()
	found := map[string]SpaceBucket{}
	first := ""
	for rows.Next() {
		var item SpaceBucket
		if err := rows.Scan(&item.Start, &item.Files, &item.Bytes); err != nil {
			return nil, fmt.Errorf("read space bucket: %w", err)
		}
		found[item.Start] = item
		if first == "" || item.Start < first {
			first = item.Start
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if from.IsZero() { // "all": from the oldest year that has files
		if first == "" {
			return []SpaceBucket{}, nil
		}
		from, _ = time.ParseInLocation(layout, first, now.Location())
	}
	out := []SpaceBucket{}
	for at := from; !at.After(now); {
		start := at.Format(layout)
		bucket := found[start]
		bucket.Start = start
		out = append(out, bucket)
		switch layout {
		case "2006-01-02":
			at = at.AddDate(0, 0, 1)
		case "2006-01":
			at = at.AddDate(0, 1, 0)
		default:
			at = at.AddDate(1, 0, 0)
		}
	}
	return out, nil
}
