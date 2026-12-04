# AGENTS.md

Local guidance for coding agents working in this checkout. This file is
**local only**: it is listed in `.git/info/exclude` and must never be committed,
pushed, or included in a pull request.

## What this checkout is

- `PGSCOM/coldshelf` is a fork of `CAOShurong/coldshelf` (upstream, v0.1.7).
- Upstream ColdShelf is an offline drive *catalog*: it locates files on unplugged
  drives. Upstream explicitly lists "backup program" and "recovery tool" as
  non-goals (README "Why another disk catalog?", ROADMAP "Non-goals").
- This fork extends it toward **long-term cold-storage preservation**: fixity
  verification (bit rot), read-error tracking, copy/redundancy awareness,
  verified restore, drive identity and health, for 10-50 TB of home archives on
  external HDDs that stay unplugged most of the time.
- The full audit, data model and phased roadmap live in the local file
  `ANALISIS_PRESERVACION.md` (Spanish). Read it before starting feature work.

## Pull requests: fork only

All branches and PRs target the fork, never upstream:

```console
git push -u origin <branch>
gh pr create --repo PGSCOM/coldshelf --base main --head <branch> --fill-first
```

`gh` defaults to the *parent* repository for forks, so `--repo PGSCOM/coldshelf`
is mandatory. Never open issues or PRs on `CAOShurong/coldshelf` unless the user
asks for that specific change to go upstream. Merge only when the user asks; use
merge commits and retarget stacked PRs to `main` (no squash, so stacked SHAs
survive).

Upstream contributions (proposed on 2026-11-30, the user declined for now; the
candidate list with commit hashes is in section 13.1 of the analysis). If the
user asks for them later: branch from upstream `main` (`git fetch` the upstream URL; the fork
has no `upstream` remote), one fix per PR, no fork-only files (screenshots go
in the PR body as links to the fork, not as committed PNGs), no "Stacked on"
notes, and confirm the exact list with the user before opening anything there.
Features go to an upstream issue first (upstream ROADMAP asks for that).

- One problem per branch/PR (upstream CONTRIBUTING rule). Branch names:
  `fix/<topic>`, `feat/<topic>`, `docs/<topic>`, `test/<topic>`.
- Fill `.github/PULL_REQUEST_TEMPLATE.md` (what, why, safety checklist,
  verification with exact commands).
- Commit messages end with the co-author line the session provides.
  PR bodies end with: `🤖 Generated with [Claude Code](https://claude.com/claude-code)`.
- Keep code, comments, commits and PRs in English so changes stay upstreamable.
- Avoid editing `CHANGELOG.md` in parallel feature branches (the `[Unreleased]`
  section conflicts); batch changelog updates in one docs PR.

## Releases

Releases are cut directly on `main` (no PR) and published by
`.github/workflows/release.yml` when a `vX.Y.Z` tag is pushed: it tests, builds
all six targets, adds `SHA256SUMS`, an SPDX SBOM and an attestation, and creates
the GitHub release. The fork's first release was `v0.2.0` (upstream stopped at
0.1.7).

1. Wait for the CI run on `main` to be green (`gh run list --branch main`).
2. In `CHANGELOG.md`, add `## [X.Y.Z] - YYYY-MM-DD` under `## [Unreleased]`
   and update the links at the bottom
   (`[X.Y.Z]: https://github.com/PGSCOM/coldshelf/releases/tag/vX.Y.Z`).
3. Commit `Release vX.Y.Z` on `main`, then tag and push both:

```console
git tag -a vX.Y.Z -m "ColdShelf vX.Y.Z"
git push origin main vX.Y.Z
```

4. Watch the run (`gh run list --workflow release.yml`) and check the assets
   with `gh release view vX.Y.Z`.

## Commands

Go >= 1.25.13 (module `github.com/CAOShurong/coldshelf`; keep the module path).

```console
go build -trimpath -o bin/coldshelf ./cmd/coldshelf
go test -count=1 ./...
go test -race ./...                      # Linux/macOS, needs CGO
go vet ./...
gofmt -l ./cmd ./internal ./web ./build  # must print nothing
node --check web/static/app.js
node --test web/app.test.mjs
go run golang.org/x/vuln/cmd/govulncheck@v1.6.0 ./...
git diff --check
go run ./cmd/coldshelf demo --serve      # disposable demo catalog, 127.0.0.1:4877
```

Scale smoke test (CI uses 10k entries):
`COLDSHELF_BENCH_ENTRIES=10000 go test -run '^$' -bench '^BenchmarkCatalogScale$' -benchtime=1x -count=1 ./internal/catalog`

Never write test fixtures, catalogs or build output into the repo. Use
`t.TempDir()` in tests and the session scratchpad for manual experiments.

## Safety invariants (non-negotiable)

These protect the user's only copies of their data. A change that weakens any of
them is wrong even if every test passes.

1. **Source media is read-only.** No write, rename, move, chmod, chtimes,
   truncate or delete on any path under a scanned/verified root. Open files with
   `os.Open` only.
2. **Never touch originals automatically.** Repair means copying a verified copy
   to a *new* destination. Any operation that could overwrite or delete data
   needs an explicit flag plus confirmation, and defaults to refusing.
3. **Incomplete work never looks complete.** A scan or verify that lost its root
   (drive unplugged), was cancelled, or crashed must end `failed`/`interrupted`,
   never `complete`, and must never replace `drives.latest_snapshot_id`.
4. **A read error is not a missing file.** Record I/O/permission errors per path
   with the operation (`walk`, `stat`, `hash`, `read`). `hash = ''` means
   "not hashed", never "hash failed".
5. **Quick fingerprints are never proof.** Only `sha256:` values support
   equality, corruption or copy claims. Unhashed files are reported as
   "cannot verify", not as OK.
6. **Reference hashes are immutable.** Verification compares against stored
   hashes and records results; it never rewrites the reference.
7. **Long jobs are interruptible, resumable and idempotent.** Commit progress in
   bounded batches; resuming twice yields the same result as one clean run.
8. **Do not keep an HDD busy needlessly.** Sequential reads, one file at a time
   per drive by default; no concurrent hashing on the same spindle.
9. Network stays loopback-only; new network behavior needs a threat-model
   update (`docs/THREAT_MODEL.md`) and must be opt-in.

## Schema rules

- Upstream tables (`metadata`, `drives`, `snapshots`, `entries`,
  `catalog_imports`, `entries_fts`) and `metadata.schema_version` (= 2) are
  **upstream-owned**: no `ALTER`, no new columns, no version bump in the fork.
- Fork tables are additive and versioned under their own key
  `metadata.preservation_schema_version`. Reject a newer preservation version
  read-only before writing, like `preflightCatalogVersion` does.
- Run fork migrations inside the same transaction as `migrateCatalogTx`
  (`internal/catalog/db.go:393`) so `Open`, import and dry-run all get them.
- Every schema change ships a forward migration plus a compatibility test from a
  fixture of the previous version (pattern: `internal/catalog/testdata/schema-v1.sql`
  + `createVersionOneFixture` in `import_test.go`), and a test that an upstream
  v2 reader still opens the catalog (`foreign_key_check` clean).
- Large per-file data goes in narrow tables; store only non-OK results per file.

## Code map and reusable pieces

| Need | Reuse |
|---|---|
| Full SHA-256 of a file (`sha256:<hex>`) | `hashFile` in `internal/scanner/hash.go:15` (export it rather than copy it) |
| Streaming writes in one transaction | `SnapshotWriter` in `internal/catalog/writer.go` |
| Migrations | `catalogSchemaStatements` / `migrateCatalogTx` in `internal/catalog/db.go:298-429` |
| Live backup of a catalog | `VACUUM INTO` (verified with a writer open: no `-wal`/`-shm` output, excludes uncommitted rows, refuses to overwrite). `backupCatalogReadOnly` (`db.go:136`) only works on a closed, static source (`immutable`) |
| Untrusted catalog validation | `validateImportSource` (`import.go:260`): `quick_check`, `foreign_key_check`, version |
| Canonical digests | `digestString` / `digestInt` (`import.go:653-664`) |
| Async jobs with progress | `jobManager` in `internal/server/jobs.go` (in-memory, not cancellable yet) |
| New CLI subcommand | add a `case` in `cmd/coldshelf/main.go:43`, a `fooCommand(args, stdout, stderr) error`, a `parseFooOptions` for tests, a line in `printUsage` |
| New API route | `internal/server/server.go:40-54` (Go 1.22 method patterns) |

Phase 1 status: section 13 of `ANALISIS_PRESERVACION.md`. Fork PRs #1-#9 were
merged into `main` on 2026-11-30 (bugs P1-P5 fixed). Phases 2 and 3 (except 3D resumable scans) were merged on 2026-12-01 as PRs #10-#17; preservation schema was v6 then. On 2026-12-02 3D and phases 4-5 were merged (PRs #18-#26): schema v7 scan_runs, v8 tape order, v9 fixity ledger, v10 archive members. Every roadmap phase is done; build new work on `main`.

## Gotchas verified against this code

- `catalog.Open` always runs a write migration (`db.go:56`), so while a scan
  holds its long write transaction, every new `Open` fails with `SQLITE_BUSY`
  in ~10 ms, read-only CLI commands included (P5). Fix this before adding any
  cron/automation path.
- `filepath.WalkDir` sorts names *per directory*; that is not string order of
  full paths (`a/x` comes before `a-b`). Never resume a walk with
  `path > last_path`. Catalog-driven loops (verify, restore) iterate
  `ORDER BY path` (BINARY collation) and resume on that same order.
- `import-catalog` strips `sha256:` hashes unless `--trust-full-hashes`, copies
  only complete snapshots, renumbers snapshot IDs and ignores fork tables.
  Restoring a backup means copying the backup file into place, not importing it.
- Errors recorded inside the snapshot transaction vanish on `Fail()`. Persist
  scan errors of failed scans after the rollback (`INSERT OR IGNORE`).
- `Diff` does not return hashes; historical hashes are read with
  `ListEntries(snapshotID, ...)`.
- Export JSON/CSV contain only each drive's latest snapshot.
- Never decide "regular file" with `IsRegular()`: since Go 1.23 Windows reports
  compressed/cloud data files as `ModeIrregular`. Exclude the blocking types
  instead (`ModeNamedPipe|ModeSocket|ModeDevice|ModeCharDevice`).
- A root check must do real I/O (`Stat` + `SameFile` + `ReadDir(1)`), on the
  path and on any `os.Root` handle: a pulled drive behind a stale mount keeps
  answering `Stat` from the cached inode.
- Mount/drive matching must ignore OS artefacts (`lost+found`,
  `System Volume Information`, `$RECYCLE.BIN`, `.Spotlight-V100`, ...): they
  exist on almost every drive and make any drive "match".
- A command that read nothing must never exit 0 (zero `sha256:` references,
  unhashed files). Resume only the latest run of a drive.
- GitHub GraphQL can fail (`gh pr edit` hits a Projects-classic deprecation
  error; outages return 503). The REST API (`gh api repos/PGSCOM/coldshelf/pulls`)
  works for creating and editing PRs.
- Never write `owner/repo#N` for the upstream in commits or PR bodies: it
  cross-references the upstream issue. Say "upstream issue N" in plain text.

## Tests that matter here

Normal-path tests are not enough. Each feature ships the failure-mode tests from
`ANALISIS_PRESERVACION.md` section 10 that apply to it: root removed mid-run,
context cancelled mid-run then resumed, byte flipped with mtime restored
(`corrupt`), size/mtime changed (`modified`), missing, unreadable (skip when
running as root), corrupted catalog/backup, conflicting drive identities, wrong
drive mounted. Prefer deterministic seams (rename the root inside a yield
callback, inject a failing reader) over timing-based tests.

## UI work

- The UI is dependency-free HTML/CSS/JS in `web/static`, embedded at build time.
  No CDN, remote font, framework or build step.
- Fit the existing visual system for small changes; do not restyle upstream UI
  as a side effect. Any UI change follows the design law in
  `~/.claude/CLAUDE.md` and is checked in a real browser (desktop and mobile
  widths) with before/after screenshots in the PR.
- Every control you add must work when clicked; never hide content behind an
  entrance animation.
