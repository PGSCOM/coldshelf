# Moving an old drive to a new one

`coldshelf migrate` moves the contents of an aging drive to a new one and
proves the move before the old drive stops counting as a copy. Nothing is
ever deleted, renamed or overwritten, on either drive.

```console
coldshelf scan /mnt/archive03 --drive "Archive 03" --hash full  # fresh scan of OLD
mkdir /mnt/new/archive03                                       # NEW_MOUNT, or a folder on it
coldshelf migrate copy "Archive 03" --path /mnt/archive03 --dest /mnt/new/archive03
coldshelf scan /mnt/new/archive03 --name "Archive 03b" --hash full
coldshelf verify "Archive 03b" --path /mnt/new/archive03       # optional
coldshelf migrate check "Archive 03" "Archive 03b"
coldshelf migrate retire "Archive 03" --replaced-by "Archive 03b"         # dry run
coldshelf migrate retire "Archive 03" --replaced-by "Archive 03b" --yes
```

## 0. Rescan the old drive

Copy and check both work from the old drive's latest *catalog* snapshot:
files added after that scan are never copied and the check cannot see them.
Rescan it right before the copy with
`coldshelf scan OLD_MOUNT --drive OLD --hash full`; `migrate check` prints
the date of the scan it compares. The scan must report no read errors (see
step 3).

## 1. Copy

`migrate copy OLD --path OLD_MOUNT --dest NEW_MOUNT[/DIR]` is
[`coldshelf restore`](RESTORE.md) of the whole drive: every file is checked
against the catalog's SHA-256 while it is written, an existing file is never
replaced, and an interrupted copy continues with `--resume`. It accepts
restore's `--resume`, `--allow-unhashed`, `--max-rate`, `--force-identity` and
`--json`, but no selection (`--prefix`, `--files-from`, `--project`): a
migration copies everything. The old drive must have a complete scan with
`--hash full`; files without a SHA-256 are not copied unless
`--allow-unhashed`, and then they cannot be checked in step 3 anyway, so
rescan the old drive with `--hash full` first.

## 2. Scan the new drive with full hashes

`coldshelf scan NEW_MOUNT --hash full` catalogs the new drive and reads every
file back from it. Scan the directory you copied into, so the paths match the
old drive's; if you scanned the whole new drive and the copy sits in a
folder, use `migrate check --any-path`. A quick or no-hash scan proves
nothing: its files count as *unhashed new*. `coldshelf verify` of the new
drive afterwards is optional; it reads everything once more.

## 3. Check

`migrate check OLD NEW [--any-path] [--limit N] [--json]` compares the old
drive's latest complete snapshot with the new drive's. Each file of the old
drive is:

| outcome | meaning |
|---|---|
| verified | on the new drive at the same relative path (or, with `--any-path`, anywhere) with the same `sha256:` |
| missing | not on the new drive |
| different | at the same path with another SHA-256 |
| unhashed old | no SHA-256 in the old drive's catalog: cannot be verified |
| unhashed new | on the new drive without a SHA-256: scan it with `--hash full` |
| unreadable old | the old drive's scan could not read this path (often a whole directory, so its files are in no snapshot): fix the cause, rescan the old drive |

Any read error in the old drive's scan fails the check, even when every
cataloged file is verified: what the scan could not read was never copied.
Read errors on the new drive show up as missing or unhashed new files.

Only SHA-256 values count; size and date never prove a copy. Directories,
symbolic links and files only on the new drive are ignored. The check also
prints what retiring the old drive would do to the copy counts (see
[POLICIES.md](POLICIES.md)): contents that would drop below the minimum
number of copies, and contents that would have no valid copy left.

Exit status: 0 when every file of the old drive is verified on the new one,
2 when any is not (or the old drive has no files), 1 on an error. The two
drives must be different physical disks: the check refuses the same drive
twice, and two drives that recorded the same WWN or disk serial
([IDENTITY.md](IDENTITY.md)). A clone with the old filesystem UUID on another
disk is accepted.

## 4. Retire

`migrate retire OLD --replaced-by NEW` is a dry run: it runs the check and
says what would change. With `--yes` it runs the check again and refuses
(exit 2) unless it passes, and refuses if either drive is rescanned between
that check and the change; then it marks the old drive retired, exactly like
`coldshelf policy OLD --retire --yes`, and records a `retired` event naming
the new drive (`replaced_by` in `coldshelf events OLD --json`). A retired
drive no longer counts as a copy and is never due for verification.

Retiring deletes nothing: the old drive's catalog, snapshots and history stay.
`coldshelf policy OLD --unretire` undoes it.

## Handling the drives

- Keep the old drive, unchanged and labeled, until the new drive has been
  verified at least once after the copy (`coldshelf verify NEW`), ideally
  after it has been unplugged and stored for a while.
- Mount the old drive read-only during the copy
  (`sudo mount -o ro,noatime /dev/sdX1 /mnt/archive03`).
- After retiring, wipe or reuse the old disk only when the data has its
  minimum number of copies elsewhere (`coldshelf redundancy`). If you reuse
  it, catalog it as a new drive; do not unretire it.
