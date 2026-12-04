//go:build !linux && !darwin && !windows

package device

import "errors"

// Capacity is not supported on this platform: the size stays unknown.
func Capacity(string) (Space, error) {
	return Space{}, errors.ErrUnsupported
}
