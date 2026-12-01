package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/smart"
)

// SmartReport is one stored SMART reading of a drive. Warnings are computed
// on read, against the drive's previous report for the CRC counter.
type SmartReport struct {
	ID         int64     `json:"id"`
	DriveID    string    `json:"drive_id"`
	CapturedAt time.Time `json:"captured_at"`
	smart.Report
	Available bool     `json:"available"`
	Warnings  []string `json:"warnings"`
}

// AddSmartReport stores a parsed smartctl report with its raw JSON output
// and records a "smart" drive event in the same transaction.
func (c *Catalog) AddSmartReport(ctx context.Context, driveID string, report smart.Report, raw []byte) (SmartReport, error) {
	if _, err := c.GetDrive(ctx, driveID); err != nil {
		return SmartReport{}, err
	}
	var id int64
	err := c.inTx(ctx, "SMART report", func(ctx context.Context, tx *sql.Tx) error {
		previous, err := previousCRC(ctx, tx, driveID)
		if err != nil {
			return err
		}
		var passed any
		if report.Passed != nil {
			passed = *report.Passed
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO smart_reports(drive_id, captured_at, passed, power_on_hours,
			reallocated, pending, offline_uncorrectable, udma_crc_errors, temperature_c, raw_json) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			driveID, time.Now().Unix(), passed, report.PowerOnHours, report.Reallocated, report.Pending,
			report.OfflineUncorrectable, report.UDMACRCErrors, report.TemperatureC, string(raw))
		if err != nil {
			return fmt.Errorf("store SMART report: %w", err)
		}
		if id, err = inserted.LastInsertId(); err != nil {
			return err
		}
		warnings := smart.Warnings(report, &smart.Report{UDMACRCErrors: previous})
		return insertDriveEvent(ctx, tx, driveID, EventSmart, smartSummary(report, warnings), map[string]any{
			"report_id": id, "passed": report.Passed, "warnings": warnings, "device": report.Device,
		})
	})
	if err != nil {
		return SmartReport{}, err
	}
	reports, err := c.smartReports(ctx, `id=?`, id, 1)
	if err != nil || len(reports) == 0 {
		return SmartReport{}, errors.Join(err, errors.New("stored SMART report not found"))
	}
	return reports[0], nil
}

func smartSummary(report smart.Report, warnings []string) string {
	switch {
	case !report.Available():
		return "SMART not available through this connection"
	case len(warnings) > 0:
		return fmt.Sprintf("SMART: %d warning(s): %s", len(warnings), strings.Join(warnings, "; "))
	default:
		return "SMART: no warnings"
	}
}

// previousCRC returns the UDMA CRC count of the drive's latest report that
// has one.
func previousCRC(ctx context.Context, tx *sql.Tx, driveID string) (*int64, error) {
	var value int64
	err := tx.QueryRowContext(ctx, `SELECT udma_crc_errors FROM smart_reports
		WHERE drive_id=? AND udma_crc_errors IS NOT NULL ORDER BY id DESC LIMIT 1`, driveID).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read previous SMART report: %w", err)
	}
	return &value, nil
}

// SmartReports lists a drive's SMART reports, newest first.
func (c *Catalog) SmartReports(ctx context.Context, driveID string, limit int) ([]SmartReport, error) {
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	return c.smartReports(ctx, `drive_id=?`, driveID, limit)
}

// LatestSmartData returns the drive's latest report that has health data,
// or nil. A later read through a connection without SMART does not replace
// it: a missing reading never cancels a real warning.
func (c *Catalog) LatestSmartData(ctx context.Context, driveID string) (*SmartReport, error) {
	// ponytail: looks at the latest 1000 reports; a drive read through a
	// SMART-less bridge more often than that since its last real report
	// counts as never read.
	reports, err := c.SmartReports(ctx, driveID, 1000)
	if err != nil {
		return nil, err
	}
	for _, report := range reports {
		if report.Available {
			return &report, nil
		}
	}
	return nil, nil
}

// LatestSmartWarnings returns the warnings of the drive's latest SMART report
// with health data (see LatestSmartData): empty when it has none or the drive
// was never read. Due uses it to apply the shorter verification cadence.
func (c *Catalog) LatestSmartWarnings(ctx context.Context, driveID string) ([]string, error) {
	report, err := c.LatestSmartData(ctx, driveID)
	if err != nil || report == nil {
		return nil, err
	}
	return report.Warnings, nil
}

// smartReports parses each report from smartctl's stored output, so fields
// and warnings added later apply to old reports too. The columns hold the
// main counters for SQL use.
func (c *Catalog) smartReports(ctx context.Context, where string, arg any, limit int) ([]SmartReport, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, drive_id, captured_at, raw_json,
			(SELECT p.udma_crc_errors FROM smart_reports p WHERE p.drive_id=s.drive_id AND p.id<s.id
				AND p.udma_crc_errors IS NOT NULL ORDER BY p.id DESC LIMIT 1)
		FROM smart_reports s WHERE `+where+` ORDER BY id DESC LIMIT ?`, arg, limit)
	if err != nil {
		return nil, fmt.Errorf("list SMART reports: %w", err)
	}
	defer rows.Close()
	out := []SmartReport{}
	for rows.Next() {
		var item SmartReport
		var captured int64
		var raw string
		var previous sql.NullInt64
		if err := rows.Scan(&item.ID, &item.DriveID, &captured, &raw, &previous); err != nil {
			return nil, fmt.Errorf("read SMART report: %w", err)
		}
		if item.Report, err = smart.Parse([]byte(raw)); err != nil {
			return nil, fmt.Errorf("SMART report %d: %w", item.ID, err)
		}
		item.CapturedAt = time.Unix(captured, 0).UTC()
		item.Available = item.Report.Available()
		item.Warnings = smart.Warnings(item.Report, &smart.Report{UDMACRCErrors: nullIntPointer(previous)})
		if item.Warnings == nil {
			item.Warnings = []string{}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
