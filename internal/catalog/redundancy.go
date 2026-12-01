package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Totals counts distinct contents (sha256 + size), the non-retired files
// holding them, and their bytes (each content counted once).
type Totals struct {
	Contents int64 `json:"contents"`
	Files    int64 `json:"files"`
	Bytes    int64 `json:"bytes"`
}

func (t *Totals) add(files, size int64) {
	t.Contents++
	t.Files += files
	t.Bytes += size
}

// FileTotals counts files and their bytes.
type FileTotals struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// ThreeTwoOne counts contents meeting 3-2-1 (copies on at least 3 drives, 2
// media types, 1 off-site drive) and each rule on its own.
type ThreeTwoOne struct {
	Met         Totals `json:"met"`
	ThreeDrives int64  `json:"three_drives"`
	TwoMedia    int64  `json:"two_media"`
	Offsite     int64  `json:"offsite"`
}

// DriveRedundancy is one non-retired drive's single point of failure: the
// contents with no other valid copy, and its files without a SHA-256.
type DriveRedundancy struct {
	Drive    DriveRef   `json:"drive"`
	OnlyHere Totals     `json:"only_here"`
	Unknown  FileTotals `json:"unknown"`
}

// CopyLocation is where a content is cataloged. Retired drives and damaged
// copies (found corrupt, modified, missing or unreadable by verification) do
// not count as copies.
type CopyLocation struct {
	Drive   DriveRef `json:"drive"`
	Path    string   `json:"path"`
	Retired bool     `json:"retired,omitempty"`
	Damaged bool     `json:"damaged,omitempty"`
}

// UnderCopied is a content with fewer valid copies than required.
type UnderCopied struct {
	Hash      string         `json:"hash"`
	Size      int64          `json:"size"`
	Copies    int            `json:"copies"`
	Locations []CopyLocation `json:"locations"`
}

// RedundancyReport answers "which data has too few copies". Only contents
// with a full SHA-256 are compared; other files are Unknown, never safe.
type RedundancyReport struct {
	MinCopies     int               `json:"min_copies"`
	Drives        int               `json:"drives"` // non-retired drives with a complete scan
	MediaTypes    []string          `json:"media_types"`
	OffsiteDrives int               `json:"offsite_drives"`
	Hashed        Totals            `json:"hashed"`
	UnderMin      Totals            `json:"under_min_copies"`
	SingleCopy    Totals            `json:"single_copy"`
	NoValidCopy   Totals            `json:"no_valid_copy"` // only on retired drives, or every copy damaged
	ThreeTwoOne   ThreeTwoOne       `json:"three_two_one"`
	Unknown       FileTotals        `json:"unknown"`
	PerDrive      []DriveRedundancy `json:"per_drive"`
	Under         []UnderCopied     `json:"under"` // largest first, up to the limit
}

// Default and maximum length of RedundancyReport.Under.
const (
	DefaultRedundancyLimit = 50
	MaxRedundancyLimit     = 10000
)

// redundancyCTE names each drive's latest complete snapshot with its policy,
// and the damaged copies: paths that verification against that snapshot found
// not intact, in the latest complete run or any newer run. A damaged copy is
// not a copy, so a later clean run (or a rescan) is what clears it.
const redundancyCTE = `WITH latest AS (
		SELECT d.id AS drive_id, d.name AS name, d.latest_snapshot_id AS snapshot_id,
			COALESCE(p.retired_at, 0) <> 0 AS retired, COALESCE(p.media_type, 'hdd') AS media,
			COALESCE(p.site, 'onsite') IN ('offsite', 'remote') AS offsite
		FROM drives d LEFT JOIN drive_policies p ON p.drive_id = d.id
		WHERE d.latest_snapshot_id IS NOT NULL
	), bad AS (
		SELECT DISTINCT v.drive_id, r.path FROM verify_runs v
		JOIN latest l ON l.drive_id = v.drive_id AND l.snapshot_id = v.snapshot_id
		JOIN verify_results r ON r.run_id = v.id
		WHERE v.id >= COALESCE((SELECT MAX(c.id) FROM verify_runs c
			WHERE c.drive_id = v.drive_id AND c.snapshot_id = v.snapshot_id AND c.status = 'complete'), 0)
	)`

// counted is true for a row that is a valid copy.
const counted = `(NOT l.retired AND b.path IS NULL)`

// Redundancy reports how many valid copies each content has across distinct
// drives. Two copies on one drive count once. It reads each drive's latest
// snapshot in one aggregation (a sort over the hashed files), streams the
// distinct contents and keeps only the largest under-copied ones in memory.
func (c *Catalog) Redundancy(ctx context.Context, minCopies, limit int) (RedundancyReport, error) {
	if minCopies < 1 {
		minCopies = 2
	}
	if limit <= 0 || limit > MaxRedundancyLimit {
		limit = DefaultRedundancyLimit
	}
	report := RedundancyReport{MinCopies: minCopies, MediaTypes: []string{}, PerDrive: []DriveRedundancy{}, Under: []UnderCopied{}}
	perDrive := map[string]*DriveRedundancy{}
	if err := c.redundancyDrives(ctx, &report, perDrive); err != nil {
		return RedundancyReport{}, err
	}

	rows, err := c.db.QueryContext(ctx, redundancyCTE+`
		SELECT e.hash, e.size,
			COUNT(DISTINCT CASE WHEN `+counted+` THEN l.drive_id END),
			COUNT(DISTINCT CASE WHEN `+counted+` THEN l.media END),
			MAX(CASE WHEN `+counted+` THEN l.offsite ELSE 0 END),
			COALESCE(MIN(CASE WHEN `+counted+` THEN l.drive_id END), ''),
			SUM(CASE WHEN `+counted+` THEN 1 ELSE 0 END)
		FROM latest l JOIN entries e ON e.snapshot_id = l.snapshot_id
		LEFT JOIN bad b ON b.drive_id = l.drive_id AND b.path = e.path
		WHERE e.kind = 'file' AND e.hash <> '' AND e.hash LIKE 'sha256:%'
		GROUP BY e.hash, e.size`)
	if err != nil {
		return RedundancyReport{}, fmt.Errorf("count copies: %w", err)
	}
	defer rows.Close()
	var under []UnderCopied
	for rows.Next() {
		var item UnderCopied
		var media, offsite, files int64
		var sole string
		if err := rows.Scan(&item.Hash, &item.Size, &item.Copies, &media, &offsite, &sole, &files); err != nil {
			return RedundancyReport{}, fmt.Errorf("read copies: %w", err)
		}
		report.Hashed.add(files, item.Size)
		switch item.Copies {
		case 0:
			report.NoValidCopy.add(files, item.Size)
		case 1:
			report.SingleCopy.add(files, item.Size)
			if drive := perDrive[sole]; drive != nil {
				drive.OnlyHere.add(files, item.Size)
			}
		}
		if item.Copies >= 3 {
			report.ThreeTwoOne.ThreeDrives++
		}
		if media >= 2 {
			report.ThreeTwoOne.TwoMedia++
		}
		if offsite > 0 {
			report.ThreeTwoOne.Offsite++
		}
		if item.Copies >= 3 && media >= 2 && offsite > 0 {
			report.ThreeTwoOne.Met.add(files, item.Size)
		}
		if item.Copies < minCopies {
			report.UnderMin.add(files, item.Size)
			under = append(under, item)
			if len(under) >= 2*limit { // keep memory bounded on millions of contents
				under = largestFirst(under)[:limit]
			}
		}
	}
	if err := rows.Err(); err != nil {
		return RedundancyReport{}, fmt.Errorf("read copies: %w", err)
	}
	rows.Close()
	under = largestFirst(under)
	if len(under) > limit {
		under = under[:limit]
	}
	for _, item := range under {
		if item.Locations, err = c.copyLocations(ctx, item.Hash, item.Size); err != nil {
			return RedundancyReport{}, err
		}
		report.Under = append(report.Under, item)
	}
	if err := c.redundancyUnknown(ctx, &report, perDrive); err != nil {
		return RedundancyReport{}, err
	}
	return report, nil
}

// largestFirst sorts by size, largest first, then by hash for a stable order.
func largestFirst(items []UnderCopied) []UnderCopied {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Size != items[j].Size {
			return items[i].Size > items[j].Size
		}
		return items[i].Hash < items[j].Hash
	})
	return items
}

// redundancyDrives fills the fleet summary and one PerDrive row per
// non-retired drive with a complete scan, in name order.
func (c *Catalog) redundancyDrives(ctx context.Context, report *RedundancyReport, perDrive map[string]*DriveRedundancy) error {
	rows, err := c.db.QueryContext(ctx, redundancyCTE+`
		SELECT drive_id, name, media, offsite FROM latest WHERE NOT retired ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return fmt.Errorf("list drives for redundancy: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var drive DriveRef
		var media string
		var offsite bool
		if err := rows.Scan(&drive.ID, &drive.Name, &media, &offsite); err != nil {
			return fmt.Errorf("read drive for redundancy: %w", err)
		}
		report.Drives++
		if offsite {
			report.OffsiteDrives++
		}
		if !slices.Contains(report.MediaTypes, media) {
			report.MediaTypes = append(report.MediaTypes, media)
		}
		report.PerDrive = append(report.PerDrive, DriveRedundancy{Drive: drive})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range report.PerDrive {
		perDrive[report.PerDrive[i].Drive.ID] = &report.PerDrive[i]
	}
	slices.Sort(report.MediaTypes)
	return nil
}

// redundancyUnknown counts files without a full SHA-256 on non-retired drives:
// their redundancy cannot be known.
func (c *Catalog) redundancyUnknown(ctx context.Context, report *RedundancyReport, perDrive map[string]*DriveRedundancy) error {
	rows, err := c.db.QueryContext(ctx, redundancyCTE+`
		SELECT l.drive_id, COUNT(*), COALESCE(SUM(e.size), 0)
		FROM latest l JOIN entries e ON e.snapshot_id = l.snapshot_id
		WHERE NOT l.retired AND e.kind = 'file' AND e.hash NOT LIKE 'sha256:%'
		GROUP BY l.drive_id`)
	if err != nil {
		return fmt.Errorf("count unhashed files: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var driveID string
		var totals FileTotals
		if err := rows.Scan(&driveID, &totals.Files, &totals.Bytes); err != nil {
			return fmt.Errorf("read unhashed files: %w", err)
		}
		report.Unknown.Files += totals.Files
		report.Unknown.Bytes += totals.Bytes
		if drive := perDrive[driveID]; drive != nil {
			drive.Unknown = totals
		}
	}
	return rows.Err()
}

// copyLocations lists every drive whose latest snapshot holds a content, with
// one path each (an intact one when there is one).
func (c *Catalog) copyLocations(ctx context.Context, hash string, size int64) ([]CopyLocation, error) {
	rows, err := c.db.QueryContext(ctx, redundancyCTE+`
		SELECT l.drive_id, l.name, l.retired, MIN(CASE WHEN b.path IS NULL THEN e.path END), MIN(e.path)
		FROM latest l JOIN entries e ON e.snapshot_id = l.snapshot_id
		LEFT JOIN bad b ON b.drive_id = l.drive_id AND b.path = e.path
		WHERE e.hash = ? AND e.hash <> '' AND e.size = ? AND e.kind = 'file'
		GROUP BY l.drive_id ORDER BY l.name COLLATE NOCASE`, hash, size)
	if err != nil {
		return nil, fmt.Errorf("list copies: %w", err)
	}
	defer rows.Close()
	out := []CopyLocation{}
	for rows.Next() {
		var item CopyLocation
		var intact sql.NullString
		if err := rows.Scan(&item.Drive.ID, &item.Drive.Name, &item.Retired, &intact, &item.Path); err != nil {
			return nil, fmt.Errorf("read copy: %w", err)
		}
		if intact.Valid {
			item.Path = intact.String
		} else {
			item.Damaged = true
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// DriveNames joins location drive names for display.
func (u UnderCopied) DriveNames() string {
	names := make([]string, 0, len(u.Locations))
	for _, location := range u.Locations {
		name := location.Drive.Name
		switch {
		case location.Retired:
			name += " (retired)"
		case location.Damaged:
			name += " (damaged)"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}
