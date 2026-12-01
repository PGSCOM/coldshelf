package device

import "errors"

// DiskOf is unknown on Windows.
func DiskOf(string) (string, error) { return "", nil }

// MountOf is not supported on Windows.
func MountOf(string) (string, error) {
	return "", errors.New("finding the mount point of a device is supported on Linux only; pass the mount point instead")
}
