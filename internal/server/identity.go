package server

import (
	"context"
	"net/http"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

// DriveIdentityReport is a drive's recorded physical identities. Conflicts
// counts values also recorded on another drive.
type DriveIdentityReport struct {
	DriveID   string                   `json:"drive_id"`
	Stored    []catalog.StoredIdentity `json:"stored"`
	Conflicts int                      `json:"conflicts"`
}

func (s *Server) driveIdentity(w http.ResponseWriter, r *http.Request) {
	drive, err := s.catalog.GetDrive(r.Context(), r.PathValue("id"))
	if err != nil {
		respond(w, nil, err)
		return
	}
	stored, err := s.catalog.DriveIdentities(r.Context(), drive.ID)
	report := DriveIdentityReport{DriveID: drive.ID, Stored: stored}
	for _, item := range stored {
		if len(item.SharedWith) > 0 {
			report.Conflicts++
		}
	}
	respond(w, report, err)
}

// checkScanIdentity refuses, unless forced, a scan root whose physical
// identity belongs to another drive, or is not the identity of the existing
// drive being rescanned (drive.ID set).
func checkScanIdentity(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, root string, force bool) error {
	ids, _ := device.Identify(root) // best effort: unreadable means unknown
	check, err := c.CheckIdentity(ctx, drive.ID, ids)
	if err != nil {
		return err
	}
	if err := check.Err(drive.Name, root); err != nil && !force {
		return err
	}
	return nil
}

// recordScanIdentity stores the identity of a root that was just scanned
// completely. ponytail: best effort; the next scan or verify records it.
func recordScanIdentity(c *catalog.Catalog, driveID, root string) {
	if ids, err := device.Identify(root); err == nil {
		_ = c.RecordIdentities(context.Background(), driveID, ids)
	}
}
