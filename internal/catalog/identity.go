package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/device"
)

// Identity verdicts of a mount against a drive.
const (
	IdentityMatch      = "match"       // a strong identity of the mount belongs to this drive only
	IdentityMismatch   = "mismatch"    // comparable strong identities, none matching
	IdentityOtherDrive = "other_drive" // a strong identity of the mount belongs to another drive
	IdentityUnknown    = "unknown"     // nothing comparable: fall back to content checks
)

// ErrIdentityRefused reports that a mount's physical identity says it is not
// the drive asked for.
var ErrIdentityRefused = errors.New("drive identity check failed")

// DriveRef names a drive in identity reports.
type DriveRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// StoredIdentity is an identity recorded for a drive. SharedWith lists other
// drives that recorded the same value. A shared volume identity is a
// Conflict (a clone) and never decides; a shared disk identity usually means
// partitions of one disk, or a USB adapter reporting one serial for every
// disk, and is not a conflict.
type StoredIdentity struct {
	device.Identity
	Strong     bool       `json:"strong"`
	Conflict   bool       `json:"conflict"`
	FirstSeen  time.Time  `json:"first_seen"`
	LastSeen   time.Time  `json:"last_seen"`
	SharedWith []DriveRef `json:"shared_with,omitempty"`
}

// IdentityCheck is the verdict for one mount.
type IdentityCheck struct {
	Verdict     string            `json:"verdict"`
	Matched     []device.Identity `json:"matched,omitempty"`
	OtherDrives []DriveRef        `json:"other_drives,omitempty"`
	// Ignored are values of the mount recorded on more than one drive.
	Ignored []device.Identity `json:"ignored,omitempty"`
	// DiskMismatch names the disk kind (wwn, disk_serial) whose recorded
	// values all differ from the mount's: the volume is on another disk.
	DiskMismatch string `json:"disk_mismatch,omitempty"`
}

// Volume identities name one filesystem or partition; disk identities name
// the physical disk, which may hold several cataloged partitions.
var (
	volumeKinds = []string{device.FSUUID, device.PartUUID, device.VolumeSerial}
	diskKinds   = []string{device.WWN, device.DiskSerial}
)

// RecordIdentities stores the identities seen on a drive's mount, keeping the
// first time each was seen. Call it after a successful scan or verification.
func (c *Catalog) RecordIdentities(ctx context.Context, driveID string, ids []device.Identity) error {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().Unix()
	return c.inTx(ctx, "identity record", func(ctx context.Context, tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO device_identities(drive_id, kind, value, first_seen, last_seen)
				VALUES(?,?,?,?,?) ON CONFLICT(drive_id, kind, value) DO UPDATE SET last_seen=excluded.last_seen`,
				driveID, id.Kind, id.Value, now, now); err != nil {
				return fmt.Errorf("record %s identity: %w", id.Kind, err)
			}
		}
		return nil
	})
}

// DriveIdentities lists a drive's recorded identities, strongest kind first,
// each with the other drives that share its value.
func (c *Catalog) DriveIdentities(ctx context.Context, driveID string) ([]StoredIdentity, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT di.kind, di.value, di.first_seen, di.last_seen,
			COALESCE(other.drive_id, ''), COALESCE(d.name, '')
		FROM device_identities di
		LEFT JOIN device_identities other ON other.kind=di.kind AND other.value=di.value AND other.drive_id<>di.drive_id
		LEFT JOIN drives d ON d.id=other.drive_id
		WHERE di.drive_id=?
		ORDER BY CASE di.kind WHEN 'wwn' THEN 0 WHEN 'disk_serial' THEN 1 WHEN 'fs_uuid' THEN 2
			WHEN 'part_uuid' THEN 3 WHEN 'volume_serial' THEN 4 ELSE 5 END, di.value, d.name`, driveID)
	if err != nil {
		return nil, fmt.Errorf("list drive identities: %w", err)
	}
	defer rows.Close()
	out := []StoredIdentity{}
	for rows.Next() {
		var item StoredIdentity
		var first, last int64
		var other DriveRef
		if err := rows.Scan(&item.Kind, &item.Value, &first, &last, &other.ID, &other.Name); err != nil {
			return nil, fmt.Errorf("read drive identity: %w", err)
		}
		if n := len(out); n > 0 && out[n-1].Identity == item.Identity {
			out[n-1].SharedWith = append(out[n-1].SharedWith, other)
			continue
		}
		item.Strong = device.Strong(item.Kind)
		item.Conflict = other.ID != "" && slices.Contains(volumeKinds, item.Kind)
		item.FirstSeen, item.LastSeen = time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		if other.ID != "" {
			item.SharedWith = []DriveRef{other}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CheckIdentity decides whether the identities read from a mount belong to
// driveID ("" for a drive about to be created).
//
// Only volume identities (filesystem and partition UUIDs, volume serial) can
// match a drive or point at another drive; labels never decide, and neither
// does a value recorded on more than one drive. Disk identities (WWN, serial)
// can only refuse: when the drive has recorded values of a disk kind the
// mount also reports and none of them is the mount's, the mount is a
// different disk, for example a dd clone carrying the original's UUIDs.
// They never match nor point at another drive, because one disk can hold
// several cataloged partitions and some USB adapters report one serial for
// every disk.
//
// A match adds confidence only: callers still run their content checks.
func (c *Catalog) CheckIdentity(ctx context.Context, driveID string, current []device.Identity) (IdentityCheck, error) {
	check := IdentityCheck{Verdict: IdentityUnknown}
	others := map[string]DriveRef{}
	comparable := map[string]bool{} // volume kinds of the mount that can decide
	for _, id := range current {
		if !slices.Contains(volumeKinds, id.Kind) {
			continue
		}
		owners, err := c.identityOwners(ctx, id)
		if err != nil {
			return IdentityCheck{}, err
		}
		switch {
		case len(owners) > 1 && driveID != "":
			check.Ignored = append(check.Ignored, id)
			continue
		case len(owners) == 1 && owners[0].ID == driveID:
			check.Matched = append(check.Matched, id)
		default:
			for _, owner := range owners {
				others[owner.ID] = owner
			}
		}
		comparable[id.Kind] = true
	}
	for _, owner := range others {
		check.OtherDrives = append(check.OtherDrives, owner)
	}
	slices.SortFunc(check.OtherDrives, func(a, b DriveRef) int { return strings.Compare(a.Name, b.Name) })
	if len(check.OtherDrives) > 0 {
		check.Verdict = IdentityOtherDrive
		return check, nil
	}
	if driveID == "" {
		return check, nil
	}
	stored, err := c.DriveIdentities(ctx, driveID)
	if err != nil {
		return IdentityCheck{}, err
	}
	if len(check.Matched) > 0 {
		check.Verdict = IdentityMatch
	}
	recorded := map[string][]string{} // disk kind -> values recorded for this drive
	for _, item := range stored {
		switch {
		case slices.Contains(diskKinds, item.Kind):
			recorded[item.Kind] = append(recorded[item.Kind], item.Value)
		case check.Verdict == IdentityUnknown && len(item.SharedWith) == 0 && comparable[item.Kind]:
			check.Verdict = IdentityMismatch // a comparable volume identity, not this one
		}
	}
	for _, kind := range diskKinds {
		var values []string
		for _, id := range current {
			if id.Kind == kind {
				values = append(values, id.Value)
			}
		}
		known := func(value string) bool { return slices.Contains(recorded[kind], value) }
		if len(values) > 0 && len(recorded[kind]) > 0 && !slices.ContainsFunc(values, known) {
			check.Verdict, check.DiskMismatch = IdentityMismatch, kind
		}
	}
	return check, nil
}

func (c *Catalog) identityOwners(ctx context.Context, id device.Identity) ([]DriveRef, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT d.id, d.name FROM device_identities di JOIN drives d ON d.id=di.drive_id
		WHERE di.kind=? AND di.value=? ORDER BY d.name`, id.Kind, id.Value)
	if err != nil {
		return nil, fmt.Errorf("look up drive identity: %w", err)
	}
	defer rows.Close()
	var owners []DriveRef
	for rows.Next() {
		var owner DriveRef
		if err := rows.Scan(&owner.ID, &owner.Name); err != nil {
			return nil, fmt.Errorf("read drive identity owner: %w", err)
		}
		owners = append(owners, owner)
	}
	return owners, rows.Err()
}

// overrideHint names both ways to override a refusal, for CLI and API users.
const overrideHint = "--force-identity (CLI) or \"force_identity\": true (API)"

// Err explains a refusal for a mismatch or another drive's identity, and is
// nil otherwise. driveName is "" for a drive about to be created. Callers
// skip it when the user forced the identity.
func (check IdentityCheck) Err(driveName, mount string) error {
	var names []string
	for _, other := range check.OtherDrives {
		names = append(names, fmt.Sprintf("%q (%s)", other.Name, other.ID))
	}
	switch {
	case check.Verdict == IdentityOtherDrive && driveName == "":
		return fmt.Errorf("%w: %s is already cataloged as drive %s; rescan it with --drive, or use %s if it is a different disk (a clone)",
			ErrIdentityRefused, mount, strings.Join(names, ", "), overrideHint)
	case check.Verdict == IdentityOtherDrive:
		return fmt.Errorf("%w: %s is not drive %q: its physical identity belongs to drive %s; mount the right drive, or use %s if they are clones",
			ErrIdentityRefused, mount, driveName, strings.Join(names, ", "), overrideHint)
	case check.Verdict == IdentityMismatch && check.DiskMismatch != "":
		return fmt.Errorf("%w: %s is not drive %q: its disk (%s) is not the one recorded for that drive, so it may be a clone of it (see 'coldshelf identity'); mount the right drive, or use %s only if you are sure it is that drive",
			ErrIdentityRefused, mount, driveName, check.DiskMismatch, overrideHint)
	case check.Verdict == IdentityMismatch:
		return fmt.Errorf("%w: %s is not drive %q: none of its physical identities match the ones recorded for that drive (see 'coldshelf identity'); mount the right drive, or use %s only if you are sure it is that drive",
			ErrIdentityRefused, mount, driveName, overrideHint)
	}
	return nil
}
