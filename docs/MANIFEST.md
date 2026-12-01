# Portable SHA-256 manifests

`coldshelf manifest` writes a drive's full SHA-256 hashes in the format of
GNU `sha256sum`. Anyone can check the drive with `sha256sum -c`, today or in
thirty years, without ColdShelf and without its catalog.

```console
coldshelf manifest "Amber Archive" --out amber-2026-11-30.sha256
coldshelf manifest "Amber Archive" --snapshot 12 > amber-snapshot-12.sha256
```

Check it from the root of the mounted drive (mounted read-only, see
[VERIFY.md](VERIFY.md)):

```console
cd /mnt/amber
sha256sum -c --quiet /path/to/amber-2026-11-30.sha256
```

`--quiet` prints only the files that fail. Exit status 0 means every listed
file matched.

## Format

- One line per file: `<64 hex digits>  <path relative to the drive root>`,
  with `/` as separator, sorted by path in byte order.
- Files only. Directories and symlinks are not listed.
- A path containing a backslash, a newline or a carriage return is escaped the
  way GNU coreutils 9 does it: the line starts with `\`, and `\` becomes `\\`,
  a newline `\n`, a carriage return `\r`. (Unescaped, the trailing CR of the
  macOS `Icon\r` files would be stripped and the file reported missing.)
  GNU `sha256sum` 9.x reads these lines; GNU 8.x does not understand `\r`. uutils coreutils (the Rust
  `sha256sum`, default on some recent distributions) 0.10 rejects escaped
  lines; use GNU `sha256sum` (`gnusha256sum` on those systems) for drives
  with such names.

## What it contains

- Only files with a full `sha256:` hash in the chosen snapshot. Without
  `--snapshot`, that is the drive's latest complete scan. A scanning or failed
  snapshot is refused: a manifest of it would look complete.
- Files without a full hash (scanned with `--hash quick` or `none`, a hash that
  failed, or imported without `--trust-full-hashes`) cannot be listed. They are
  named on stderr (the first 100, with the total), and the command exits with
  status 2 so a script notices. Pass `--allow-unhashed` to accept that and exit
  0. With `--out`, status 2 also means nothing was written: an incomplete
  manifest is only written as a file with `--allow-unhashed`. A snapshot with
  no full hash at all is an error (status 1).
- Special files (FIFOs, sockets, devices) have no content to hash. They are
  named separately on stderr and do not cause status 2. The catalog does not
  store file types, so a file is taken as special only in a `--hash full`
  snapshot where it has no hash and no recorded hash error, and only if every
  read error of that scan was stored; otherwise it counts as unhashed.
- Like `verify`, a manifest describes the catalog, not the disk: files added
  after the scan are not in it, and `sha256sum -c` will not mention them.

## Where it goes

- Without `--out`, the manifest goes to stdout and the summary to stderr.
- `--out FILE` creates a new file and never replaces an existing one. The
  manifest is written to a hidden temporary file next to it (removed on error
  or Ctrl-C), synced, and then given its name:
  - Linux (`renameat2` `RENAME_NOREPLACE`), macOS (`renamex_np` `RENAME_EXCL`)
    and Windows (`MoveFileEx` without replace): an atomic rename that fails if
    the name exists. An interrupted run never leaves a truncated manifest.
  - Where that rename is not supported by the filesystem (and on other
    systems), a hard link is tried, which is also atomic.
  - Only if neither works (for example FAT/exFAT on a BSD) the temporary file
    is copied into a file created with `O_EXCL`. It still never replaces
    anything, but a crash or unplug during that copy can leave a truncated
    manifest under the final name. Check the exit status.
  `coldshelf backup` publishes its file the same way.
- ColdShelf never writes to an archived drive on its own. Keeping a copy of the
  manifest on the drive itself, next to the data it describes, is a good
  manual choice: mount the drive read-write once, copy the file, and mount it
  read-only again.
