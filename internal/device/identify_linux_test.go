//go:build linux

package device

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fakeRoot builds a /proc, /sys and /dev/disk tree like a Linux host with:
//   - /media/archive 03: ext4 on sdb1 (USB disk with WWN and serial)
//   - /media/crypt: ext4 on LUKS (dm-0) on sdc1, reached through /dev/mapper
//   - /media/ntfs: ntfs-3g (FUSE, anonymous device number) on sdd1
//   - /media/archive 03/sub: not a mount point
//   - /tmp: tmpfs
func fakeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(path, target string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/self/mountinfo", `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
40 22 0:35 / /tmp rw shared:5 - tmpfs tmpfs rw
50 22 8:17 / /media/archive\04003 rw,nosuid shared:9 - ext4 /dev/sdb1 rw
51 22 252:0 / /media/crypt rw shared:10 - ext4 /dev/mapper/luks-1 rw
52 22 0:52 / /media/ntfs rw shared:11 - fuseblk /dev/sdd1 rw,user_id=0
60 22 8:17 /photos /srv/photos rw shared:12 - ext4 /dev/sdb1 rw
61 22 0:60 /@data /mnt/data rw shared:13 - btrfs /dev/sdd1 rw,subvol=/@data
62 22 8:17 / /srv/whole rw shared:14 - ext4 /dev/sdb1 rw
62 22 8:17 /photos /srv/whole rw shared:15 - ext4 /dev/sdb1 rw
`)
	// sdb: USB disk, partition sdb1.
	write("sys/devices/pci0/usb2/host6/block/sdb/sdb1/partition", "1\n")
	write("sys/devices/pci0/usb2/host6/block/sdb/device/wwid", "naa.5000c500a1b2c3d4\n")
	link("sys/dev/block/8:17", "../../devices/pci0/usb2/host6/block/sdb/sdb1")
	link("sys/class/block/sdb1", "../../devices/pci0/usb2/host6/block/sdb/sdb1")
	link("sys/class/block/sdb", "../../devices/pci0/usb2/host6/block/sdb")
	link("dev/disk/by-id/wwn-0x5000c500a1b2c3d4", "../../sdb")
	link("dev/disk/by-id/usb-Seagate_Expansion_NAA1B2C3-0:0", "../../sdb")
	link("dev/disk/by-id/usb-Seagate_Expansion_NAA1B2C3-0:0-part1", "../../sdb1")
	link("dev/disk/by-uuid/0f1e2d3c-aaaa-bbbb-cccc-111122223333", "../../sdb1")
	link("dev/disk/by-partuuid/9a8b7c6d-01", "../../sdb1")
	link("dev/disk/by-label/ARCHIVE\\x2003", "../../sdb1")
	// sdc1 -> LUKS dm-0, mounted through /dev/mapper/luks-1.
	write("sys/devices/pci0/ata3/block/sdc/sdc1/partition", "1\n")
	write("sys/devices/virtual/block/dm-0/slaves/sdc1", "")
	link("sys/dev/block/252:0", "../../devices/virtual/block/dm-0")
	link("sys/class/block/dm-0", "../../devices/virtual/block/dm-0")
	link("sys/class/block/sdc1", "../../devices/pci0/ata3/block/sdc/sdc1")
	link("dev/mapper/luks-1", "../dm-0")
	link("dev/disk/by-id/ata-WDC_WD180EDGZ_3GHXXXXX", "../../sdc")
	link("dev/disk/by-id/dm-name-luks-1", "../../dm-0")
	link("dev/disk/by-uuid/5555aaaa-0000-1111-2222-333344445555", "../../dm-0")
	link("dev/disk/by-uuid/luks-outer-uuid", "../../sdc1")
	link("dev/disk/by-partuuid/c0ffee00-0001", "../../sdc1")
	// sdd1: NTFS through FUSE; no /sys/dev/block/0:52.
	write("sys/devices/pci0/ata4/block/sdd/sdd1/partition", "1\n")
	write("sys/devices/pci0/ata4/block/sdd/device/serial", "  WD-SERIAL-9  \n")
	link("sys/class/block/sdd1", "../../devices/pci0/ata4/block/sdd/sdd1")
	link("sys/class/block/sdd", "../../devices/pci0/ata4/block/sdd")
	link("dev/disk/by-uuid/0A1B2C3D4E5F6071", "../../sdd1")
	return root
}

func TestIdentifyAtFakeHost(t *testing.T) {
	t.Parallel()
	root := fakeRoot(t)
	for _, test := range []struct {
		mount string
		want  []Identity
	}{
		{"/media/archive 03", []Identity{
			{DiskSerial, "usb-Seagate_Expansion_NAA1B2C3-0:0"},
			{WWN, "0x5000c500a1b2c3d4"},
			{WWN, "naa.5000c500a1b2c3d4"},
			{FSUUID, "0f1e2d3c-aaaa-bbbb-cccc-111122223333"},
			{PartUUID, "9a8b7c6d-01"},
			{FSLabel, "ARCHIVE 03"},
		}},
		{"/media/crypt", []Identity{
			{DiskSerial, "ata-WDC_WD180EDGZ_3GHXXXXX"},
			{FSUUID, "5555aaaa-0000-1111-2222-333344445555"},
			{PartUUID, "c0ffee00-0001"},
		}},
		{"/media/ntfs", []Identity{
			{DiskSerial, "WD-SERIAL-9"},
			{FSUUID, "0A1B2C3D4E5F6071"},
			{VolumeSerial, "4E5F-6071"},
		}},
		{"/media/archive 03/sub", nil}, // not a mount point
		{"/srv/photos", nil},           // bind mount of a subdirectory
		{"/mnt/data", nil},             // btrfs subvolume
		{"/srv/whole", nil},            // topmost mount is a subdirectory
		{"/tmp", nil},                  // no block device
		{"/media/none", nil},
	} {
		got, err := identifyAt(root, test.mount)
		if err != nil {
			t.Fatalf("%s: %v", test.mount, err)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\n got %v\nwant %v", test.mount, got, test.want)
		}
	}
}

func TestIdentifyAtWithoutMountinfoFails(t *testing.T) {
	t.Parallel()
	if _, err := identifyAt(t.TempDir(), "/media/x"); err == nil {
		t.Fatal("missing mountinfo was not reported")
	}
}

func TestVolumeSerialAndEscapes(t *testing.T) {
	t.Parallel()
	for uuid, want := range map[string]string{
		"0ed6-f0ef": "0ED6-F0EF", "0A1B2C3D4E5F6071": "4E5F-6071",
		"36d18996-b212-4ecc-8570-375416f1c6c1": "", "XYZW-1234": "", "1234ABCD": "",
	} {
		if got := volumeSerial(uuid); got != want {
			t.Errorf("volumeSerial(%q) = %q, want %q", uuid, got, want)
		}
	}
	if got := unescapeOctal(`/media/a\040b\134c`); got != `/media/a b\c` {
		t.Errorf("unescapeOctal = %q", got)
	}
	if got := unescapeUdev(`MY\x20DISK\xZZ`); got != `MY DISK\xZZ` {
		t.Errorf("unescapeUdev = %q", got)
	}
}

func TestIdentifyRealHostDoesNotFail(t *testing.T) {
	t.Parallel()
	if _, err := Identify("/"); err != nil {
		t.Fatalf("Identify(/) on this host: %v", err)
	}
	if ids, err := Identify(t.TempDir()); err != nil || ids != nil {
		t.Fatalf("a plain folder has an identity: %v, %v", ids, err)
	}
}
