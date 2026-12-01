//go:build !linux && !darwin

package tapeorder

import (
	"fmt"
	"runtime"
)

func supported() error {
	return fmt.Errorf("--order tape reads LTFS extended attributes, which coldshelf supports only on Linux and macOS, not %s", runtime.GOOS)
}

func locate(string) (string, uint64, bool, error) { return "", 0, false, nil }
