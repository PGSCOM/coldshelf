# Architecture

ColdShelf is a Go executable with three boundaries: a read-only filesystem scanner, a SQLite catalog, and an embedded browser application. No separate frontend build or runtime is required.

## Packages

| Package | Responsibility |
|---|---|
| `cmd/coldshelf` | CLI parsing, OS integration, demo generation |
| `internal/scanner` | filesystem walk, glob exclusions, quick/full fingerprints, root-loss detection |
| `internal/verify` | read-only, resumable verification of a mounted drive against its reference snapshot |
| `internal/catalog` | schema, migrations, snapshot writer, FTS search, diff/export queries |
| `internal/importer` | Everything EFU parsing |
| `internal/label` | deterministic printable SVG and QR payload; shelf-finder (QRRadar) link and QR |
| `internal/throttle` | token-bucket read limiter behind `--max-rate` |
| `internal/server` | loopback HTTP API, cancellable scan and verify jobs, security headers, static delivery |
| `web/static` | dependency-free HTML, CSS, and JavaScript interface |

## Snapshot batches

A scan first creates a `scanning` row in `snapshots` and a `scan_runs` row (its
options, owner and heartbeat). Entries are buffered and committed in short
transactions of at most 2,000 entries or 2 seconds, so the write lock is never
held while the drive is read and the scanner does not keep a drive's full file
list in memory. The last batch, the `complete` status and
`drives.latest_snapshot_id` commit together.

Readers see only complete snapshots, so a running or interrupted scan is
invisible. Ctrl-C or a cancelled job leaves the scan interrupted and resumable
with `scan --resume`; a lost root or another error marks it failed and drops its
partial entries. A failed or interrupted snapshot never becomes the drive's
latest view. See [SCANNING.md](SCANNING.md).

## Schema

- `drives` holds stable ColdShelf IDs, user-facing names, source paths, physical locations, notes, and tags.
- `snapshots` holds scan status, fingerprint mode, counts, size totals, timestamps, and read-error totals.
- `entries` holds relative paths, parent paths, file type, size, modification time, and optional fingerprint.
- `catalog_imports` records a source-snapshot identity, target snapshot, and full-hash trust policy so repeats are idempotent and policy changes update in place.
- `entries_fts` is an external-content FTS5 index maintained by triggers. Search joins only entries belonging to each drive's latest snapshot.

The schema version is stored in `metadata`. Every migration must be forward-only, transactional, and covered by a fixture created with the previous version before `v1.0.0`.

## Root loss and read errors

A scan keeps the identity of its root. Every read error re-checks the root
(`os.Stat` + `os.SameFile` + listing one entry); if the root disappeared, was
replaced or can no longer be read, the scan fails with `ErrRootUnavailable`
and the drive keeps its previous complete snapshot. Isolated errors under an
intact root are counted and the scan completes.

Each error is stored per path with the failing operation (`walk`, `stat`,
`hash`) in `scan_errors`, with the batch it belongs to, so the errors of a
failed or interrupted scan survive. An empty `hash` therefore means "not hashed";
a failed hash has a `scan_errors` row.

## Preservation tables

Tables added by the preservation work are versioned under their own metadata
key, `preservation_schema_version`, and never alter upstream tables or bump
`schema_version`. A catalog therefore stays readable by an upstream binary.
Opening a catalog whose schemas are current needs no write lock, so readers
keep working while another process writes.

- `scan_errors(snapshot_id, path, op, message)` (version 1).
- `verify_runs` and `verify_results` (version 2): one row per verification run
  with status, reference snapshot, resume point (`last_path`), counters and
  bytes read; one row per non-OK file only (`corrupt`, `modified`, `missing`,
  `unreadable`).
- `device_identities` and `drive_policies` (version 3), see
  [IDENTITY.md](IDENTITY.md).
- `drive_events` and `smart_reports` (version 4): a drive's history (scans,
  verifications, SMART reads) and its SMART readings with smartctl's raw JSON,
  see [SMART.md](SMART.md). A completed scan and a finished verification write
  their event in the same transaction as the state change.
- `projects` and `project_roots` (version 6): projects independent of drives
  and the folders (`drive_id`, catalog-relative `path`, `''` = whole drive,
  `role`) that hold them. See [PROJECTS.md](PROJECTS.md).
- `scan_runs` (version 7): the state of a batched, resumable scan (status,
  options a resume must repeat, owner token, heartbeat). See
  [SCANNING.md](SCANNING.md).
- `drive_capacity` (version 11): the size of each drive's volume (total and
  free bytes), read with `statfs` (`GetDiskFreeSpaceEx` on Windows) after a
  complete scan or verification that was not forced. It only reads filesystem
  statistics, never files. A drive without a row has an unknown size. The web
  interface reads it from `GET /api/capacity` to show how full each drive is.

`import-catalog` does not copy the source catalog's preservation tables.

## Verification

`coldshelf verify` walks the reference snapshot's fully hashed files from the
catalog in `path` order (BINARY collation), not the filesystem, and reads them
through `os.Root`, read-only. It commits results, counters and the resume point
in one short transaction per batch, so an interrupted run resumes exactly where
it stopped and a resumed run ends with the same totals as a clean one. If the
mount is lost, the uncommitted batch is discarded and the run stops as
`interrupted` without recording false `missing` results; it can be resumed once
the drive is back. `--resume` only continues the drive's latest run. A file
whose size and SHA-256 match is intact even if its modification time moved
(for example FAT timestamps across a daylight-saving change). See [VERIFY.md](VERIFY.md).

## Path rules

Catalog paths use `/` on every platform and are relative to the scanned root. The real mounted path remains in snapshot metadata. This means an offline Windows drive can still be browsed after a catalog is moved to macOS or Linux.

Symbolic links are recorded as links but never followed. Exclusions use slash-normalized glob patterns; `folder/**` excludes both the folder and its descendants.

## Fingerprint semantics

- `quick:<sha256>` hashes the byte length, first 64 KiB, and last 64 KiB. It is useful for likely-change detection but is not proof of equality.
- `sha256:<sha256>` reads the complete file. Only these values feed the exact-duplicate view.

Prefixing the stored digest makes it impossible for a quick fingerprint to be silently interpreted as a complete hash.

## Catalog merge transaction

`import-catalog` requires a closed, checkpointed source without WAL sidecars,
opens it in SQLite immutable read-only mode, and keeps one read transaction. It
validates the source schema, SQLite integrity, foreign keys, stable drive IDs,
relative paths, fingerprints, metadata, timestamps, and declared snapshot
counts before committing anything. The target schema migration, drives,
snapshots, entries, FTS rows, and import receipts are written in one target
transaction. Any error rolls back the whole merge.

Complete snapshots are copied in source order and their database-local snapshot
IDs are remapped. Drive IDs remain stable. A receipt identity includes the
source snapshot ID and content, preserving repeated identical scans while making
an identical copied-catalog import a no-op. The receipt also records whether
full hashes were trusted, so rerunning with a different policy updates that
snapshot in place. The target catalog's existing drive metadata wins when a
stable drive ID is already present.

Dry runs use SQLite's online-backup API to copy a closed target into a uniquely
named shared in-memory database. The same migration and merge code runs there;
no target or temporary catalog file is created.

## HTTP boundary

The server accepts only loopback listen addresses unless started with `--lan`, which adds TLS, token or session authentication for non-loopback clients and read-only LAN access by default (see [LAN.md](LAN.md)). Every request also passes Host and Origin checks. The browser interface uses same-origin JSON requests, and content is served from `go:embed` with a restrictive Content Security Policy.

Scan requests are asynchronous. The in-memory job registry exposes progress for the lifetime of the process; durable outcomes live in the snapshot table. Restarting during a job leaves no partially visible file tree: the scan stays interrupted and resumable.
