# Verifying a drive

`coldshelf verify` re-reads every fully hashed file on a mounted drive and
compares it with the drive's reference snapshot. It is a scrub: it detects
bit rot, accidental edits and lost files while you still have other copies.

## What it proves, and what it does not

- It **detects; it never repairs.** Restoring a damaged file means copying a
  good copy from another drive, which `coldshelf restore` does with the same
  checks (see [RESTORE.md](RESTORE.md)).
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
another drive or a clone on another disk, unless you pass `--force-identity`.
A successful verify that was not forced records that identity. Whatever the
identity says, verify then checks that the mount looks like that drive: at
least half of the snapshot's top-level entries must exist under the mount.
Names that
operating systems create on almost every volume (`lost+found`,
`System Volume Information`, `$RECYCLE.BIN`, `.Trash*`, `.Spotlight-V100`,
`.DS_Store`, `Thumbs.db` and similar) are ignored for this check unless the
snapshot has nothing else at the top level. Otherwise verify refuses, lists a
few absent names, and records nothing. If you reorganised the top level since
the last scan, rescan first.

Progress (files checked and bytes read, against the reference's file count
and the size of its fully hashed files) goes to stderr; `--json` prints the
run and its results instead of the summary.

`--max-rate RATE` caps reads at RATE bytes per second, for example `50M`,
`1G` or `800KiB/s` (K, M, G, T are powers of 1000; Ki, Mi, Gi, Ti powers of
1024; the minimum is `1Ki`). It leaves bandwidth for other work on the same
disk or USB bus. `coldshelf scan --max-rate` limits hashing the same way.

`--order tape` reads files in the order they sit on an LTFS tape instead of
path order, so an LTO drive streams instead of seeking; see
[TAPE.md](TAPE.md).

### From the web UI

The drive view of `coldshelf serve` has a **Mounted at** field and a
**Verify drive** button (**Resume verification** when the latest run was
interrupted, with **Start a new run** beside it). The same checks as the CLI
run before anything is read, including the physical identity check, and a
refusal is shown under the field. Only after an identity refusal does the view
offer **Verify anyway**, the UI form of `--force-identity`: like the CLI flag,
the top-level entries check still applies and the mount's identity is not
recorded. A verify started from the UI that completes without it records the
identity exactly like the CLI. While it
runs, the view shows the file being read, files and bytes checked, and a
**Stop** button: the run ends interrupted and can be resumed later. Stopping
the server interrupts a running verification the same way.

The API behind it, loopback only like the rest:

| Request | Effect |
|---|---|
| `POST /api/drives/{id}/verifications` with `{"mount_path": "/mnt/a", "resume": false, "max_rate": "50M", "force_identity": false}` | 202 and a job; 400 if refused (wrong mount, nothing to resume, no full hashes; `"identity_refused": true` when the physical identity refused it, which `force_identity` overrides); 409 if the drive is already being verified, a scan is running or the catalog is locked by another writer; 503 while the server shuts down |
| `GET /api/jobs`, `GET /api/jobs/{id}` | Jobs of this server process; a verify job carries `run_id` and `verify` progress (`files`, `bytes`, `prior_files`, `prior_bytes`, `total_files`, `total_bytes`) |
| `POST /api/jobs/{id}/cancel` | Stops a scan or a verification: both end `interrupted` and can be resumed; a stopped scan never replaces the latest snapshot (see [SCANNING.md](SCANNING.md)) |

The server runs one scan at a time and no verification while a scan runs, and
no process verifies a drive that another process is scanning: one sequential
reader per disk.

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
equal those of an uninterrupted one.

If a batch cannot be committed (for example, a scan holds the catalog's write
lock), verify stops. It then tries twice more to mark the run interrupted at
its last committed file, so `--resume` works right away. If the catalog stays
locked, the run keeps its last committed state and stays locked (see below)
for up to 5 minutes. Starting a verify while another writer holds the catalog
fails with "the catalog is locked" (HTTP 409 from the API).

### One verify per drive

Only one process verifies a drive at a time, whether it is the CLI, a second
CLI or `coldshelf serve`. A running verify writes a heartbeat to the catalog
at least every 30 seconds (each committed batch, and periodically while one
large file is read). While a drive's running run has a heartbeat newer than
5 minutes, a new or resumed verify of that drive is refused ("already being
verified"). A running run without a heartbeat for 5 minutes, or with one
stamped more than 5 minutes in the future (the clock was ahead and then
corrected), is treated as abandoned (the process was killed or hung): a new
run marks it interrupted, and `--resume` continues it. If a process that was
presumed dead wakes up, it notices on its next heartbeat or commit that the
run has a new owner and stops without writing. With `--max-rate`, reads are
split so each throttle wait stays near a second, and heartbeats keep flowing
at any rate. A live `coldshelf restore` from the drive (see
[RESTORE.md](RESTORE.md)) blocks a verify the same way, and the other way
round.

The drive view shows when another process holds the drive and checks again
every 15 seconds instead of offering Resume.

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
