# Verifying a drive

`coldshelf verify` re-reads every fully hashed file on a mounted drive and
compares it with the drive's reference snapshot. It is a scrub: it detects
bit rot, accidental edits and lost files while you still have other copies.

## What it proves, and what it does not

- It **detects; it never repairs.** Restoring a damaged file means copying a
  good copy from another drive by hand.
- It **never writes to the drive.** Files are opened read-only and nothing is
  renamed, touched or deleted. On Linux, files you own are read with
  `O_NOATIME`, so even access times stay unchanged. The reference hashes in
  the catalog are never rewritten; each run only records its own results.
- **Only `sha256:` hashes can be verified.** Files scanned with `--hash none` or
  `--hash quick`, files whose hash failed during the scan, and snapshots
  imported without `--trust-full-hashes` have no full hash. Such files are
  counted as *unhashed* and never read. Verify refuses outright when the
  reference has no full hash at all. Scan the drive with
  `coldshelf scan PATH --drive DRIVE --hash full` first.
- A file that verifies OK matched its stored SHA-256 at the time of the run.
  That says nothing about files added after the reference scan: verify walks
  the catalog, not the disk.

## Mount read-only

Verification reads every byte, so mount the drive read-only to rule out any
write by anything else on the system:

```console
# Linux
sudo mount -o ro,noatime /dev/sdX1 /mnt/archive03
```

On macOS, `diskutil mount readOnly /dev/diskXsY`. On Windows, a drive can be
set read-only with `diskpart` (`attributes volume set readonly`).

## Running it

```console
coldshelf verify "Archive 03" --path /mnt/archive03
```

The reference is the drive's latest complete snapshot. Before reading
anything, verify checks the mount's physical identity (disk WWN or serial,
filesystem UUID; see [IDENTITY.md](IDENTITY.md)) and refuses a mount that is
another drive, unless you pass `--force-identity`. A successful verify records
that identity. When the identity is unknown (nothing recorded yet, an
unsupported system, a folder rather than a mount point) or forced, verify also
checks that the mount looks like that drive: at least half of the snapshot's
top-level entries must exist under the mount. Names that
operating systems create on almost every volume (`lost+found`,
`System Volume Information`, `$RECYCLE.BIN`, `.Trash*`, `.Spotlight-V100`,
`.DS_Store`, `Thumbs.db` and similar) are ignored for this check unless the
snapshot has nothing else at the top level. Otherwise verify refuses, lists a
few absent names, and records nothing. If you reorganised the top level since
the last scan, rescan first.

Progress (files checked and bytes read) goes to stderr; `--json` prints the
run and its results instead of the summary.

| Outcome | Meaning | Recorded |
|---|---|---|
| ok | Same size and same SHA-256. The modification time is not required to match: FAT volumes and cross-OS copies shift it by whole hours | counter |
| corrupt | Same size and modification time, different SHA-256: likely bit rot | row with expected and actual hash |
| modified | The size changed; or the content and the modification time both changed; or the path is no longer a regular file (pipes, sockets and devices are never opened) | row, with the actual hash when readable |
| missing | The file is gone and the mount is still the same, readable directory | row |
| unreadable | Any other error while inspecting, opening or reading | row with the error message |
| unhashed | No `sha256:` hash in the reference; not verified | counter only, never read |

Past runs and their problem files are shown in the drive view of
`coldshelf serve`, and through `GET /api/drives/{id}/verifications` and
`GET /api/verifications/{id}/results`.

## Interrupting and resuming

Progress is committed every 256 files or 2 seconds. Ctrl+C (or SIGTERM)
commits the files already finished and marks the run **interrupted**.

If the mount disappears or is replaced during a run (a cable pulled, another
drive mounted at the same path), the run is also marked interrupted, with
"drive root unavailable" as the reason. Results from the uncommitted batch are
discarded, so an unplugged drive never produces false *missing* or
*unreadable* files, while every committed batch stays valid. Reconnect the
drive and continue:

```console
coldshelf verify "Archive 03" --path /mnt/archive03 --resume
```

`--resume` only continues the drive's **latest** run, and only if it is
running or interrupted; once a newer run exists, older ones are never resumed.
A resumed run checks the mount again, continues after its last committed path
and uses the same reference snapshot it started with (verify warns when the
drive has a newer snapshot). The totals of an interrupted and resumed run
equal those of an uninterrupted one. Starting a new run without `--resume`
marks an older running run of the same drive as interrupted.

If a batch cannot be committed (for example, a scan holds the catalog's write
lock), verify stops; the run keeps its last committed state and can be
resumed later.

Do not run two verifies of the same drive at the same time: there is no
process lock yet. A process whose run was finished or replaced by another one
stops without changing it.

## File names and Unicode

Paths are looked up byte for byte. Linux and Windows treat differently
normalised Unicode names (NFC `é` vs NFD `e` + combining accent) as different
files, so a catalog made from NFC names checked against a disk that stores NFD
names (or the reverse, typically after copying through macOS) reports those
files as missing. APFS and HFS+ are normalisation-insensitive, so this does not
happen when verifying on macOS.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Complete; every file was verified OK |
| 2 | Complete, but corrupt, modified, missing or unreadable files were found, or some files have no full hash and could not be verified (pass `--allow-unhashed` to accept those) |
| 1 | Interrupted (including a lost drive) or refused, or a usage error |

## Scheduling

Run it when the drive is connected, for example monthly from cron. Status 2
needs your attention just as much as 1:

```cron
# m h dom mon dow
0 3 1 * * coldshelf verify "Archive 03" --path /mnt/archive03 --json > "$HOME/verify-archive03.json" || echo "verify exited $?" | mail -s "ColdShelf verify" you@example.com
```

A systemd timer for a drive that is permanently attached:

```ini
# ~/.config/systemd/user/coldshelf-verify-archive03.service
[Unit]
Description=Verify Archive 03 with ColdShelf
RequiresMountsFor=/mnt/archive03

[Service]
Type=oneshot
ExecStart=%h/bin/coldshelf verify "Archive 03" --path /mnt/archive03
```

```ini
# ~/.config/systemd/user/coldshelf-verify-archive03.timer
[Unit]
Description=Monthly ColdShelf verification of Archive 03

[Timer]
OnCalendar=monthly
Persistent=true

[Install]
WantedBy=timers.target
```

```console
systemctl --user enable --now coldshelf-verify-archive03.timer
```

A failed unit (exit 1 or 2) shows up in `systemctl --user --failed`.
