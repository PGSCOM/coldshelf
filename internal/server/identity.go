package server

import (
	"context"
	"log"
	"net/http"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

// DriveIdentityReport is a drive's recorded physical identities. Conflicts
// counts volume identities also recorded on another drive (clones).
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
		if item.Conflict {
			report.Conflicts++
		}
	}
	respond(w, report, err)
}

// checkScanIdentity refuses, unless forced, a scan root whose physical
// identity belongs to another drive, or is not the identity of the existing
// drive being rescanned (drive.ID set).
func checkScanIdentity(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, root string, force bool) error {
	ids, err := device.Identify(root) // best effort: unreadable means unknown
	if err != nil {
		log.Printf("warning: could not read the physical identity of %s: %v", root, err)
	}
	check, err := c.CheckIdentity(ctx, drive.ID, ids)
	if err != nil {
		return err
	}
	if err := check.Err(drive.Name, root); err != nil && !force {
		return err
	}
	return nil
}

// recordScanIdentity stores the identity and volume size of a root that was
// just scanned completely. ponytail: best effort; the next scan or verify
// records them.
func recordScanIdentity(c *catalog.Catalog, driveID, root string) {
	if ids, err := device.Identify(root); err == nil {
		_ = c.RecordIdentities(context.Background(), driveID, ids)
	}
	if space, err := device.Capacity(root); err == nil {
		_ = c.RecordCapacity(context.Background(), driveID, space)
	}
}
