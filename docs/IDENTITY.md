# Drive identity

A drive's catalog ID is random and its mount path changes from one computer to
the next, so neither proves which physical disk is plugged in. ColdShelf
records the physical identity of a drive's mount point every time a scan or a
verification of it succeeds, and checks it before the next one.

## What is recorded

| Kind | Source | Decides? |
|---|---|---|
| `wwn` | Linux: `/dev/disk/by-id/wwn-*`, sysfs `wwid` of the disk | yes (disk) |
| `disk_serial` | Linux: the other `/dev/disk/by-id` names of the disk (`ata-MODEL_SERIAL`, `usb-…`, `nvme-…`), sysfs `device/serial` | yes (disk) |
| `fs_uuid` | Linux: `/dev/disk/by-uuid` | yes (volume) |
| `part_uuid` | Linux: `/dev/disk/by-partuuid` | yes (volume) |
| `volume_serial` | Windows: `GetVolumeInformationW`. Linux derives it from a FAT, exFAT or NTFS UUID, so a drive cataloged on Windows is recognized on Linux | yes (volume) |
| `fs_label` | Linux: `/dev/disk/by-label`; Windows: the volume label | never: a hint only |

On Linux the mount is matched in `/proc/self/mountinfo`, so FUSE mounts
(ntfs-3g) and device-mapper layers (LUKS, LVM) are followed down to the
physical disk. macOS and other systems report no identity yet.

Only the **mount point of a whole filesystem** has an identity. A folder
inside a mounted volume, a bind mount of a subdirectory (OpenMediaVault
`/export/<name>`, Docker volumes) and a btrfs subvolume other than the top
record nothing and are never checked, so several folders of one disk can be
cataloged as separate drives. On Windows, network shares (UNC paths and
mapped letters) and `subst` letters have no identity either: they would
report the serial of the server's or host's volume.

## The check

Before `verify`, and before `scan` (a rescan with `--drive`, or a new drive),
the mount's identities are compared with the catalog. Identity can only
**refuse** a mount or **add confidence**; it never replaces verify's
top-level-entries check, which runs after every identity verdict.

- **Volume identities** (`fs_uuid`, `part_uuid`, `volume_serial`) can match a
  drive or point at another one:
  - **match**: an identity of the mount belongs to this drive only.
  - **other_drive**: an identity of the mount belongs to another drive.
    Verify and a rescan refuse ("is not drive X"); a new scan refuses ("is
    already cataloged as drive X; rescan it with --drive").
  - **mismatch**: the drive recorded a volume identity of a kind the mount
    also reports, and none match. Verify and a rescan refuse.
- **Disk identities** (`wwn`, `disk_serial`) can only refuse: when the drive
  recorded values of a disk kind the mount also reports and none is the
  mount's, the verdict is **mismatch**, even if a UUID matched. That is how a
  `dd`/Clonezilla clone, which carries the original's UUIDs on another disk,
  is told apart. Disk identities never match and never point at another
  drive, because one disk can hold several cataloged partitions and some USB
  adapters report one serial for every disk.
- **unknown**: nothing comparable (no identity recorded yet, a label only, an
  unsupported system, not a whole-filesystem mount point). Scans proceed.

Overriding a refusal: `--force-identity` on `scan` and `verify`, or
`"force_identity": true` in the scan and verify APIs (the drive view offers
**Verify anyway** after an identity refusal). A forced run never records the
mount's identities, so it cannot teach a drive another disk's identity.
Moving a drive to an enclosure that reports a different WWN or serial is
refused as a mismatch; adopt the new identity once instead of forcing every
run (see below).

## Conflicts

The same volume identity recorded on two drives is a **conflict** (a clone).
ColdShelf never merges drives. A conflicting value is shown in
`coldshelf identity`, in the API (`"conflict": true`) and, in the alarm
colour, in the drive page of the web UI, and it is never used to decide which
drive is mounted. A disk identity shared by two drives (two partitions of one
disk) is shown as "same disk as" and is not a conflict.

## Commands

```console
coldshelf identity "Archive 03"
coldshelf identity "Archive 03" --path /media/archive03 --json
coldshelf identity "Archive 03" --path /media/archive03 --adopt [--yes]
```

Without `--path` it lists the recorded identities with the dates they were
first and last seen, and any conflicts. With `--path` it also identifies that
mount and prints the verdict verify and scan would act on; it exits 2 when
they would refuse the mount. `GET /api/drives/{id}/identity` returns the
recorded identities and the number of conflicts.

### Adopting a new enclosure

```console
coldshelf identity "Archive 03" --path /media/archive03 --adopt        # dry run
coldshelf identity "Archive 03" --path /media/archive03 --adopt --yes  # record
```

`--adopt` records the mount's current identities for the drive. It refuses a
mount whose identity belongs to another drive, a mount that is not the mount
point of a whole filesystem, and a mount that fails verify's top-level-entries
check against the drive's latest snapshot. Without `--yes` it only lists the
values it would add. Values recorded before are never removed: any value ever
recorded for a drive is accepted, so the drive also keeps working in its old
enclosure. Adopt only the same disk: a `dd` clone passes these checks too.

Identities are fork tables: `import-catalog` does not copy them, and the next
successful scan or verify on the importing computer records them again.

`COLDSHELF_DEVICE_ROOT` replaces `/` for `/proc`, `/sys` and `/dev` when
reading identities on Linux. It exists for tests; when it is set, every
identity read prints a warning on stderr. A failure to read an identity also
prints a one-line warning, and the check falls back to "unknown".
