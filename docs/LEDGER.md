# Fixity ledger and snapshot retention

Every scan stores a full snapshot: one row per file and folder. Rescanning a
10 TB drive every few months keeps every one of those rows forever, although
almost nothing changes between scans. The fixity ledger keeps the history
that matters (what content each path held, and since when) in a compact form,
so old snapshots can be deleted without losing it.

```console
coldshelf ledger build                          # fold every drive
coldshelf history "Archive 01" Photos/2019/IMG_0001.CR2
coldshelf prune "Archive 01" --keep-last 3      # dry run: lists what it would delete
coldshelf prune "Archive 01" --keep-last 3 --keep-within 365 --yes
```

## The ledger

`ledger build [DRIVE]` folds each drive's complete snapshots into the ledger,
oldest (lowest snapshot id) first. The ledger has one row per *run* of
identical content at a path: the same hash, size and modification time in
consecutive folded snapshots. A file that never changes is one row however
many times the drive is scanned; a file edited twice is three rows. A path
that disappears and comes back starts a new run, so a gap between two runs
means the path was absent (or not a file) in the snapshots between them.

- Only files are folded, not folders or symlinks. The hash is stored as the
  scan recorded it: a run with a quick fingerprint or no hash is not proof of
  anything, and changing the hash mode between scans starts a new run.
- Only **complete** snapshots are folded. Failed snapshots are skipped. A
  snapshot still scanning (running or interrupted) stops the fold: it and
  every later snapshot wait until that scan completes or fails, because a
  resumed scan may still complete and must not be skipped.
- A fold commits in batches of 5000 entries and is idempotent. An
  interrupted build (Ctrl-C, a crash) continues where it stopped, and
  running it twice changes nothing.
- A snapshot that completed *before* the newest folded one (an older catalog
  imported late gets the highest id) is not folded: appending it would
  make old content the newest run and show a false revert. The build skips
  it, reports it (`out_of_order` in `--json`) and prune keeps it. `history`
  after a build does not show it.
- The ledger survives prune: it stores each run's first and last snapshot id
  and their scan times, and those ids stay meaningful after the snapshots are
  deleted.

`history DRIVE PATH` prints the runs of one path, oldest first, combining the
ledger with the complete snapshots not folded yet, so it is correct before
any `ledger build`. PATH is relative to the drive root, with `/` separators.
It exits 1 when the path was never a file in a complete snapshot.

## Prune

`prune DRIVE --keep-last N` is a dry run unless `--yes`: it lists every
complete snapshot of the drive, what would be deleted, why each other one is
kept, and the entries the deletion would free. It writes nothing.

With `--yes`, prune:

1. folds the drive's snapshots into the ledger;
2. plans again;
3. writes a verified backup next to the catalog,
   `<catalog>-pre-prune-<UTC time>.db` (the same code as `coldshelf backup`:
   integrity and foreign-key checked, never overwrites a file), unless
   `--no-backup`. If the backup fails, nothing is deleted;
4. deletes each planned snapshot with its entries, their search (FTS) rows and
   its scan errors.

Only complete snapshots are ever candidates. Prune keeps:

- the drive's latest snapshot, always;
- the `--keep-last` N most recent complete snapshots (N at least 1), and
  those completed in the last `--keep-within` days;
- any snapshot referenced by a verify run or a restore run (including tape
  read orders and per-file results, which hang off those runs), by a scan run
  that is not complete, or by a `migrate retire` event (the two snapshots its
  migration check compared, on either drive);
- any snapshot not folded into the ledger (a snapshot after one still
  scanning).

Scanning and failed snapshots are never touched; scans already drop the
entries of their own failed attempts. Each snapshot is checked again in the
transaction that starts its deletion, so a verify started meanwhile keeps it.

Deleting a snapshot also drops rows that belong only to it: its scan errors,
its completed scan run, and its `import-catalog` record. The record's
digest moves to a tombstone, so importing the same source catalog again
skips that snapshot and reports it as previously pruned. Projects refer to
drives and folders, not snapshots, and are not affected.

A snapshot's entries are deleted in batches. The snapshot is first marked
`failed` with the failure "pruned: coldshelf prune is deleting this
snapshot", so an interrupted prune never leaves a half-emptied snapshot that
reads as complete, and the next prune of the drive finishes it. An upstream
ColdShelf binary still opens the catalog after a prune (integrity and foreign
keys check clean).

### Disk space

SQLite reuses the freed pages for new scans but does not shrink the file.
Prune never compacts it: `VACUUM` rewrites the whole catalog and needs as much
free space again. To compact, stop every coldshelf process and run
`sqlite3 coldshelf.db VACUUM`, or write a compact copy with
`coldshelf backup --out FILE` and put that copy in place of the catalog.
