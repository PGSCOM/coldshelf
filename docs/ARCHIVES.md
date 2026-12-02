# Archive indexing

`coldshelf scan PATH --index-archives` lists the members of `.zip`, `.tar`,
`.tar.gz` and `.tgz` files while scanning, so you can find a file that lives
inside an archive on a drive you cannot plug in. It is opt-in and read-only:
archives are opened for reading, never extracted, and nothing is written next
to them.

    coldshelf scan /mnt/old --name Old --index-archives
    coldshelf search report --archives          # files and archive members
    coldshelf archive Old backups/2019.zip      # members of one archive

`search --archives` prints archive members as `DRIVE  SIZE  member  CONTAINER  MEMBER`
(with `--json`: `{"files": [...], "archive_members": [...]}`). It searches the
drives' latest snapshots and works with `--drive`, not with `--project`. A plain
`search` is unchanged. The web UI does not show archive hits yet (CLI only).

## What is stored

Table `archive_members(snapshot_id, container_path, member_path, size,
modified_at, crc32)` (preservation schema 10), plus an FTS5 index over
`member_path`, so a search stays fast with millions of members. Only regular
files are listed (not directories or links). `crc32` is set for zip members.
Members are committed in the same transaction as their container's entry, so
resumable scans (`--resume`, which must repeat `--index-archives`) never have a
container without its members. Deleting a snapshot, `prune`, and a failed scan
delete its members and their search rows. `import-catalog` does not copy them.

## Safety and limits

- Member names are stored verbatim (`../../x`, absolute names) and are only
  data: they are never used as filesystem paths.
- Encrypted zips list names only; contents are never read.
- Nested archives are not opened.
- `--archive-member-limit N` (default 1,000,000): an archive with more members
  is not indexed. A `.tar.gz` is decompressed to list it and stops after 16 GiB.
- A corrupt, truncated or over-limit archive is recorded as a scan error with
  op `archive` on the container's path (counted in the snapshot's read errors);
  the file is still cataloged and the scan completes. No partial listing is kept.
- Reading archives is not rate limited by `--max-rate`; a `.tar.gz` costs a full
  read of the file.
- `.7z` is not supported.
