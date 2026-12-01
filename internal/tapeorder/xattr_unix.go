//go:build linux || darwin

package tapeorder

import (
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func supported() error { return nil }

// locate reads a file's LTFS position without following a symbolic link.
// Linux names the attributes user.ltfs.*; macOS has no namespace prefix.
func locate(path string) (partition string, block uint64, ok bool) {
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	part, ok := attribute(path, prefix+"partition")
	if !ok || part == "" {
		return "", 0, false
	}
	start, ok := attribute(path, prefix+"startblock")
	if !ok {
		return "", 0, false
	}
	block, err := strconv.ParseUint(start, 10, 64)
	if err != nil {
		return "", 0, false
	}
	return part, block, true
}

func attribute(path, name string) (string, bool) {
	var buf [64]byte
	n, err := unix.Lgetxattr(path, name, buf[:])
	if err != nil || n <= 0 {
		return "", false
	}
	return strings.TrimRight(strings.TrimSpace(string(buf[:n])), "\x00"), true
}
