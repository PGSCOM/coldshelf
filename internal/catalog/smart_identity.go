package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/smart"
)

// SMART identity verdicts: does the disk smartctl read belong to the drive?
const (
	SmartIdentityMatch      = "match"       // its serial or WWN is recorded for this drive
	SmartIdentityOtherDrive = "other_drive" // it is recorded for other drives only
	SmartIdentityMismatch   = "mismatch"    // this drive has comparable identities (or a previous report), none matching
	SmartIdentityUnknown    = "unknown"     // nothing to compare with
)

// SmartIdentityCheck compares the serial number and WWN smartctl reports
// with the disk identities recorded by scans and verifications.
type SmartIdentityCheck struct {
	Verdict     string     `json:"verdict"`
	OtherDrives []DriveRef `json:"other_drives,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

// CheckSmartIdentity tells whether report describes driveID's disk. It
// compares the WWN with recorded wwn identities and the serial with recorded
// disk_serial values (a bare sysfs serial, or a /dev/disk/by-id name ending
// in _SERIAL or _SERIAL_N). by-id names starting with usb- carry the USB
// bridge's serial, not the disk's, and are skipped. Without any of those it
// falls back to the serial of the drive's previous SMART report.
func (c *Catalog) CheckSmartIdentity(ctx context.Context, driveID string, report smart.Report) (SmartIdentityCheck, error) {
	check := SmartIdentityCheck{Verdict: SmartIdentityUnknown}
	if report.Serial == "" && report.WWN == "" {
		return check, nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT di.drive_id, d.name, di.kind, di.value FROM device_identities di
		JOIN drives d ON d.id=di.drive_id WHERE di.kind IN ('wwn','disk_serial') ORDER BY d.name`)
	if err != nil {
		return check, fmt.Errorf("read disk identities: %w", err)
	}
	defer rows.Close()
	var thisMatch, thisComparable bool
	others := map[string]bool{}
	for rows.Next() {
		var owner DriveRef
		var kind, value string
		if err := rows.Scan(&owner.ID, &owner.Name, &kind, &value); err != nil {
			return check, fmt.Errorf("read disk identity: %w", err)
		}
		if kind == "disk_serial" && strings.HasPrefix(value, "usb-") {
			continue
		}
		matched := smartIdentityMatches(kind, value, report)
		switch {
		case owner.ID == driveID:
			thisComparable = true
			thisMatch = thisMatch || matched
		case matched && !others[owner.ID]:
			others[owner.ID] = true
			check.OtherDrives = append(check.OtherDrives, owner)
		}
	}
	if err := rows.Err(); err != nil {
		return check, err
	}
	switch {
	case thisMatch:
		check.Verdict, check.OtherDrives = SmartIdentityMatch, nil
		return check, nil
	case len(check.OtherDrives) > 0:
		check.Verdict = SmartIdentityOtherDrive
		return check, nil
	case thisComparable:
		check.Verdict, check.Reason = SmartIdentityMismatch, "its serial and WWN match none of the disk identities recorded for this drive"
		return check, nil
	}
	var previous sql.NullString
	err = c.db.QueryRowContext(ctx, `SELECT json_extract(raw_json, '$.serial_number') FROM smart_reports
		WHERE drive_id=? AND COALESCE(json_extract(raw_json, '$.serial_number'), '')<>'' ORDER BY id DESC LIMIT 1`, driveID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return check, fmt.Errorf("read previous SMART serial: %w", err)
	}
	if last := strings.TrimSpace(previous.String); last != "" && report.Serial != "" && last != report.Serial {
		check.Verdict, check.Reason = SmartIdentityMismatch, fmt.Sprintf("its serial %s differs from serial %s of the drive's previous SMART report", report.Serial, last)
	}
	return check, nil
}

func smartIdentityMatches(kind, value string, report smart.Report) bool {
	if kind == "wwn" {
		normalize := func(s string) string {
			s = strings.ToLower(s)
			for _, prefix := range []string{"0x", "naa.", "eui."} {
				s = strings.TrimPrefix(s, prefix)
			}
			return s
		}
		return report.WWN != "" && normalize(value) == normalize(report.WWN)
	}
	serial := strings.ReplaceAll(report.Serial, " ", "_")
	if serial == "" {
		return false
	}
	if value == serial {
		return true
	}
	index := strings.LastIndex(value, "_"+serial)
	if index < 0 {
		return false
	}
	tail := value[index+len(serial)+1:]
	return tail == "" || (len(tail) > 1 && tail[0] == '_' && strings.Trim(tail[1:], "0123456789") == "")
}

// Err explains a refusal (another drive's disk) and is nil otherwise.
func (check SmartIdentityCheck) Err(driveName, device string) error {
	if check.Verdict != SmartIdentityOtherDrive {
		return nil
	}
	var names []string
	for _, other := range check.OtherDrives {
		names = append(names, fmt.Sprintf("%q (%s)", other.Name, other.ID))
	}
	return fmt.Errorf("%w: %s is not drive %q: its serial or WWN is recorded for drive %s; pass the right device, or use --force-identity only if you are sure",
		ErrIdentityRefused, device, driveName, strings.Join(names, ", "))
}
