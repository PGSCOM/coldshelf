//go:build !linux

package verify

import "os"

// openReadOnly opens name read-only, like os.Open.
func openReadOnly(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
