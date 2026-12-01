//go:build !linux && !windows

package device

import "errors"

// Identify returns no identities on this platform: identity is unknown, and
// callers fall back to their content checks.
func Identify(string) ([]Identity, error) { return nil, nil }

// DiskOf is unknown on this platform.
func DiskOf(string) (string, error) { return "", nil }

// MountOf is not supported on this platform.
func MountOf(string) (string, error) {
	return "", errors.New("finding the mount point of a device is supported on Linux only; pass the mount point instead")
}
