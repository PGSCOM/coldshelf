//go:build unix

package restore

import (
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
