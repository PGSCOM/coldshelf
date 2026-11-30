//go:build linux

package verify

import (
	"errors"
	"os"
	"syscall"
)

// openReadOnly opens name for reading without updating its access time.
// O_NOATIME requires owning the file, so EPERM falls back to a plain
// read-only open. Either way the file is opened O_RDONLY.
func openReadOnly(root *os.Root, name string) (*os.File, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOATIME, 0)
	if errors.Is(err, syscall.EPERM) {
		return root.Open(name)
	}
	return file, err
}
