package verify

import (
	"context"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// RunWithReleaseHook is Run with hook called just before a failed commit
// tries to release the run.
func RunWithReleaseHook(ctx context.Context, c *catalog.Catalog, driveID string, options Options, hook func()) (catalog.VerifyRun, error) {
	session, err := Start(ctx, c, driveID, options)
	if err != nil {
		return catalog.VerifyRun{}, err
	}
	session.v.beforeRelease = hook
	return session.Verify(ctx)
}
