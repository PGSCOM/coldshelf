package device

import "strings"

// driveRemote is DRIVE_REMOTE from GetDriveTypeW.
const driveRemote = 4

// windowsLocalVolume reports whether a Windows volume root has an identity
// of its own. A network share (UNC path or mapped letter) reports the
// server volume's serial, and a subst letter (QueryDosDeviceW target
// "\??\C:\folder") reports its host volume's: both are unknown, never a match.
func windowsLocalVolume(root string, driveType uint32, dosTarget string) bool {
	unc := strings.HasPrefix(root, `\\`) && !strings.HasPrefix(root, `\\?\`) && !strings.HasPrefix(root, `\\.\`) ||
		strings.HasPrefix(strings.ToUpper(root), `\\?\UNC\`)
	return !unc && driveType != driveRemote && !strings.HasPrefix(dosTarget, `\??\`)
}
