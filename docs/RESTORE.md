# Restoring files from a drive

`coldshelf restore` copies files of a cataloged drive to a directory on
another disk. Every copy is verified while it is written: the bytes handed to
the destination are hashed and must match the catalog's SHA-256 before the
file appears under its name (they are not read back from the destination
afterwards). It is the safe way to get data back from a cold drive, or to
move it to a new one.

```console
mkdir /srv/restored/archive03
coldshelf restore "Archive 03" --path /mnt/archive03 --dest /srv/restored/archive03
```

The destination must already exist: restore never creates it, so a
destination drive that is not mounted is not mistaken for its empty mount
point on the system disk.

## What it never does

- **It never writes to the drive.** Files are opened read-only (with
  `O_NOATIME` on Linux when you own them). Nothing on the drive is renamed,
  touched or deleted. Mount it read-only anyway:
  `sudo mount -o ro,noatime /dev/sdX1 /mnt/archive03`.
- **It never replaces, renames, changes or deletes an existing file** in the
  destination. A file already there is read and compared:
  - same SHA-256 as the catalog (or, for files without a catalog SHA-256
    restored with `--allow-unhashed`, the same bytes as the source): *present*,
    left as is;
  - different content, a directory or a symbolic link: *conflict*, left
    untouched and listed.
- **It never follows a symbolic link in the destination**, and never writes
  below a directory that is a mount point of another filesystem.
- **It refuses a destination on the source drive**: inside the mount,
  containing the mount, or anywhere on the same filesystem (same device). It
  also refuses a destination that is, or sits below, another view of the
  drive with its own device number (a FUSE, network or pooled mount such as
  mergerfs): the destination and each directory above it, up to its
  filesystem's mount point, must not be the drive's root nor look like the
  drive (most of the snapshot's top-level names present, the check verify
  uses). The destination of an earlier restore of the same drive looks like
  the drive by design and is allowed; any other directory that already holds
  most of the drive's top-level names is refused. Nothing is written to the
  destination to find out.

## How a file is restored

1. The destination is checked first (see above); the drive is not read for a
   file that is already there.
2. The file is copied into a temporary file next to its final name
   (`.coldshelf-restore-*`), hashing while it copies.
3. The copy is compared with the catalog: size and SHA-256. A mismatch is
   *corrupt_source*: the temporary file is removed and nothing is published.
4. The copy gets the cataloged modification time (with the drive's
   sub-second part when the drive agrees with the catalog to the second), is flushed to disk
   (`fsync`), and only then gets its final name with an atomic rename that
   refuses to replace anything (Linux `renameat2(RENAME_NOREPLACE)`, macOS
   `renamex_np(RENAME_EXCL)`, Windows `MoveFileEx` without replace; else a
   hard link). If a file appeared at that name in the meantime, it is left
   alone and reported as a *conflict*. The directory is flushed afterwards;
   a failed flush stops the run.

A crash, Ctrl-C or `SIGTERM` at any point therefore never leaves a partial
file under a final name. Ctrl-C and `SIGTERM` remove the temporary file; a
hard crash (power loss, `kill -9`) can leave one `.coldshelf-restore-*` file
behind. The next restore into that destination warns about such files; they
are never at a final name and are safe to delete.

A destination filesystem that supports neither the no-replace rename nor hard
links (some FUSE, FAT/exFAT and network filesystems) stops the run with
"cannot be published without risking a partial file": restore never falls
back to a non-atomic copy.

A name the destination filesystem cannot hold (too long, or characters it
rejects, such as `?` or `:` on exFAT) is reported *unwritable* and the run
goes on; errors that affect the whole destination (full, read-only, gone)
stop it, and it can be resumed.

Restored files get the permissions `0644` (minus your umask), and new
directories `0755`. Empty directories, ownership and extended attributes are
not restored.

## Choosing what to restore

- Everything: no selection flag.
- `--prefix PATH` (repeatable): a file or directory relative to the drive
  root, as shown by `coldshelf search` (`--prefix Photos/2019`).
- `--files-from FILE`: one such path per line (LF or CRLF; empty lines are
  ignored; leading spaces are part of the name).

Paths that are not in the drive's snapshot are refused before anything starts,
so a typo never produces an empty "successful" restore. Restored files keep
their path from the drive root under `--dest`.

Restore uses the drive's latest complete snapshot. Files are processed in
catalog path order, one at a time, so the drive is read sequentially.
`--max-rate 50M` limits reads (bytes per second).

## Hashes

Only files with a full SHA-256 in the catalog (`coldshelf scan --hash full`)
can be verified. Files without one are *unhashed* and are not copied, unless
you pass `--allow-unhashed`: then they are copied and reported *unverified*
(the size is still checked).

## Interrupting and resuming

Progress is committed every few seconds. If the run is interrupted (Ctrl-C,
the drive or the destination disappears, the destination fills up), it is
marked `interrupted`. Resume it with the same `--path` and `--dest`:

```console
coldshelf restore "Archive 03" --path /mnt/archive03 --dest /srv/restored/archive03 --resume
```

A resume continues the drive's latest run with that run's own snapshot,
selection and `--allow-unhashed` setting (passing `--prefix`, `--files-from`
or `--allow-unhashed` with `--resume` is refused). Files published just
before an interruption are found again on resume and counted as *present*.
A run started with `--order tape` (LTFS tapes, see [TAPE.md](TAPE.md))
resumes in tape order.

Only one restore at a time may read a given drive or write a given
destination, and a restore and a verification of the same drive never run
together (two readers would thrash one disk), across processes: the second
one is refused while the first is alive. A run whose process died without a trace is taken over after 5 minutes
without a heartbeat.

The drive is checked before anything is read, like `verify`: its physical
identity (`--force-identity` to override, see [IDENTITY.md](IDENTITY.md)) and
its top-level entries.

## The report and exit status

The summary counts restored, present, unverified, conflict, corrupt, missing,
unreadable, unwritable, skipped (symbolic links, special files) and unhashed
files, and
lists the problems. For a corrupt, missing or unreadable file it lists other
places in the catalog that hold the same SHA-256, verified copies first (a
copy is *verified* when that drive's latest complete verification checked it
and found it intact). Mount one of those drives and restore those paths into
the same destination with `--prefix`.

| Exit status | Meaning |
|---|---|
| 0 | Every selected file is in the destination and verified (or unverified with `--allow-unhashed`); skipped symbolic links and special files are listed but do not change the status |
| 2 | The run completed but some files were not restored, or the selection held no file |
| 1 | Refused, or interrupted (resume with `--resume`) |

Each finished or interrupted run is recorded in the drive's event history
(`coldshelf events`). `--json` prints the run and its items. The server exposes the history
read-only: `GET /api/drives/{id}/restores` and
`GET /api/restores/{id}/items`. Restores are started from the command line
only.
