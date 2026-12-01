# Projects

A drive is hardware; a project is a body of work: a thesis, a client, a family
photo archive. Its files often live in a working folder on one drive and in
backup folders on others. A project in ColdShelf names those folders (its
*roots*) and answers three questions about them:

- How big is it, folder by folder?
- How many valid copies does each of its files have, and which ones have too few?
- Did the drives holding it verify clean, and which of its files are damaged?

Projects are catalog metadata only. Creating, changing or deleting a project
never reads, writes or deletes a file on any drive.

## Commands

```console
coldshelf project create "PhD thesis" --description "Dissertation and data" \
  --tag phd --started 2020-09-01 --ended 2024-06-30 --min-copies 2
coldshelf project add-root "PhD thesis" "Archive 01" Thesis
coldshelf project add-root "PhD thesis" "Backup Blue" backup/Thesis --role copy
coldshelf project list
coldshelf project show "PhD thesis"
coldshelf search survey --project "PhD thesis"
```

- `PATH` is relative to the drive's scan root, with `/` or `\` separators,
  cleaned like a path (`./a`, `a//b`, `a/./b/` all become `a/b`); `..` is
  refused. `/` (or an empty path) is the whole drive. Paths are
  case-sensitive. If the path is not in the drive's latest snapshot,
  `add-root` still adds it (the drive may not be scanned yet) and warns.
- `--role` is informational: `master` (the working original, the default),
  `copy`, `export` or `reference`. Every role counts the same for copies.
- `remove-root` and `delete` are dry runs unless you add `--yes`. They remove
  catalog rows only. Deleting a drive from the catalog also removes its roots.
- Projects and drives are resolved by ID or by name (names are
  case-insensitive).

## What `show` reports

Everything is computed from each drive's **latest complete snapshot**, under
the project's roots. A file under two overlapping roots of one drive is counted
once.

| Section | Meaning |
|---|---|
| Roots | files, bytes, files without a full SHA-256, and damaged files under each root. A drive that was never scanned is shown as such. |
| Copies | for each distinct content (SHA-256 and size) of the project, the number of **valid copies on distinct physical disks anywhere in the catalog**, not only in the project's roots. The distribution (0, 1, 2, 3+), the fewest copies, and the largest contents below the project's `min_copies`. |
| Integrity | the latest verification of each drive holding a root, whether it checked the current snapshot, and whether the drive is retired. |
| Damaged files | project files that a verification found corrupt, modified, missing or unreadable, with the newest outcome. |

The copy rules are the redundancy report's own (`coldshelf redundancy`, see
[POLICIES.md](POLICIES.md)); the project report reuses its query:

- Two copies on one physical disk are one copy: they fail together. Drives
  that recorded the same disk identity (WWN or disk serial, such as two
  partitions of one disk) count as one disk.
- A copy on a retired drive (`drive_policies.retired_at`) does not count.
- A copy that verification of the drive's current snapshot found not intact,
  in the latest complete run or any later run, does not count. A clean
  verification or a rescan clears it.
- Only full `sha256:` hashes prove a copy. Files scanned without `--hash full`
  are reported as "without a full SHA-256": they cannot be verified and are
  never counted as safe.

`show` exits with status 2 (problems found) when a root is on a drive never
scanned or matches no file in the drive's latest snapshot, when any content has
fewer than `min_copies` valid copies, when a file is damaged, when nothing under the roots
has a full SHA-256, or when some files have none (accept those with
`--allow-unhashed`). `--json` prints the same report as `GET /api/projects/{id}`.

## Web interface and API

The **Projects** view lists projects and opens a read-only report: the
verdict, sizes per folder, the distribution of copies, the latest verification
of each drive, the files below the minimum and the damaged files. Projects are
edited with the CLI.

- `GET /api/projects`: every project with its roots.
- `GET /api/projects/{id}`: the report; `{id}` may be the ID or the name.
  `?limit=N` (default 50, max 10000) bounds the lists of files below the minimum
  and of damaged files.

## Restoring a project

```console
coldshelf restore --project "PhD thesis" --drive "Archive 01" --path /media/archive-01 --dest /srv/restored
```

restores the project's folders on that drive with the verified restore engine
(never overwrites, verifies every copy against its SHA-256; see
[RESTORE.md](RESTORE.md)). The folders are the run's selection, so
`--resume` continues it; `--prefix` and `--files-from` are not accepted with
`--project`. A drive holding none of the project's folders is refused. To
restore files that are damaged or missing on that drive, run it again from
another drive that holds the project.
