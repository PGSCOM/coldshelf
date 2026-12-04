//go:build linux || darwin

package device

import "golang.org/x/sys/unix"

// Capacity reads the size of the volume holding path. It only reads
// filesystem statistics, never the drive's files.
func Capacity(path string) (Space, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return Space{}, err
	}
	size := uint64(st.Bsize)
	return Space{Total: uint64(st.Blocks) * size, Free: uint64(st.Bavail) * size}, nil
}
