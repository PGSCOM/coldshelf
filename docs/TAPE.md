# LTO tapes (LTFS)

A drive in the catalog can be an LTO tape mounted with LTFS: scan, verify and
restore read it like any other mounted volume. What differs is the cost of
seeking. A tape reads fast only while it streams forward; every jump back
means a rewind of several seconds to minutes, and reading files in path order
jumps around the tape as often as the files were written out of that order.

`--order tape` on `verify` and `restore` reads files in the order they sit on
the tape instead:

```console
coldshelf verify "LTO 0042" --path /mnt/ltfs --order tape
coldshelf restore "LTO 0042" --path /mnt/ltfs --dest /srv/restored/lto0042 --order tape
```

## How the order is found

LTFS publishes each file's position as extended attributes: the partition
(`user.ltfs.partition` on Linux, `ltfs.partition` on macOS) and the first
block (`user.ltfs.startblock`, `ltfs.startblock`). Before reading anything,
coldshelf reads those two attributes for every file of the run (metadata
only, from the LTFS index in memory; no file is opened) and sorts by
partition, start block, then path. Files without them (not on an LTFS
volume, missing from the tape, or with values coldshelf cannot parse) go last,
in path order, and are handled as usual: a missing file is still reported
missing.

`--order tape` works on Linux and macOS. Elsewhere it is refused before a run
is created. The default stays `--order path` (BINARY path order); there is no
automatic detection, because path order is the right choice for disks.

## Resuming

The order is stored with the run. `--resume` reads in the run's own order,
with or without `--order`; passing a different `--order` is refused. A
resumed tape run reads the attributes again, rebuilds the same sorted list
and continues after the last committed file's position in it. That is exact
as long as the files' positions did not change, which holds for a tape that
is mounted read-only and not rewritten between the interruption and the
resume. The catalog snapshot itself never changes.

If the positions did change, a resume could skip files, so it refuses
instead: the last committed file must sit exactly where the run's committed
file count says, and a tape run completes only after dealing with every file
of its list. Otherwise the run ends `failed` ("tape order changed since the
run started"); start a new run. An error reading an attribute (other than
"no such attribute") never moves a file to the end: it interrupts the run,
which you can resume once the mount reads cleanly. Ctrl-C and the run's
heartbeat keep working while the order is being built.

## Recommended use

1. Mount the tape read-only. With the LTFS reference implementation:
   `ltfs -o devname=/dev/sg1 -o ro /mnt/ltfs`. A read-only mount rules out any
   index update or write by anything else, and keeps start blocks stable.
2. Scan it once with `--hash full` (`coldshelf scan /mnt/ltfs --name "LTO 0042"
   --hash full`). The scan walks directories; only verify and restore need
   the tape order.
3. Verify it with `--order tape`, and restore from it with `--order tape`.
   `--max-rate` works as usual, but throttling a tape below its minimum
   streaming speed makes it stop and reposition ("shoe-shining"); prefer no
   limit on tapes.
4. Optional: keep a copy of the catalog on the tape (a `coldshelf backup`
   file written when the tape is mounted read-write, before archiving), so
   the tape describes itself even without your computer.

Memory: a tape-order run holds the run's files in memory while it reads (a
few hundred bytes per file, about 1 GB for four million files).
