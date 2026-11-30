//go:build !linux && !windows

package device

// Identify returns no identities on this platform: identity is unknown, and
// callers fall back to their content checks.
func Identify(string) ([]Identity, error) { return nil, nil }
