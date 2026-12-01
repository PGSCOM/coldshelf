//go:build !linux

package verify

import "os"

// OpenReadOnly opens name read-only, like os.Open.
func OpenReadOnly(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
