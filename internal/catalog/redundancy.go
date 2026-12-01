package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/device"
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

// ThreeTwoOne counts contents meeting 3-2-1 (copies on at least 3 disks, 2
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

// SharedDisk is a group of drives that recorded the same disk identity (WWN
// or serial): partitions of one disk, a disk reformatted and cataloged
// again, or a USB adapter that reports one serial for every disk. A group
// counts as one copy, never several.
type SharedDisk struct {
	Drives     []DriveRef        `json:"drives"`
	Identities []device.Identity `json:"identities"`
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
	Hash           string         `json:"hash"`
	Size           int64          `json:"size"`
	Copies         int            `json:"copies"`
	VerifiedCopies int            `json:"verified_copies"`
	Locations      []CopyLocation `json:"locations"`
}

// RedundancyReport answers "which data has too few copies". Only contents
// with a full SHA-256 are compared; other files are Unknown, never safe.
// Copies are counted per physical disk (drives sharing a disk identity count
// once); verified copies only on drives whose last complete verification is
// within their cadence.
type RedundancyReport struct {
	MinCopies        int               `json:"min_copies"`
	Drives           int               `json:"drives"`          // non-retired drives with a complete scan
	VerifiedDrives   int               `json:"verified_drives"` // of those, verified within their cadence
	MediaTypes       []string          `json:"media_types"`
	OffsiteDrives    int               `json:"offsite_drives"`
	SharedDisks      []SharedDisk      `json:"shared_disks"`
	Hashed           Totals            `json:"hashed"`
	UnderMin         Totals            `json:"under_min_copies"`
	UnderMinVerified Totals            `json:"under_min_verified_copies"`
	SingleCopy       Totals            `json:"single_copy"`
	NoValidCopy      Totals            `json:"no_valid_copy"` // only on retired drives, or every copy damaged
	ThreeTwoOne      ThreeTwoOne       `json:"three_two_one"`
	Unknown          FileTotals        `json:"unknown"`
	PerDrive         []DriveRedundancy `json:"per_drive"`
	Under            []UnderCopied     `json:"under"` // largest first, up to the limit
}

// RedundancyOptions selects what Redundancy counts and lists.
type RedundancyOptions struct {
	MinCopies int // default 2
	// Limit is how many under-copied contents to list with their locations;
	// 0 lists none (summary only). At most MaxRedundancyLimit.
	Limit int
	// AssumeRetired counts this drive as retired: what retiring it would do.
	AssumeRetired string
	Now           time.Time // for "verified within cadence"; zero means now
}

// Default and maximum length of RedundancyReport.Under.
const (
	DefaultRedundancyLimit = 50
	MaxRedundancyLimit     = 1000
)

// latestJoin makes each drive's latest snapshot the outer loop of the
// aggregation, so it reads only latest entries instead of walking the hash
// index over every historical snapshot. A test swaps it for a plain JOIN to
// prove the results are the same.
var latestJoin = "CROSS JOIN"

// redundancyScope holds what is computed in Go and passed to the SQL: the
// physical unit of each drive and the drives verified within their cadence.
type redundancyScope struct {
	units         map[string]string // drive -> unit, only for drives sharing a disk
	verified      []string
	assumeRetired string
}

// cte names each drive's latest complete snapshot with its policy, physical
// unit and verification state, and the damaged copies: paths that
// verification against that snapshot found not intact, in the latest
// complete run or any newer run. A damaged copy is not a copy, so a later
// clean run (or a rescan) is what clears it.
func (s redundancyScope) cte() (string, []any) {
	args := []any{s.assumeRetired}
	unit := "d.id"
	if len(s.units) > 0 {
		var when strings.Builder
		for _, drive := range slices.Sorted(maps.Keys(s.units)) {
			when.WriteString(" WHEN ? THEN ?")
			args = append(args, drive, s.units[drive])
		}
		unit = "CASE d.id" + when.String() + " ELSE d.id END"
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(s.verified)), ",")
	for _, drive := range s.verified {
		args = append(args, drive)
	}
	return `WITH latest AS (
		SELECT d.id AS drive_id, d.name AS name, d.latest_snapshot_id AS snapshot_id,
			(COALESCE(p.retired_at, 0) <> 0 OR d.id = ?) AS retired, COALESCE(p.media_type, 'hdd') AS media,
			COALESCE(p.site, 'onsite') IN ('offsite', 'remote') AS offsite,
			` + unit + ` AS unit, d.id IN (` + marks + `) AS verified
		FROM drives d LEFT JOIN drive_policies p ON p.drive_id = d.id
		WHERE d.latest_snapshot_id IS NOT NULL
	), bad AS (
		SELECT DISTINCT v.drive_id, r.path FROM verify_runs v
		JOIN latest l ON l.drive_id = v.drive_id AND l.snapshot_id = v.snapshot_id
		JOIN verify_results r ON r.run_id = v.id
		WHERE v.id >= COALESCE((SELECT MAX(c.id) FROM verify_runs c
			WHERE c.drive_id = v.drive_id AND c.snapshot_id = v.snapshot_id AND c.status = 'complete'), 0)
	)`, args
}

// counted is true for a row that is a valid copy.
const counted = `(NOT l.retired AND b.path IS NULL)`

// Redundancy reports how many valid copies each content has across distinct
// physical disks. It reads each drive's latest snapshot in one aggregation (a
// sort over the hashed files), streams the distinct contents and keeps only
// the largest under-copied ones in memory.
func (c *Catalog) Redundancy(ctx context.Context, options RedundancyOptions) (RedundancyReport, error) {
	if options.MinCopies < 1 {
		options.MinCopies = 2
	}
	if options.Limit < 0 || options.Limit > MaxRedundancyLimit {
		return RedundancyReport{}, fmt.Errorf("limit must be from 0 to %d", MaxRedundancyLimit)
	}
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	report := RedundancyReport{MinCopies: options.MinCopies, MediaTypes: []string{}, SharedDisks: []SharedDisk{},
		PerDrive: []DriveRedundancy{}, Under: []UnderCopied{}}
	scope := redundancyScope{assumeRetired: options.AssumeRetired}
	var err error
	if scope.units, report.SharedDisks, err = c.physicalUnits(ctx, options.AssumeRetired); err != nil {
		return RedundancyReport{}, err
	}
	schedules, err := c.DriveSchedules(ctx, options.Now, 0)
	if err != nil {
		return RedundancyReport{}, err
	}
	for _, item := range schedules {
		if verifiedWithinCadence(item, options.Now) {
			scope.verified = append(scope.verified, item.Drive.ID)
		}
	}
	cte, args := scope.cte()
	perDrive := map[string]*DriveRedundancy{}
	if err := c.redundancyDrives(ctx, cte, args, &report, perDrive); err != nil {
		return RedundancyReport{}, err
	}

	rows, err := c.db.QueryContext(ctx, cte+`
		SELECT e.hash, e.size,
			COUNT(DISTINCT CASE WHEN `+counted+` THEN l.unit END),
			COUNT(DISTINCT CASE WHEN `+counted+` AND l.verified THEN l.unit END),
			COUNT(DISTINCT CASE WHEN `+counted+` THEN l.media END),
			MAX(CASE WHEN `+counted+` THEN l.offsite ELSE 0 END),
			COALESCE(MIN(CASE WHEN `+counted+` THEN l.drive_id END), ''),
			SUM(CASE WHEN `+counted+` THEN 1 ELSE 0 END)
		FROM latest l `+latestJoin+` entries e ON e.snapshot_id = l.snapshot_id
		LEFT JOIN bad b ON b.drive_id = l.drive_id AND b.path = e.path
		WHERE e.kind = 'file' AND e.hash LIKE 'sha256:%'
		GROUP BY e.hash, e.size`, args...)
	if err != nil {
		return RedundancyReport{}, fmt.Errorf("count copies: %w", err)
	}
	defer rows.Close()
	var under []UnderCopied
	for rows.Next() {
		var item UnderCopied
		var media, offsite, files int64
		var sole string
		if err := rows.Scan(&item.Hash, &item.Size, &item.Copies, &item.VerifiedCopies, &media, &offsite, &sole, &files); err != nil {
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
		if item.VerifiedCopies < options.MinCopies {
			report.UnderMinVerified.add(files, item.Size)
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
		if item.Copies < options.MinCopies {
			report.UnderMin.add(files, item.Size)
			if options.Limit == 0 {
				continue
			}
			under = append(under, item)
			if len(under) >= 2*options.Limit { // keep memory bounded on millions of contents
				under = largestFirst(under)[:options.Limit]
			}
		}
	}
	if err := rows.Err(); err != nil {
		return RedundancyReport{}, fmt.Errorf("read copies: %w", err)
	}
	rows.Close()
	under = largestFirst(under)
	if len(under) > options.Limit {
		under = under[:options.Limit]
	}
	if report.Under, err = c.copyLocations(ctx, cte, args, under); err != nil {
		return RedundancyReport{}, err
	}
	if err := c.redundancyUnknown(ctx, cte, args, &report, perDrive); err != nil {
		return RedundancyReport{}, err
	}
	return report, nil
}

// verifiedWithinCadence is true for a drive whose last complete verification
// is not due yet and not dated in the future.
func verifiedWithinCadence(item DriveDue, now time.Time) bool {
	return !item.DueAt.IsZero() && item.DueAt.After(now) && !slices.Contains(item.Reasons, DueClockSkew)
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

// physicalUnits groups the non-retired cataloged drives that recorded the
// same WWN or disk serial (transitively). Each drive of a group maps to the
// group's smallest drive ID. A value shared by many drives is never ignored:
// a merge only lowers the copy count, and the groups are reported.
func (c *Catalog) physicalUnits(ctx context.Context, assumeRetired string) (map[string]string, []SharedDisk, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT di.kind, di.value, d.id, d.name FROM device_identities di
		JOIN drives d ON d.id = di.drive_id LEFT JOIN drive_policies p ON p.drive_id = d.id
		WHERE di.kind IN (?, ?) AND d.latest_snapshot_id IS NOT NULL AND COALESCE(p.retired_at, 0) = 0 AND d.id <> ?
		ORDER BY di.kind, di.value, d.id`, device.WWN, device.DiskSerial, assumeRetired)
	if err != nil {
		return nil, nil, fmt.Errorf("read disk identities: %w", err)
	}
	defer rows.Close()
	owners := map[device.Identity][]DriveRef{}
	var order []device.Identity
	names := map[string]string{}
	for rows.Next() {
		var id device.Identity
		var drive DriveRef
		if err := rows.Scan(&id.Kind, &id.Value, &drive.ID, &drive.Name); err != nil {
			return nil, nil, fmt.Errorf("read disk identity: %w", err)
		}
		if len(owners[id]) == 0 {
			order = append(order, id)
		}
		owners[id] = append(owners[id], drive)
		names[drive.ID] = drive.Name
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if p, ok := parent[x]; ok && p != x {
			parent[x] = find(p)
			return parent[x]
		}
		parent[x] = x
		return x
	}
	for _, id := range order {
		for _, drive := range owners[id][1:] {
			a, b := find(owners[id][0].ID), find(drive.ID)
			if a > b {
				a, b = b, a
			}
			parent[b] = a
		}
	}
	units := map[string]string{}
	groups := map[string]*SharedDisk{}
	var roots []string
	for _, id := range order {
		if len(owners[id]) < 2 {
			continue
		}
		root := find(owners[id][0].ID)
		group := groups[root]
		if group == nil {
			group = &SharedDisk{}
			groups[root] = group
			roots = append(roots, root)
		}
		group.Identities = append(group.Identities, id)
		for _, drive := range owners[id] {
			units[drive.ID] = root
		}
	}
	for drive, root := range units {
		groups[root].Drives = append(groups[root].Drives, DriveRef{ID: drive, Name: names[drive]})
	}
	shared := make([]SharedDisk, 0, len(roots))
	slices.Sort(roots)
	for _, root := range roots {
		group := *groups[root]
		slices.SortFunc(group.Drives, func(a, b DriveRef) int { return strings.Compare(a.Name, b.Name) })
		shared = append(shared, group)
	}
	return units, shared, nil
}

// redundancyDrives fills the fleet summary and one PerDrive row per
// non-retired drive with a complete scan, in name order.
func (c *Catalog) redundancyDrives(ctx context.Context, cte string, args []any, report *RedundancyReport, perDrive map[string]*DriveRedundancy) error {
	rows, err := c.db.QueryContext(ctx, cte+`
		SELECT drive_id, name, media, offsite, verified FROM latest WHERE NOT retired ORDER BY name COLLATE NOCASE`, args...)
	if err != nil {
		return fmt.Errorf("list drives for redundancy: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var drive DriveRef
		var media string
		var offsite, verified bool
		if err := rows.Scan(&drive.ID, &drive.Name, &media, &offsite, &verified); err != nil {
			return fmt.Errorf("read drive for redundancy: %w", err)
		}
		report.Drives++
		if verified {
			report.VerifiedDrives++
		}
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
func (c *Catalog) redundancyUnknown(ctx context.Context, cte string, args []any, report *RedundancyReport, perDrive map[string]*DriveRedundancy) error {
	rows, err := c.db.QueryContext(ctx, cte+`
		SELECT l.drive_id, COUNT(*), COALESCE(SUM(e.size), 0)
		FROM latest l `+latestJoin+` entries e ON e.snapshot_id = l.snapshot_id
		WHERE NOT l.retired AND e.kind = 'file' AND e.hash NOT LIKE 'sha256:%'
		GROUP BY l.drive_id`, args...)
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

// copyLocations fills, in one query, every drive whose latest snapshot holds
// each listed content, with one path each (an intact one when there is one).
func (c *Catalog) copyLocations(ctx context.Context, cte string, args []any, items []UnderCopied) ([]UnderCopied, error) {
	out := make([]UnderCopied, len(items))
	if len(items) == 0 {
		return out, nil
	}
	index := map[string]int{}
	values := make([]string, len(items))
	query := slices.Clone(args)
	for i, item := range items {
		item.Locations = []CopyLocation{}
		out[i] = item
		index[fmt.Sprint(item.Hash, ":", item.Size)] = i
		values[i] = "(?, ?)"
		query = append(query, item.Hash, item.Size)
	}
	rows, err := c.db.QueryContext(ctx, cte+`, wanted(hash, size) AS (VALUES `+strings.Join(values, ", ")+`)
		SELECT w.hash, w.size, l.drive_id, l.name, l.retired, MIN(CASE WHEN b.path IS NULL THEN e.path END), MIN(e.path)
		FROM wanted w CROSS JOIN entries e ON e.hash = w.hash AND e.size = w.size AND e.hash <> ''
		JOIN latest l ON l.snapshot_id = e.snapshot_id
		LEFT JOIN bad b ON b.drive_id = l.drive_id AND b.path = e.path
		WHERE e.kind = 'file'
		GROUP BY w.hash, w.size, l.drive_id ORDER BY l.name COLLATE NOCASE`, query...)
	if err != nil {
		return nil, fmt.Errorf("list copies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		var size int64
		var item CopyLocation
		var intact sql.NullString
		if err := rows.Scan(&hash, &size, &item.Drive.ID, &item.Drive.Name, &item.Retired, &intact, &item.Path); err != nil {
			return nil, fmt.Errorf("read copy: %w", err)
		}
		if intact.Valid {
			item.Path = intact.String
		} else {
			item.Damaged = true
		}
		i := index[fmt.Sprint(hash, ":", size)]
		out[i].Locations = append(out[i].Locations, item)
	}
	return out, rows.Err()
}

// RedundancyFingerprint changes whenever anything a redundancy report reads
// changes: latest snapshots, policies, disk identities, verifications, SMART
// reports (they shorten cadences), and the day (cadences are counted in days).
func (c *Catalog) RedundancyFingerprint(ctx context.Context, now time.Time) (string, error) {
	var drives, policies, identities, runs, results, reports sql.NullString
	err := c.db.QueryRowContext(ctx, `SELECT
		(SELECT group_concat(id || ':' || COALESCE(latest_snapshot_id, ''), ',') FROM drives),
		(SELECT group_concat(drive_id || site || media_type || COALESCE(verify_every_days, '') || COALESCE(purchased_on, '') || COALESCE(retired_at, ''), ',') FROM drive_policies),
		(SELECT COUNT(*) || ':' || COALESCE(MAX(last_seen), 0) FROM device_identities),
		(SELECT COUNT(*) || ':' || COALESCE(MAX(id), 0) || ':' || COALESCE(MAX(updated_at), 0) FROM verify_runs),
		(SELECT COUNT(*) FROM verify_results),
		(SELECT COUNT(*) || ':' || COALESCE(MAX(id), 0) FROM smart_reports)`).Scan(&drives, &policies, &identities, &runs, &results, &reports)
	if err != nil {
		return "", fmt.Errorf("fingerprint catalog: %w", err)
	}
	return strings.Join([]string{now.Format(time.DateOnly), drives.String, policies.String, identities.String, runs.String, results.String, reports.String}, "|"), nil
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
