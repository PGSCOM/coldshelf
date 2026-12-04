# Changelog

All notable changes are documented here. ColdShelf follows semantic versioning after the initial public release.

## [Unreleased]

## [0.2.0] - 2026-12-04

### Added

- **Spanish interface.** The web UI, the LAN login page and the printable QR
  label switch to Spanish when the browser prefers it (`navigator.language` /
  `Accept-Language`), and stay in English otherwise. Strings live in
  `web/static/es.js`, keyed by the English text; a missing key shows English.
  API errors, logs and the CLI stay in English.
- **Find on shelf.** The drive view shows a QR code that opens
  [QRRadar](https://github.com/PGSCOM/QRRadar) on a phone. Point the camera at the
  shelf and the drive's printed label is highlighted. Only the catalog ID is sent,
  never the drive name (`GET /api/drives/{id}/find` and `/find.svg`).
- `coldshelf verify DRIVE --path MOUNT [--resume] [--allow-unhashed]` re-reads every fully hashed file of a
  mounted drive, read-only, and reports corrupt (same size and date, different
  content), modified, missing and unreadable files against the drive's
  reference snapshot. Runs are stored and resumable with `--resume`. It exits 0 when
  every file was read and intact, 2 when it found problems or could not verify
  files without a full hash (unless `--allow-unhashed`), and 1 when it failed,
  was interrupted or refused the mount. The drive
  view shows the last verification. See [docs/VERIFY.md](docs/VERIFY.md).
- Scan errors are stored per path with the failing operation and survive a
  failed scan. `coldshelf errors DRIVE` lists them, and the snapshot history
  shows them.
- `coldshelf backup --out FILE` writes a consistent copy of the live catalog
  with SQLite `VACUUM INTO`, verifies it (full `integrity_check`, foreign keys,
  schema, counts) before publishing, never overwrites an existing file, and
  prints its SHA-256. See [docs/RECOVERY.md](docs/RECOVERY.md).
- Physical drive identity (filesystem/partition UUID, WWN, serial, Windows
  volume serial) is recorded on scan and verify. A mount that belongs to
  another drive, or contradicts the recorded hardware, is refused unless
  `--force-identity`; `coldshelf identity DRIVE [--path MOUNT] [--adopt]`
  shows identities and conflicts. See [docs/IDENTITY.md](docs/IDENTITY.md).
- `coldshelf policy`, `coldshelf due` and `coldshelf redundancy`: per-drive
  site, media and cadence (365 days, 180 for drives older than five years or
  with SMART warnings), drives due for verification, and copy counts per
  physical disk (single copies, no valid copy, 3-2-1). The library shows both.
  See [docs/POLICIES.md](docs/POLICIES.md).
- `coldshelf manifest DRIVE` writes a `sha256sum -c` compatible manifest;
  JSON export now streams with constant memory. See
  [docs/MANIFEST.md](docs/MANIFEST.md).
- Verification can be started, resumed and stopped from the drive view; scan
  and verify jobs are cancellable; `--max-rate` limits read speed; only one
  verify or restore runs per drive at a time, across processes.
- `coldshelf smart DRIVE` stores read-only smartctl reports (`--from-json` to
  avoid running ColdShelf as root) and `coldshelf events DRIVE` lists the
  drive history. See [docs/SMART.md](docs/SMART.md).
- `coldshelf restore` copies files from a mounted drive to a separate
  destination, verifies each SHA-256 while writing, never overwrites, and is
  resumable. See [docs/RESTORE.md](docs/RESTORE.md).
- Projects group folders across drives and report copies and integrity;
  `restore --project` restores one. See [docs/PROJECTS.md](docs/PROJECTS.md).
- Scans commit in batches and are resumable: `coldshelf scan --resume`
  continues an interrupted or killed scan, refuses changed options, and an
  unfinished snapshot is invisible to every reader. Scan, verify and restore
  of the same drive lock each other out. See [docs/SCANNING.md](docs/SCANNING.md).
- `coldshelf migrate copy|check|retire` moves a drive's contents to a new
  drive, proves every file arrived with the same SHA-256, and only then (with
  `--yes`) marks the old drive retired. Nothing is deleted. See
  [docs/MIGRATION.md](docs/MIGRATION.md).
- `coldshelf auto` handles a drive plugged into an always-on box: identity,
  connection event and verification when due, with JSON event hooks;
  `contrib/pi/` ships a read-only udev/systemd setup. See
  [docs/AUTOMATION.md](docs/AUTOMATION.md).
- `coldshelf ledger build`, `history` and `prune`: a compact content history
  per path, and snapshot retention that previews by default, keeps referenced
  snapshots and writes a verified catalog backup before deleting. See
  [docs/LEDGER.md](docs/LEDGER.md).
- `scan --index-archives` lists ZIP and TAR members read-only;
  `search --archives` and `coldshelf archive` find them. See
  [docs/ARCHIVES.md](docs/ARCHIVES.md).
- `verify` and `restore` accept `--order tape` to read LTFS tapes in on-tape
  order, with safe resume. See [docs/TAPE.md](docs/TAPE.md).
- `coldshelf scan-remote` catalogs an rclone remote with `rclone lsjson` only;
  provider SHA-256 values count as copies only with `--trust-remote-hashes`.
  See [docs/REMOTE.md](docs/REMOTE.md).
- Opt-in authenticated LAN mode: `serve --lan` requires a token and TLS and
  is read-only unless `--lan-allow-writes`. The default stays loopback-only.
  See [docs/LAN.md](docs/LAN.md).

### Fixed

- A scan now fails instead of publishing a partial snapshot when the drive
  root disappears, is replaced, or stops being readable mid-scan (for example
  an unplugged drive). Previously the errors were only counted and a snapshot
  holding a fraction of the drive replaced the latest complete one.
- Named pipes, sockets and device files are no longer opened for hashing.
  Opening a FIFO blocked the scan forever, and a character device could be
  read without end.
- Opening a catalog whose schema is current no longer takes the write lock,
  so `search`, `drives`, `diff` and other commands work while a scan runs
  instead of failing with `database is locked`.
- A malformed `Origin` header is rejected with 403 instead of panicking the
  request handler.
- The sidebar drive list scrolls inside its own section, so the privacy card
  no longer covers drives once there are more than about a dozen.
- Treat Windows hidden files as hidden. A scan only looked for a leading
  `.`, so `desktop.ini` and other FILE_ATTRIBUTE_HIDDEN files were cataloged
  as ordinary. Everything EFU imports now honor the `H` attribute too.
- Name a scanned volume root from its drive letter when `--name` is omitted.
  `coldshelf scan D:\` used to store the drive as `\`.
- Raise the Go toolchain floor to 1.25.13 so `govulncheck` is not failed by
  patched standard-library issues in 1.25.12 (`crypto/tls`, `net/http`,
  `encoding/asn1`).

## [0.1.7] - 2026-08-12

### Fixed

- Make checksum, provenance, and extraction examples select the downloaded
  release artifact instead of referring to the obsolete `v0.1.0` filename.
- Fail the PowerShell checksum example unless exactly one matching archive and
  manifest entry exist, then compare their SHA-256 values automatically.

## [0.1.6] - 2026-08-11

### Added

- Add atomic `import-catalog` merges that preserve stable drive IDs and copy all
  complete snapshots from another ColdShelf database.
- Add dry-run and JSON output, source-snapshot identity receipts, deterministic
  `--rename-conflicts`, reversible imported-hash policy, source-schema/integrity
  validation, and migration from a real version-1 schema fixture.

### Security

- Require closed, checkpointed imported catalogs and open them in immutable
  read-only mode without creating WAL sidecars. Validate paths, fingerprints,
  metadata, timestamps, and overflow-safe declared counts, and roll back the
  target schema migration and merge together on any error.
- Remove imported full SHA-256 claims by default because the source files were
  not reread; `--trust-full-hashes` is an explicit opt-in.
- Run dry-runs against an in-memory SQLite online backup so neither a missing nor
  existing target, its directory, or the system temporary directory is changed.

## [0.1.5] - 2026-08-11

### Added

- Add an opt-in, fixed-seed one-million-entry catalog benchmark that verifies
  exact-name, path-term, and no-match search counts before reporting ingestion,
  search, storage, and allocation metrics.
- Run a 10,000-entry scale smoke benchmark in CI while keeping the normal test
  path fast, and document a reproducible one-million-entry Windows/NVMe baseline
  with explicit limitations.

## [0.1.4] - 2026-08-11

### Fixed

- Release binaries now record the tagged commit time instead of a fixed date,
  while remaining reproducible for the same source commit.
- Changelog comparison links now include every published patch release.

## [0.1.3] - 2026-08-11

### Fixed

- Explicit `serve` and `demo --serve` commands now run without launching a
  browser unless `--open` is supplied. Running `coldshelf` without a subcommand
  still opens the interface for interactive use.

## [0.1.2] - 2026-08-11

### Added

- Global search results now show the full catalog-relative path and provide an
  accessible one-click copy action with non-modal success or failure feedback.

### Security

- The local HTTP scan endpoint now rejects empty, relative, and NUL-containing
  paths, so browser-submitted scans always name an explicit absolute root.
- The threat model now makes the intentional path boundary explicit: users may
  catalog any mounted directory their OS account can read, and source access
  remains read-only.

## [0.1.1] - 2026-08-09

### Fixed

- Release SBOMs now inventory the Go modules and standard library inside the
  packaged Linux binary instead of describing only the archive directory.
- Release automation now fails closed if the dependency inventory is missing
  ColdShelf's key runtime modules.

## [0.1.0] - 2026-08-09

### Added

- Cross-platform, single-binary CLI and embedded local web interface.
- Read-only filesystem scanning with exclusions and `none`, `quick`, and `full` fingerprint modes.
- SQLite WAL catalog with atomic snapshot commits and FTS5 search.
- Offline tree browsing, library metrics, file-type distribution, and snapshot diffs.
- Exact duplicate detection restricted to complete SHA-256 fingerprints.
- Stable drive IDs, physical-location metadata, and printable QR SVG labels.
- Everything EFU import plus JSON and CSV export.
- Loopback enforcement, Host/Origin validation, CSP, and documented threat model.
- Windows, macOS, and Linux CI; CodeQL; deterministic archives; checksums; and release SBOM.

[Unreleased]: https://github.com/PGSCOM/coldshelf/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/PGSCOM/coldshelf/releases/tag/v0.2.0
[0.1.7]: https://github.com/CAOShurong/coldshelf/compare/v0.1.6...v0.1.7
[0.1.6]: https://github.com/CAOShurong/coldshelf/compare/v0.1.5...v0.1.6
[0.1.5]: https://github.com/CAOShurong/coldshelf/compare/v0.1.4...v0.1.5
[0.1.4]: https://github.com/CAOShurong/coldshelf/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/CAOShurong/coldshelf/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/CAOShurong/coldshelf/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/CAOShurong/coldshelf/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/CAOShurong/coldshelf/releases/tag/v0.1.0
