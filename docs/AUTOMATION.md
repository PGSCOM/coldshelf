# Automation: an always-on box and hooks

`coldshelf auto` is meant for a small always-on machine (a Raspberry Pi, a
home server) that checks each archive drive when you plug it in: it notes the
connection, can read SMART, and verifies the drive when its policy says a
verification is due. Hooks tell you what happened.

ColdShelf never mounts anything. The machine mounts the drive read-only (the
units in `contrib/pi/` use `systemd-mount`), then runs `coldshelf auto`.

## The command

```console
coldshelf auto (--mount PATH | --device /dev/sdXN) [--smart [--smart-type sat]] \
  [--verify-due] [--max-rate RATE] [--hook EXE]... [--hooks-dir DIR] [--db PATH]
```

1. `--device` (Linux) looks up where that partition, or a `/dev/disk/by-*`
   link to it, is mounted as a whole filesystem, in `/proc/self/mountinfo`.
   Not mounted: an error.
2. The drive is identified by its physical identity only (filesystem UUID,
   partition UUID, volume serial; see [IDENTITY.md](IDENTITY.md)), never by
   its name or contents.
   - **Unknown drive** (no identity recorded for any drive): nothing is
     written to the catalog, an `unknown_drive` event goes to the hooks, and
     the exit status is 0. A drive cataloged before identities were
     recorded, or on Windows or macOS, also shows up here: record its
     identity with `coldshelf identity DRIVE --path MOUNT --adopt --yes`
     instead of scanning it again as a new drive. Otherwise catalog it with
     `coldshelf scan`.
   - An identity shared by several drives (clones), or a disk serial or WWN
     that is not the one recorded: an error, nothing verified.
   - **Known drive**: a `connected` drive event is recorded.
3. `--smart` reads SMART with smartctl (read-only, as `coldshelf smart`) from
   the whole disk under the mount, and stores the report. If smartctl is
   missing, needs root, or the USB bridge hides SMART, the run reports it
   (`error` event with `"stage": "smart"`) and goes on.
4. `--verify-due` verifies the drive if `coldshelf due` would list it for a
   reason other than "problems" alone: never verified, overdue, the last run
   unfinished or failed, or a clock-skewed date. An unfinished run of the
   latest snapshot is resumed. A drive that another process is verifying or
   restoring from is skipped, with a drive event and a `verify_skipped` hook
   event. A drive whose only reason is problems found by its last complete
   run is not re-read on every plug-in; verify it by hand once you have dealt
   with them.
5. `auto` never creates a catalog: the file given by `--db` must exist.
   While another process holds the catalog's write lock (a running scan),
   the run is skipped: a `verify_skipped` event without `drive`, exit 0.

Exit status: 0 when done (also for an unknown drive, a drive not due, or a
skipped verification), 2 when a verification found problem files, 1 on an
error (including an interrupted verification, which the next plug-in
resumes).

## Hooks

Each `--hook` executable (a path, never a name looked up in `PATH`), then every executable regular file of
`--hooks-dir` in name order (hidden files and names ending in `~` skipped),
runs once per event:

- with the event as one JSON object and a newline on stdin;
- without a shell (the path is executed directly);
- with only `PATH=/usr/local/bin:/usr/bin:/bin`, `LANG=C.UTF-8` and
  `COLDSHELF_EVENT=<event>` in its environment;
- with 30 seconds to finish; then it is killed with its whole process group
  (Unix), so its children go too.

Its output goes to ColdShelf's stderr (the journal under systemd). A hook
that fails, hangs or is missing is logged and never changes the result of
the run.

| `event` | When | Extra fields |
|---|---|---|
| `unknown_drive` | the mount belongs to no cataloged drive | `identities` |
| `connected` | a known drive was identified | `drive` |
| `smart_warning` | the stored SMART report has warnings | `drive`, `report_id`, `warnings` |
| `verify_skipped` | the drive is busy (another verify or restore), or the catalog is (a scan) | `drive` (not for a busy catalog), `reason` |
| `verify_finished` | a verification completed | `drive`, `run_id`, `status`, `files_ok`, `files_corrupt`, `files_modified`, `files_missing`, `files_unreadable`, `files_unhashed`, `bytes_read` |
| `verify_problems` | the same, sent after it when problems > 0 | as `verify_finished` |
| `error` | the run or a step of it failed | `message`, and `drive` and `stage` when known |

Every event also has `event`, `at` (UTC, RFC 3339), `mount` and `device` (as
given). `drive` is `{"id": ..., "name": ...}`. Example:

```json
{"at":"2026-12-01T10:12:03Z","device":"/dev/sdb1","drive":{"id":"drv_...","name":"Archive 03"},"event":"verify_finished","files_corrupt":0,"files_missing":0,"files_modified":0,"files_ok":18234,"files_unhashed":0,"files_unreadable":0,"bytes_read":1830920110592,"mount":"/media/coldshelf/sdb1","run_id":12,"status":"complete"}
```

`contrib/pi/notify-example.sh` is a starting point.

## Raspberry Pi setup (`contrib/pi/`)

```console
sudo useradd --system --home-dir /var/lib/coldshelf --shell /usr/sbin/nologin coldshelf
sudo install -m 755 coldshelf /usr/local/bin/coldshelf     # GOOS=linux GOARCH=arm64 build
sudo install -d -o coldshelf -g coldshelf -m 700 /var/lib/coldshelf
sudo install -d -m 755 /etc/coldshelf/hooks.d
sudo install -m 644 contrib/pi/99-coldshelf.rules /etc/udev/rules.d/
sudo install -m 644 contrib/pi/coldshelf-auto@.service contrib/pi/coldshelf-due.* /etc/systemd/system/
sudo udevadm control --reload && sudo systemctl daemon-reload
sudo systemctl enable --now coldshelf-due.timer
```

Copy your catalog to `/var/lib/coldshelf/catalog.db` (owned by `coldshelf`),
or catalog the drives on the Pi with `sudo -u coldshelf coldshelf scan ...`.

- `99-coldshelf.rules` starts `coldshelf-auto@sdb1.service` when a USB
  partition with a filesystem appears, and asks udisks to leave it alone.
- `coldshelf-auto@.service` skips a partition that is already mounted
  (the Pi's own USB boot disk at boot; the udev rule explains how to
  exclude the boot disk by its partition table UUID). It sets the partition
  and its disk read-only in the kernel (`blockdev --setro`), so nothing can
  write to them, not even an ext4 or XFS journal replay; mounts the
  partition read-only (`ro,noatime,nosuid,nodev,noexec`) at
  `/media/coldshelf/sdb1` with `systemd-mount --fsck=no` (no automatic
  repair); runs
  `coldshelf auto` as the unprivileged `coldshelf` user with systemd
  sandboxing, and unmounts afterwards. Unplugging the drive stops the unit:
  the verification ends interrupted and resumes at the next plug-in. A
  drive that was not cleanly unmounted (a dirty ext4 journal) fails to
  mount: check it by hand, ideally on an image, never automatically. On
  NTFS or exFAT add `uid=coldshelf` to the mount options; on ext4 or
  similar, files the `coldshelf` user cannot read are reported unreadable.
- `coldshelf-due.timer` writes the weekly `coldshelf due --within 30` report
  to the journal (`journalctl -u coldshelf-due`).

SMART is off in the unit: smartctl needs root, and the service user has no
privileges. To store SMART too, run smartctl as root and pipe its output, for
example from a root `ExecStartPost=+` line:
`smartctl --json -a -d sat /dev/sdb | coldshelf smart DRIVE --from-json - --db ...`
(or run `coldshelf auto --smart` as root if you accept that).

## Is the Pi fast enough to verify?

Verification reads every byte and computes SHA-256. A USB 3 HDD reads about
150 to 250 MB/s, so the CPU must hash at least that fast or the Pi, not the
disk, sets the pace.

- **Raspberry Pi 5** (Cortex-A76) has the ARMv8 SHA-2 instructions, which
  Go's SHA-256 uses: it hashes far faster than any HDD.
- **Raspberry Pi 4** (Cortex-A72 in the BCM2711) has no crypto extensions:
  SHA-256 runs in plain software, likely slower than the disk, so a large
  drive takes noticeably longer than on a PC and the CPU runs hot for hours.

Measure it on your Pi before trusting it as your verifier. Build the
benchmark on any machine, copy it over, and run it:

```console
GOOS=linux GOARCH=arm64 go test -c -o scanner.test ./internal/scanner
./scanner.test -test.run '^$' -test.bench FullHash
```

The MB/s column is the hashing ceiling. Below your disk's read speed, plan
for longer verifications (and good cooling), or use `--max-rate` to keep the
Pi cool at the cost of time.
