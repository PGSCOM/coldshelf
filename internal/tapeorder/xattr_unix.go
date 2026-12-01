//go:build linux || darwin

package tapeorder

import (
	"errors"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func supported() error { return nil }

// locate reads a file's LTFS position without following a symbolic link.
// Linux names the attributes user.ltfs.*; macOS has no namespace prefix.
// An absent attribute or file means no position; other errors are returned.
func locate(path string) (partition string, block uint64, ok bool, err error) {
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	part, ok, err := attribute(path, prefix+"partition")
	if err != nil || !ok || part == "" {
		return "", 0, false, err
	}
	start, ok, err := attribute(path, prefix+"startblock")
	if err != nil || !ok {
		return "", 0, false, err
	}
	block, parseErr := strconv.ParseUint(start, 10, 64)
	if parseErr != nil {
		return "", 0, false, nil // not an LTFS value: no position
	}
	return part, block, true, nil
}

func attribute(path, name string) (string, bool, error) {
	var buf [64]byte
	n, err := unix.Lgetxattr(path, name, buf[:])
	switch {
	case errors.Is(err, noAttribute) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
		return "", false, nil
	case err != nil:
		return "", false, err
	case n <= 0:
		return "", false, nil
	}
	return strings.TrimRight(strings.TrimSpace(string(buf[:n])), "\x00"), true, nil
}
