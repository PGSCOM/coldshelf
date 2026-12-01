package device

import "testing"

func TestWindowsLocalVolume(t *testing.T) {
	t.Parallel()
	const fixed, removable = 3, 2
	for _, test := range []struct {
		root      string
		driveType uint32
		dosTarget string
		want      bool
	}{
		{`E:\`, removable, `\Device\HarddiskVolume7`, true},
		{`C:\mnt\archive\`, fixed, `\Device\HarddiskVolume3`, true}, // mounted folder
		{`Z:\`, driveRemote, `\Device\LanmanRedirector\;Z:0\nas\photos`, false},
		{`\\nas\photos\`, driveRemote, "", false},
		{`\\nas\photos\`, fixed, "", false},
		{`\\?\UNC\nas\photos\`, fixed, "", false},
		{`\\?\Volume{1234}\`, fixed, "", true},
		{`X:\`, fixed, `\??\C:\Archive`, false}, // subst
	} {
		if got := windowsLocalVolume(test.root, test.driveType, test.dosTarget); got != test.want {
			t.Errorf("windowsLocalVolume(%q, %d, %q) = %v, want %v", test.root, test.driveType, test.dosTarget, got, test.want)
		}
	}
}
