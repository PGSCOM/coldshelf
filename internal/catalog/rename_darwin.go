package catalog

import "golang.org/x/sys/unix"

func renameNoReplaceOS(oldpath, newpath string) error {
	return unix.RenamexNp(oldpath, newpath, unix.RENAME_EXCL)
}
