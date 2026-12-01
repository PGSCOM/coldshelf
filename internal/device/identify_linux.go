//go:build linux

package device

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Identify returns the identities of the filesystem mounted at mount. Only
// the mount point of a whole filesystem has an identity: a folder inside a
// mounted volume, a bind mount of a subdirectory and a btrfs subvolume other
// than the top return nil, so several folders of one disk can be cataloged
// as separate "drives".
//
// COLDSHELF_DEVICE_ROOT replaces "/" for /proc, /sys and /dev (tests only).
func Identify(mount string) ([]Identity, error) {
	path, err := filepath.Abs(mount)
	if err != nil {
		return nil, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return nil, err
	}
	root := os.Getenv("COLDSHELF_DEVICE_ROOT")
	if root != "" {
		fmt.Fprintf(os.Stderr, "Warning: COLDSHELF_DEVICE_ROOT=%s: drive identities are read from a fake host (tests only)\n", root)
	}
	return identifyAt(cmp.Or(root, "/"), path)
}

// identifyAt reads <root>/proc/self/mountinfo to find the block device of the
// mount point, follows device-mapper layers (LUKS, LVM) down to the disk, and
// collects the /dev/disk/by-* names and sysfs serials of each layer.
func identifyAt(root, mount string) ([]Identity, error) {
	chain, disk, err := blockChain(root, mount)
	if err != nil || len(chain) == 0 {
		return nil, err
	}
	block := func(parts ...string) string {
		return filepath.Join(append([]string{root, "sys", "class", "block"}, parts...)...)
	}
	name := chain[0]

	var ids []Identity
	add := func(kind, value string) {
		value = strings.TrimSpace(value)
		if id := (Identity{kind, value}); value != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range diskLinks(root, "by-id")[disk] {
		if wwn, ok := strings.CutPrefix(id, "wwn-"); ok {
			add(WWN, wwn)
		} else if !strings.HasPrefix(id, "dm-") && !strings.HasPrefix(id, "lvm-") && !strings.HasPrefix(id, "md-") {
			add(DiskSerial, id) // e.g. ata-MODEL_SERIAL, usb-VENDOR_MODEL_SERIAL-0:0
		}
	}
	add(WWN, readFile(block(disk, "wwid")))
	add(WWN, readFile(block(disk, "device", "wwid")))
	add(DiskSerial, readFile(block(disk, "device", "serial")))
	for _, uuid := range diskLinks(root, "by-uuid")[name] {
		add(FSUUID, uuid)
		add(VolumeSerial, volumeSerial(uuid))
	}
	partUUIDs := diskLinks(root, "by-partuuid")
	for _, layer := range chain {
		for _, uuid := range partUUIDs[layer] {
			add(PartUUID, uuid)
		}
	}
	for _, label := range diskLinks(root, "by-label")[name] {
		add(FSLabel, unescapeUdev(label))
	}
	return ids, nil
}

// blockChain returns the block devices under the filesystem mounted at
// mount, from the mounted one (sdb1, dm-0) down through device-mapper layers,
// and the whole disk holding the last one (sdb). Empty when mount is not the
// mount point of a whole filesystem or has no block device.
func blockChain(root, mount string) (chain []string, disk string, err error) {
	majmin, source, err := findMount(filepath.Join(root, "proc", "self", "mountinfo"), mount)
	if err != nil || majmin == "" {
		return nil, "", err
	}
	block := func(parts ...string) string {
		return filepath.Join(append([]string{root, "sys", "class", "block"}, parts...)...)
	}
	// /sys/dev/block knows real block devices; FUSE (ntfs-3g) and btrfs
	// report an anonymous device number, so fall back to the mount source.
	name := filepath.Base(readLink(filepath.Join(root, "sys", "dev", "block", majmin)))
	if name == "." && strings.HasPrefix(source, "/dev/") {
		name = filepath.Base(cmp.Or(readLink(filepath.Join(root, source)), source))
	}
	if name == "." {
		return nil, "", nil // tmpfs, network shares, ...: no physical identity
	}
	chain = []string{name}
	for len(chain) < 8 {
		slaves, _ := os.ReadDir(block(chain[len(chain)-1], "slaves"))
		if len(slaves) != 1 {
			break
		}
		chain = append(chain, slaves[0].Name())
	}
	disk = chain[len(chain)-1]
	if _, err := os.Stat(block(disk, "partition")); err == nil {
		disk = filepath.Base(filepath.Dir(readLink(block(disk))))
	}
	return chain, disk, nil
}

// DiskOf returns the whole-disk device (/dev/sdb) under the filesystem
// mounted at mount, for smartctl; "" when it has none.
func DiskOf(mount string) (string, error) {
	path, err := filepath.EvalSymlinks(mount)
	if err != nil {
		return "", err
	}
	_, disk, err := blockChain(cmp.Or(os.Getenv("COLDSHELF_DEVICE_ROOT"), "/"), path)
	if err != nil || disk == "" {
		return "", err
	}
	return "/dev/" + disk, nil
}

// MountOf returns where the block device dev (/dev/sdb1, or a
// /dev/disk/by-* link to it) is mounted as a whole filesystem; "" when it is
// not mounted.
func MountOf(dev string) (string, error) {
	root := cmp.Or(os.Getenv("COLDSHELF_DEVICE_ROOT"), "/")
	name := func(path string) string {
		for range 8 { // follow /dev/disk/by-* links (relative to the fake root in tests)
			target := readLink(filepath.Join(root, path))
			if target == "" {
				break
			}
			path = strings.TrimPrefix(target, filepath.Clean(root))
		}
		return filepath.Base(path)
	}
	want := name(dev)
	file, err := os.Open(filepath.Join(root, "proc", "self", "mountinfo"))
	if err != nil {
		return "", err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		separator := slices.Index(fields, "-")
		if separator < 6 || separator+2 >= len(fields) || fields[3] != "/" {
			continue
		}
		if source := unescapeOctal(fields[separator+2]); strings.HasPrefix(source, "/dev/") && name(source) == want {
			return unescapeOctal(fields[4]), nil
		}
	}
	return "", lines.Err()
}

// findMount returns the major:minor and source of the last (topmost) mount
// whose mount point is exactly mount; "" when mount is not a mount point, or
// mounts only part of its filesystem (root field not "/": a bind mount of a
// subdirectory, a btrfs subvolume), whose identity would be the whole
// volume's.
func findMount(mountinfo, mount string) (majmin, source string, err error) {
	file, err := os.Open(mountinfo)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		// id parent major:minor root mount-point options [optional...] - fstype source super-options
		fields := strings.Fields(lines.Text())
		separator := slices.Index(fields, "-")
		if separator < 6 || separator+2 >= len(fields) || unescapeOctal(fields[4]) != mount {
			continue
		}
		majmin, source = fields[2], unescapeOctal(fields[separator+2])
		if fields[3] != "/" {
			majmin = ""
		}
	}
	return majmin, source, lines.Err()
}

// diskLinks maps a device name (sdb1) to the names of the symlinks pointing
// at it in /dev/disk/<dir>.
func diskLinks(root, dir string) map[string][]string {
	path := filepath.Join(root, "dev", "disk", dir)
	entries, _ := os.ReadDir(path)
	links := make(map[string][]string)
	for _, entry := range entries {
		if target := readLink(filepath.Join(path, entry.Name())); target != "" {
			links[filepath.Base(target)] = append(links[filepath.Base(target)], entry.Name())
		}
	}
	return links
}

// volumeSerial derives the Windows volume serial from a FAT/exFAT ("1234-ABCD")
// or NTFS (16 hex digits; Windows shows the low 32 bits) UUID, so a drive
// cataloged on Windows is recognized on Linux.
func volumeSerial(uuid string) string {
	hex := strings.ToUpper(strings.Replace(uuid, "-", "", 1))
	if _, err := strconv.ParseUint(hex, 16, 64); err != nil {
		return ""
	}
	switch {
	case len(uuid) == 9 && uuid[4] == '-':
	case len(uuid) == 16:
		hex = hex[8:]
	default:
		return ""
	}
	return hex[:4] + "-" + hex[4:]
}

func readLink(path string) string {
	target, err := os.Readlink(path)
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	return target
}

func readFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// unescapeOctal decodes mountinfo's \040-style escapes.
func unescapeOctal(value string) string {
	return unescape(value, `\`, 3, 8)
}

// unescapeUdev decodes udev's \x20-style escapes in /dev/disk names.
func unescapeUdev(value string) string {
	return unescape(value, `\x`, 2, 16)
}

func unescape(value, prefix string, digits, base int) string {
	var out strings.Builder
	for {
		before, after, found := strings.Cut(value, prefix)
		out.WriteString(before)
		if !found {
			return out.String()
		}
		if len(after) >= digits {
			if code, err := strconv.ParseUint(after[:digits], base, 8); err == nil {
				out.WriteByte(byte(code))
				value = after[digits:]
				continue
			}
		}
		out.WriteString(prefix)
		value = after
	}
}
