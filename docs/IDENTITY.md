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

Only a **mount point** has an identity. Scanning a folder inside a mounted
volume records nothing, so several folders of one disk can be cataloged as
separate drives without tripping the checks below.

## The check

Before `verify`, and before `scan` (a rescan with `--drive`, or a new drive),
the mount's identities are compared with the catalog:

- **Volume identities decide first** (`fs_uuid`, `part_uuid`,
  `volume_serial`). Disk identities (`wwn`, `disk_serial`) decide only when no
  volume identity can be compared, because one disk can hold several
  cataloged partitions.
- **match**: an identity of the mount belongs to this drive only. Verify then
  skips its top-level-entries check: a drive that is proven to be the right
  one gets its missing files reported instead of being refused.
- **other_drive**: an identity of the mount belongs to another drive. Verify
  and a rescan refuse ("is not drive X"); a new scan refuses ("is already
  cataloged as drive X; rescan it with --drive").
- **mismatch**: the drive has recorded identities of a kind the mount also
  reports, and none match. Verify and a rescan refuse.
- **unknown**: nothing comparable (no identity recorded yet, a label only, an
  unsupported system, a folder rather than a mount point). Verify falls back
  to the top-level-entries check; scans proceed.

`--force-identity` (on `scan` and `verify`, `force_identity` in the scan API)
proceeds anyway. Verify still applies the top-level-entries check when the
identity did not match.

## Conflicts

The same value recorded on two drives is a **conflict**: a disk cloned with
`dd` (same filesystem and partition UUIDs), or a cheap USB adapter that
reports one serial for every disk behind it. ColdShelf never merges drives.
A conflicting value is shown in `coldshelf identity`, in the API and, in the
alarm colour, in the drive page of the web UI, and it is never used to decide
which drive is mounted. The other identities (for example the clone's own
disk WWN) still tell the copies apart.

The usual way a conflict appears: you scan a clone as a new drive, ColdShelf
refuses because the clone carries the original's UUID, and you rerun the scan
with `--force-identity`.

## Commands

```console
coldshelf identity "Archive 03"
coldshelf identity "Archive 03" --path /media/archive03 --json
```

Without `--path` it lists the recorded identities with the dates they were
first and last seen, and any conflicts. With `--path` it also identifies that
mount and prints the verdict verify and scan would act on; it exits 2 when
they would refuse the mount. `GET /api/drives/{id}/identity` returns the
recorded identities and the number of conflicts.

Identities are fork tables: `import-catalog` does not copy them, and the next
successful scan or verify on the importing computer records them again.

`COLDSHELF_DEVICE_ROOT` replaces `/` for `/proc`, `/sys` and `/dev` when
reading identities on Linux. It exists for tests; leave it unset.
