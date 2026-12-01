package catalog

import "golang.org/x/sys/windows"

// Without MOVEFILE_REPLACE_EXISTING, MoveFileEx fails if newpath exists.
func renameNoReplaceOS(oldpath, newpath string) error {
	from, err := windows.UTF16PtrFromString(oldpath)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(newpath)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, 0)
}
