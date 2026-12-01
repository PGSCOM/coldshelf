//go:build windows

package device

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// Identify returns the volume serial and label of the volume whose root is
// mount. A folder inside a volume has no identity of its own: nil.
func Identify(mount string) ([]Identity, error) {
	abs, err := filepath.Abs(mount)
	if err != nil {
		return nil, err
	}
	path, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return nil, err
	}
	volume := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(path, &volume[0], uint32(len(volume))); err != nil {
		return nil, fmt.Errorf("find volume of %s: %w", abs, err)
	}
	root := windows.UTF16ToString(volume)
	if !strings.EqualFold(strings.TrimRight(root, `\`), strings.TrimRight(abs, `\`)) {
		return nil, nil
	}
	var dosTarget string
	if len(root) >= 2 && root[1] == ':' {
		letter, err := windows.UTF16PtrFromString(root[:2])
		if err != nil {
			return nil, err
		}
		target := make([]uint16, windows.MAX_PATH+1)
		if n, err := windows.QueryDosDevice(letter, &target[0], uint32(len(target))); err == nil && n > 0 {
			dosTarget = windows.UTF16ToString(target)
		}
	}
	if !windowsLocalVolume(root, windows.GetDriveType(&volume[0]), dosTarget) {
		return nil, nil // network share or subst letter: not this drive's own volume
	}
	var serial uint32
	label := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeInformation(&volume[0], &label[0], uint32(len(label)), &serial, nil, nil, nil, 0); err != nil {
		return nil, fmt.Errorf("read volume information of %s: %w", root, err)
	}
	var ids []Identity
	if serial != 0 {
		ids = append(ids, Identity{VolumeSerial, fmt.Sprintf("%04X-%04X", serial>>16, serial&0xffff)})
	}
	if name := strings.TrimSpace(windows.UTF16ToString(label)); name != "" {
		ids = append(ids, Identity{FSLabel, name})
	}
	return ids, nil
}
