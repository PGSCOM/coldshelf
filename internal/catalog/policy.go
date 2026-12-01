package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// Verification cadence. A drive's own verify_every_days wins; otherwise a
// drive bought more than AgedDriveYears ago is verified every
// AgedVerifyEveryDays, and any other drive every DefaultVerifyEveryDays.
const (
	DefaultVerifyEveryDays = 365
	AgedVerifyEveryDays    = 180
	AgedDriveYears         = 5
	MaxVerifyEveryDays     = 3650
)

// Allowed policy values, mirrored by the CHECK constraints of drive_policies.
var (
	PolicySites      = []string{"onsite", "offsite", "remote"}
	PolicyMediaTypes = []string{"hdd", "ssd", "lto", "optical", "nas", "cloud", "other"}
)

// DrivePolicy is where a drive lives, what it is, how often it is verified and
// whether it is retired. A drive without a stored policy has the defaults.
type DrivePolicy struct {
	Site            string    `json:"site"`
	MediaType       string    `json:"media_type"`
	VerifyEveryDays *int      `json:"verify_every_days"` // nil: the global cadence
	PurchasedOn     string    `json:"purchased_on,omitempty"`
	RetiredAt       time.Time `json:"retired_at,omitzero"`
}

// Retired drives no longer count as copies and are never due.
func (p DrivePolicy) Retired() bool { return !p.RetiredAt.IsZero() }

// Offsite reports whether the drive counts as the off-site copy of 3-2-1:
// site offsite or remote.
func (p DrivePolicy) Offsite() bool { return p.Site == "offsite" || p.Site == "remote" }

// PolicyPatch changes only the fields that are set. VerifyEveryDays 0 resets
// the cadence to the global one; Retired true keeps an earlier retirement date.
type PolicyPatch struct {
	Site            *string
	MediaType       *string
	VerifyEveryDays *int
	PurchasedOn     *string
	Retired         *bool
	// ReplacedBy names the drive that holds the retired drive's contents;
	// it is recorded in the retired event.
	ReplacedBy *Replacement
}

// Replacement is the migration a retirement rests on: the new drive and the
// two latest snapshots the migration check compared. The retirement is
// refused when either drive was rescanned since.
type Replacement struct {
	Drive       DriveRef
	OldSnapshot int64
	NewSnapshot int64
}

// ErrMigrationStale refuses a retirement whose migration check no longer
// describes the latest snapshots.
var ErrMigrationStale = errors.New("a drive was rescanned since the migration check; run it again")

const policyColumns = `COALESCE(p.site,'onsite'), COALESCE(p.media_type,'hdd'), p.verify_every_days,
	COALESCE(p.purchased_on,''), COALESCE(p.retired_at,0)`

// policyRow receives the policyColumns of one row.
type policyRow struct {
	site, media, purchased string
	every                  sql.NullInt64
	retired                int64
}

func (r *policyRow) targets() []any {
	return []any{&r.site, &r.media, &r.every, &r.purchased, &r.retired}
}

func (r policyRow) policy() DrivePolicy {
	policy := DrivePolicy{Site: r.site, MediaType: r.media, PurchasedOn: r.purchased}
	if r.every.Valid {
		days := int(r.every.Int64)
		policy.VerifyEveryDays = &days
	}
	if r.retired > 0 {
		policy.RetiredAt = time.Unix(r.retired, 0).UTC()
	}
	return policy
}

// GetDrivePolicy returns a drive's policy, or the defaults if none is stored.
func (c *Catalog) GetDrivePolicy(ctx context.Context, driveID string) (DrivePolicy, error) {
	return getDrivePolicy(ctx, c.db.QueryRowContext, driveID)
}

func getDrivePolicy(ctx context.Context, queryRow func(context.Context, string, ...any) *sql.Row, driveID string) (DrivePolicy, error) {
	var row policyRow
	err := queryRow(ctx, `SELECT `+policyColumns+` FROM drives d
		LEFT JOIN drive_policies p ON p.drive_id=d.id WHERE d.id=?`, driveID).Scan(row.targets()...)
	if errors.Is(err, sql.ErrNoRows) {
		return DrivePolicy{}, fmt.Errorf("drive %q not found", driveID)
	}
	if err != nil {
		return DrivePolicy{}, fmt.Errorf("read drive policy: %w", err)
	}
	return row.policy(), nil
}

// Validate checks a patch before anything is written.
func (patch PolicyPatch) Validate(now time.Time) error {
	if patch.Site != nil && !slices.Contains(PolicySites, *patch.Site) {
		return fmt.Errorf("site must be one of %v, got %q", PolicySites, *patch.Site)
	}
	if patch.MediaType != nil && !slices.Contains(PolicyMediaTypes, *patch.MediaType) {
		return fmt.Errorf("media must be one of %v, got %q", PolicyMediaTypes, *patch.MediaType)
	}
	if patch.VerifyEveryDays != nil && (*patch.VerifyEveryDays < 0 || *patch.VerifyEveryDays > MaxVerifyEveryDays) {
		return fmt.Errorf("verify-every-days must be from 1 to %d, or default", MaxVerifyEveryDays)
	}
	if patch.PurchasedOn != nil {
		day, err := time.Parse(time.DateOnly, *patch.PurchasedOn)
		if err != nil {
			return fmt.Errorf("purchase date must be YYYY-MM-DD, got %q", *patch.PurchasedOn)
		}
		if day.After(now) {
			return fmt.Errorf("purchase date %s is in the future", *patch.PurchasedOn)
		}
	}
	return nil
}

// SetDrivePolicy applies a patch, creating the drive's policy row if needed.
func (c *Catalog) SetDrivePolicy(ctx context.Context, driveID string, patch PolicyPatch) (DrivePolicy, error) {
	now := time.Now()
	if err := patch.Validate(now); err != nil {
		return DrivePolicy{}, err
	}
	err := c.inTx(ctx, "policy update", func(ctx context.Context, tx *sql.Tx) error {
		policy, err := getDrivePolicy(ctx, tx.QueryRowContext, driveID)
		if err != nil {
			return err
		}
		if patch.Site != nil {
			policy.Site = *patch.Site
		}
		if patch.MediaType != nil {
			policy.MediaType = *patch.MediaType
		}
		if patch.VerifyEveryDays != nil {
			policy.VerifyEveryDays = patch.VerifyEveryDays
			if *patch.VerifyEveryDays == 0 {
				policy.VerifyEveryDays = nil
			}
		}
		if patch.PurchasedOn != nil {
			policy.PurchasedOn = *patch.PurchasedOn
		}
		wasRetired := policy.Retired()
		if r := patch.ReplacedBy; r != nil {
			var oldLatest, newLatest sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT latest_snapshot_id FROM drives WHERE id=?), (SELECT latest_snapshot_id FROM drives WHERE id=?)`,
				driveID, r.Drive.ID).Scan(&oldLatest, &newLatest); err != nil {
				return fmt.Errorf("read latest snapshots: %w", err)
			}
			if oldLatest.Int64 != r.OldSnapshot || newLatest.Int64 != r.NewSnapshot {
				return ErrMigrationStale
			}
		}
		switch {
		case patch.Retired == nil:
		case !*patch.Retired:
			policy.RetiredAt = time.Time{}
		case !policy.Retired():
			policy.RetiredAt = now
		}
		var every, purchased, retired any
		if policy.VerifyEveryDays != nil {
			every = *policy.VerifyEveryDays
		}
		if policy.PurchasedOn != "" {
			purchased = policy.PurchasedOn
		}
		if policy.Retired() {
			retired = policy.RetiredAt.Unix()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_policies(drive_id, site, media_type, verify_every_days, purchased_on, retired_at)
			VALUES(?,?,?,?,?,?) ON CONFLICT(drive_id) DO UPDATE SET site=excluded.site, media_type=excluded.media_type,
			verify_every_days=excluded.verify_every_days, purchased_on=excluded.purchased_on, retired_at=excluded.retired_at`,
			driveID, policy.Site, policy.MediaType, every, purchased, retired); err != nil {
			return fmt.Errorf("store drive policy: %w", err)
		}
		switch {
		case policy.Retired() && !wasRetired && patch.ReplacedBy != nil:
			return insertDriveEvent(ctx, tx, driveID, EventRetired, "Retired: replaced by "+patch.ReplacedBy.Drive.Name+"; no longer counts as a copy",
				map[string]any{"replaced_by": patch.ReplacedBy.Drive.ID, "replaced_by_name": patch.ReplacedBy.Drive.Name,
					"old_snapshot": patch.ReplacedBy.OldSnapshot, "new_snapshot": patch.ReplacedBy.NewSnapshot})
		case policy.Retired() && !wasRetired:
			return insertDriveEvent(ctx, tx, driveID, EventRetired, "Retired: no longer counts as a copy", nil)
		case wasRetired && !policy.Retired():
			return insertDriveEvent(ctx, tx, driveID, EventNote, "Unretired: counts as a copy again", nil)
		}
		return nil
	})
	if err != nil {
		return DrivePolicy{}, err
	}
	return c.GetDrivePolicy(ctx, driveID)
}

// Reasons a drive is due for verification.
const (
	DueNeverVerified = "never_verified" // no complete verification yet
	DueOverdue       = "overdue"        // the cadence has passed since the last complete one
	DueSoon          = "due_soon"       // the cadence passes within the requested window
	DueUnfinished    = "unfinished"     // the latest run is running or interrupted
	DueFailed        = "failed"         // the latest run failed (for example, the drive was unplugged)
	DueProblems      = "problems"       // the last complete run found corrupt, modified, missing or unreadable files
	DueClockSkew     = "clock_skew"     // the last complete run is dated in the future: its date cannot be trusted
)

// ClockSkewTolerance is how far in the future a completion date may be before
// the schedule stops trusting it.
const ClockSkewTolerance = 24 * time.Hour

// Cadence sources.
const (
	CadenceDrive   = "drive"   // set for this drive
	CadenceAged    = "aged"    // bought more than AgedDriveYears ago
	CadenceSmart   = "smart"   // the latest SMART report has warnings
	CadenceDefault = "default" // global default
	// CadenceBadDate: purchased_on is not a YYYY-MM-DD date (written outside
	// the CLI); the drive is treated as old, the safe direction.
	CadenceBadDate = "invalid_purchase_date"
)

// DriveDue is a drive's verification schedule. DueAt is zero when the drive
// was never verified completely. Reasons is empty when nothing is due, and
// always empty for a retired drive.
type DriveDue struct {
	Drive          DriveRef    `json:"drive"`
	Location       string      `json:"location,omitempty"`
	Policy         DrivePolicy `json:"policy"`
	CadenceDays    int         `json:"cadence_days"`
	CadenceSource  string      `json:"cadence_source"`
	LastVerifiedAt time.Time   `json:"last_verified_at,omitzero"`
	DueAt          time.Time   `json:"due_at,omitzero"`
	LatestRun      *VerifyRun  `json:"latest_run,omitempty"`
	LastProblems   int64       `json:"last_complete_problems"`
	Reasons        []string    `json:"reasons"`
}

// VerifyCadence returns the verification interval of a policy at now and
// where it comes from. SMART warnings shorten it to AgedVerifyEveryDays even
// over a longer per-drive setting: a drive showing wear is checked sooner.
func VerifyCadence(policy DrivePolicy, smartWarnings bool, now time.Time) (int, string) {
	if policy.VerifyEveryDays != nil && (!smartWarnings || *policy.VerifyEveryDays <= AgedVerifyEveryDays) {
		return *policy.VerifyEveryDays, CadenceDrive
	}
	if smartWarnings {
		return AgedVerifyEveryDays, CadenceSmart
	}
	if policy.PurchasedOn == "" {
		return DefaultVerifyEveryDays, CadenceDefault
	}
	day, err := time.Parse(time.DateOnly, policy.PurchasedOn)
	switch {
	case err != nil:
		return AgedVerifyEveryDays, CadenceBadDate
	case day.AddDate(AgedDriveYears, 0, 0).Before(now):
		return AgedVerifyEveryDays, CadenceAged
	}
	return DefaultVerifyEveryDays, CadenceDefault
}

// DriveSchedules returns every drive's verification schedule at now, with the
// reasons it is due within the next withinDays days.
func (c *Catalog) DriveSchedules(ctx context.Context, now time.Time, withinDays int) ([]DriveDue, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT d.id, d.name, d.location,
			(SELECT MAX(id) FROM verify_runs v WHERE v.drive_id=d.id),
			(SELECT MAX(id) FROM verify_runs v WHERE v.drive_id=d.id AND v.status='complete'), `+policyColumns+`
		FROM drives d LEFT JOIN drive_policies p ON p.drive_id=d.id ORDER BY d.name COLLATE NOCASE`)
	if err != nil {
		return nil, fmt.Errorf("list drive schedules: %w", err)
	}
	type pending struct {
		item             DriveDue
		latest, complete sql.NullInt64
	}
	var found []pending
	for rows.Next() {
		var f pending
		var policy policyRow
		if err := rows.Scan(append([]any{&f.item.Drive.ID, &f.item.Drive.Name, &f.item.Location, &f.latest, &f.complete},
			policy.targets()...)...); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read drive schedule: %w", err)
		}
		f.item.Policy = policy.policy()
		found = append(found, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := make([]DriveDue, 0, len(found))
	for _, f := range found {
		item := f.item
		warnings, err := c.LatestSmartWarnings(ctx, item.Drive.ID)
		if err != nil {
			return nil, err
		}
		item.CadenceDays, item.CadenceSource = VerifyCadence(item.Policy, len(warnings) > 0, now)
		if f.latest.Valid {
			run, err := c.GetVerifyRun(ctx, f.latest.Int64)
			if err != nil {
				return nil, err
			}
			item.LatestRun = &run
		}
		if f.complete.Valid {
			run, err := c.GetVerifyRun(ctx, f.complete.Int64)
			if err != nil {
				return nil, err
			}
			item.LastVerifiedAt = run.CompletedAt
			item.LastProblems = run.Problems()
			item.DueAt = run.CompletedAt.AddDate(0, 0, item.CadenceDays)
		}
		item.Reasons = dueReasons(item, now, withinDays)
		out = append(out, item)
	}
	return out, nil
}

func dueReasons(item DriveDue, now time.Time, withinDays int) []string {
	reasons := []string{}
	if item.Policy.Retired() {
		return reasons
	}
	switch {
	case item.DueAt.IsZero():
		reasons = append(reasons, DueNeverVerified)
	case item.LastVerifiedAt.After(now.Add(ClockSkewTolerance)):
		reasons = append(reasons, DueClockSkew)
	case !item.DueAt.After(now):
		reasons = append(reasons, DueOverdue)
	case withinDays > 0 && !item.DueAt.After(now.AddDate(0, 0, withinDays)):
		reasons = append(reasons, DueSoon)
	}
	if item.LatestRun != nil {
		switch item.LatestRun.Status {
		case "running", "interrupted":
			reasons = append(reasons, DueUnfinished)
		case "failed":
			reasons = append(reasons, DueFailed)
		}
	}
	if item.LastProblems > 0 {
		reasons = append(reasons, DueProblems)
	}
	return reasons
}

// DueDrives lists the non-retired drives with at least one reason to be
// verified: never-verified and clock-skewed drives first, then by due date.
func (c *Catalog) DueDrives(ctx context.Context, now time.Time, withinDays int) ([]DriveDue, error) {
	all, err := c.DriveSchedules(ctx, now, withinDays)
	if err != nil {
		return nil, err
	}
	due := slices.DeleteFunc(all, func(item DriveDue) bool { return len(item.Reasons) == 0 })
	trusted := func(item DriveDue) time.Time { // never verified or skewed: first
		if slices.Contains(item.Reasons, DueClockSkew) {
			return time.Time{}
		}
		return item.DueAt
	}
	sort.SliceStable(due, func(i, j int) bool {
		a, b := trusted(due[i]), trusted(due[j])
		if a.IsZero() != b.IsZero() {
			return a.IsZero()
		}
		return a.Before(b)
	})
	return due, nil
}

// DriveSchedule returns one drive's schedule.
func (c *Catalog) DriveSchedule(ctx context.Context, driveID string, now time.Time) (DriveDue, error) {
	all, err := c.DriveSchedules(ctx, now, 0)
	if err != nil {
		return DriveDue{}, err
	}
	for _, item := range all {
		if item.Drive.ID == driveID {
			return item, nil
		}
	}
	return DriveDue{}, fmt.Errorf("drive %q not found", driveID)
}
