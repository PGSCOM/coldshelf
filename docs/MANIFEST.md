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
- A path containing a backslash or a newline is escaped the way GNU coreutils
  does it: the line starts with `\`, and `\` becomes `\\`, a newline `\n`.
  GNU `sha256sum` reads these lines. uutils coreutils (the Rust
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
  0. A snapshot with no full hash at all is an error (status 1).
- Like `verify`, a manifest describes the catalog, not the disk: files added
  after the scan are not in it, and `sha256sum -c` will not mention them.

## Where it goes

- Without `--out`, the manifest goes to stdout and the summary to stderr.
- `--out FILE` creates a new file. It is written to a temporary file next to
  it, synced, and only then given its name, so an interrupted run never leaves
  a truncated manifest. An existing file is never replaced.
- ColdShelf never writes to an archived drive on its own. Keeping a copy of the
  manifest on the drive itself, next to the data it describes, is a good
  manual choice: mount the drive read-write once, copy the file, and mount it
  read-only again.
