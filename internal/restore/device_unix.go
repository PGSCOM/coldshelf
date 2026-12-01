//go:build unix

package restore

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// deviceOf returns the ID of the filesystem device that holds path.
func deviceOf(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("no device number for %s", path)
	}
	return uint64(stat.Dev), nil
}

// nameError reports an error that belongs to one name the destination cannot
// hold (too long, characters the filesystem rejects), not to the destination.
func nameError(err error) bool {
	return errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EILSEQ)
}

// ignorableSyncError reports a directory fsync the filesystem does not support.
func ignorableSyncError(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}
