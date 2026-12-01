//go:build !unix && !windows

package restore

import "errors"

// deviceOf is unknown here, so restore refuses: it cannot prove the
// destination is not on the source drive.
func deviceOf(string) (uint64, error) { return 0, errors.ErrUnsupported }

func nameError(error) bool { return false }

func ignorableSyncError(error) bool { return true }
