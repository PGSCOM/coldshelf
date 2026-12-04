package device

import "golang.org/x/sys/windows"

// Capacity reads the size of the volume holding path. It only reads
// filesystem statistics, never the drive's files.
func Capacity(path string) (Space, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return Space{}, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(name, &free, &total, &totalFree); err != nil {
		return Space{}, err
	}
	return Space{Total: total, Free: free}, nil
}
