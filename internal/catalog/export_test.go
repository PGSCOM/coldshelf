package catalog

// SetLinkFileForTest replaces the hard-link step of Backup and returns a restore
// function. Callers must not run in parallel.
func SetLinkFileForTest(link func(oldname, newname string) error) func() {
	previous := linkFile
	linkFile = link
	return func() { linkFile = previous }
}
