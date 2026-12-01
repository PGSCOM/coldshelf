package catalog

import "errors"

// SetLinkFileForTest disables the no-replace rename, replaces the hard-link
// step of publishing (Backup, CreateFileNoReplace) and returns a restore
// function. Callers must not run in parallel.
func SetLinkFileForTest(link func(oldname, newname string) error) func() {
	previousLink, previousRename := linkFile, renameNoReplace
	linkFile = link
	renameNoReplace = func(string, string) error { return errors.ErrUnsupported }
	return func() { linkFile, renameNoReplace = previousLink, previousRename }
}

// SetRenameNoReplaceForTest wraps the no-replace rename step of publishing.
func SetRenameNoReplaceForTest(wrap func(rename func(oldname, newname string) error, oldname, newname string) error) func() {
	previous := renameNoReplace
	renameNoReplace = func(oldname, newname string) error { return wrap(previous, oldname, newname) }
	return func() { renameNoReplace = previous }
}
