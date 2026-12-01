package restore

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// deviceOf returns the serial number of the volume that holds path.
func deviceOf(path string) (uint64, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, err
	}
	return uint64(info.VolumeSerialNumber), nil
}

// nameError reports an error that belongs to one name the destination cannot
// hold (too long, reserved or invalid characters), not to the destination.
func nameError(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_NAME) || errors.Is(err, windows.ERROR_DIRECTORY) ||
		errors.Is(err, windows.ERROR_FILENAME_EXCED_RANGE) || errors.Is(err, syscall.EINVAL)
}

// ignorableSyncError: Windows cannot flush a directory handle.
func ignorableSyncError(error) bool { return true }
