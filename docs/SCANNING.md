# Scanning and resuming scans

A scan walks a mounted drive read-only and stores one snapshot of it: every
path with its size, modification time and, with `--hash quick` or `--hash full`,
a fingerprint. A full-hash scan of a multi-terabyte drive can take days, so a
scan commits in small batches and can be stopped and continued.

```console
coldshelf scan /mnt/archive --name Archive --hash full --exclude '*.tmp'
# Ctrl-C (or the machine sleeps, the process is killed, the server stops)
coldshelf scan /mnt/archive --drive Archive --hash full --exclude '*.tmp' --resume
```

## Batched commits

Entries are buffered in memory and written in one short transaction every 2,000
entries or every 2 seconds, whichever comes first. The catalog's write lock is
held only while a batch is written, never while the drive is read, so other
commands (`policy`, `smart`, `verify` of another drive, the web UI) keep working
during a long scan, and the SQLite WAL stays small (a scan of 200,000 small
files peaked at about 5 MiB of WAL instead of 36 MiB). A crash loses at most the
batch in memory; resuming reads those paths again.

## A partial snapshot is invisible

The snapshot keeps status `scanning` until the scan completes; only then, in the
same transaction as the last batch, does it become `complete` and the drive's
`latest_snapshot_id`. Until then nothing reads it: search and FTS, browsing,
diff, export, manifests, redundancy, projects, duplicates and the reference of
verify and restore all use complete snapshots (most of them only the drive's
latest). `coldshelf errors DRIVE` does show the read errors stored so far. An
upstream ColdShelf binary also reads only `latest_snapshot_id`; it can list a
partial snapshot's entries only when asked for that exact snapshot id through
its API.

## Resuming

`--resume` continues the drive's latest scan if it was interrupted:

- Only the latest scan of the drive can be resumed, and only if it is
  interrupted. A scan stopped with Ctrl-C, SIGTERM or the UI's Stop button is
  marked interrupted at once. A scan whose process died (kill -9, power loss)
  still looks running until its heartbeat (refreshed every 30 seconds) is 5
  minutes old; then it no longer holds the drive and `--resume` continues it.
- The path, `--hash` mode and `--exclude` patterns must be the ones the scan
  started with (the order of `--exclude` does not matter). Otherwise the resume
  is refused and nothing changes. `--max-rate` may differ.
- A resume walks the whole drive again and skips every path the snapshot
  already holds (a lookup per path, no file read). It does not resume "after the
  last path": the walk order is per directory, not the string order of paths.
  Directories already stored are still walked, since their contents may not be.
- A resumed scan's entries, hashes, counters and read errors equal those of one
  clean scan. A read error the interrupted run already stored is not counted
  again.
- Resume trusts what was already read. If files on the drive changed between
  the interruption and the resume, stored entries keep their old values; run a
  new scan (without `--resume`) after changing a drive.
- The physical-identity check of a normal scan runs again; `--resume` needs
  `--drive`.

A new scan of the drive without `--resume` supersedes an interrupted one: it is
marked failed ("superseded by snapshot N") and its partial entries are dropped.
The CLI says so.

In the web API, `POST /api/scans` accepts `"resume": true` (with `drive_id`, and
the same `path`, `hash_mode` and `exclude`); a refusal is a 400, a drive busy
with another scan, verification or restore is a 409. Stopping a scan job ends it
`interrupted`.

## When a scan ends failed instead

- The root was lost (drive unplugged, mount replaced or unreadable):
  `ErrRootUnavailable`. Resuming a half-read drive that may be another drive
  now is not worth the risk; the scan fails, as before.
- Any other error while scanning or storing.
- It stayed interrupted for 30 days without activity: opening the catalog marks
  it failed ("scan interrupted and not resumed within 30 days"). Scans written
  before resumable scans existed (no scan run) keep the old rule: failed once
  they are 24 hours old.

A failed snapshot never keeps entries: they are deleted in batches when it
fails, or by the next scan of the drive (after a 30-day expiry, or when an
upstream binary marked it failed). Its read errors are kept for `coldshelf
errors`. An upstream binary marks any `scanning` snapshot older than 24 hours
failed when it opens the catalog; such a scan can no longer be resumed, and a
fork scan still running at that moment ends with "snapshot no longer scanning"
and its partial entries are dropped. Do not open the catalog with an upstream
binary while a scan older than 24 hours is running.

One exception to "counters equal a clean scan": a drive with more than 10,000
read errors keeps only the first 10,000 in `coldshelf errors`, and the count of
the errors beyond that cap can grow on each resume.

## One reader per drive

A running scan holds the drive like verify and restore do: a scan, a
verification and a restore of the same drive never run together, whichever
process starts them (`ErrScanBusy`, `ErrVerifyBusy`, `ErrRestoreBusy`). Two
sequential readers on one spindle would only thrash it. Different drives can be
read at the same time.

## Schema (preservation version 7)

`scan_runs(snapshot_id, drive_id, status, options, owner, resumes, updated_at)`,
one row per snapshot written by a batched scan:

- `status`: `running`, `interrupted`, `failed` or `complete`.
- `options`: canonical JSON of the root, hash mode and sorted excludes, which a
  resume must repeat.
- `owner`: a random token of the process writing the scan. Every batch checks
  it, so a process that wakes up after another one took over its abandoned scan
  stops instead of writing into it.
- `resumes`: how many times the scan was resumed. `updated_at`: the heartbeat.

The upstream tables are unchanged; `import-catalog` copies only complete
snapshots and ignores `scan_runs`.
