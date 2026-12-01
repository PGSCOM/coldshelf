# Drive policies, due verifications and redundancy

Three commands answer the two questions of cold storage: "which drive do I
connect this month?" and "which data has too few copies?". All three only
read the catalog, except `coldshelf policy` with a change, which writes the
drive's policy row. Nothing here ever touches a drive.

## Policies

```console
coldshelf policy "Archive 03"                                   # show
coldshelf policy "Archive 03" --site offsite --media hdd --purchased 2019-03-01
coldshelf policy "Archive 03" --verify-every-days 90            # or: default
coldshelf policy "Archive 03" --retire                          # dry run
coldshelf policy "Archive 03" --retire --yes
coldshelf policy "Archive 03" --unretire
```

| Field | Values | Default | Used by |
|---|---|---|---|
| site | `onsite`, `offsite`, `remote` | `onsite` | 3-2-1: `offsite` and `remote` count as off-site |
| media | `hdd`, `ssd`, `lto`, `optical`, `nas`, `cloud`, `other` | `hdd` | 3-2-1: media types |
| verify every | 1 to 3650 days, or `default` | global cadence | `due` |
| purchased | `YYYY-MM-DD` (not in the future) | not recorded | `due`: drives older than 5 years |
| retired | date | not retired | a retired drive is never due and never counts as a copy |

Retiring changes no file and deletes no catalog row; `--unretire` undoes it.
Because it makes data look less protected, `--retire` without `--yes` is a dry
run that shows how many contents would lose their last counted copy, and how
many files on the drive have no full SHA-256 (their other copies are unknown).
The UI shows the policy read-only in the drive view.

## `coldshelf due`

The verification cadence of a drive is, in order:

1. its own `--verify-every-days`;
2. 180 days if it was bought more than 5 years ago;
3. otherwise 365 days.

A drive is due when any of these holds (retired drives never are):

| Reason | Meaning |
|---|---|
| never verified | no complete verification yet |
| overdue | the cadence has passed since the last **complete** verification |
| due soon | the cadence passes within `--within DAYS` |
| unfinished | the latest run is running or interrupted: resume it with `verify --resume` |
| failed | the latest run failed (for example, the drive was unplugged) |
| problems | the last complete run found corrupt, modified, missing or unreadable files |

An interrupted or failed run never counts as a verification. A drive scanned
without `--hash full` cannot be verified: rescan it with full hashes first.

Exit status: 0 when nothing is due, 2 when at least one drive is due, 1 on
error, so a cron job or systemd timer can notify only when there is work.
`GET /api/due?within=DAYS` returns the same list; the library view shows the
drives due in the next 30 days.

## `coldshelf redundancy`

```console
coldshelf redundancy                 # at least 2 copies
coldshelf redundancy --min-copies 3 --limit 200 --json
```

A **content** is a full SHA-256 plus a size. It has as many copies as
**distinct, non-retired drives** whose latest complete scan holds it:

- two copies on the same drive count once: they fail together;
- a retired drive's copy does not count;
- a copy that verification found corrupt, modified, missing or unreadable
  does not count. The results used are those of the latest complete
  verification against the drive's latest snapshot, plus any newer run; a
  later clean verification, or a rescan, counts the copy again;
- files without a full SHA-256 (scanned with `--hash none` or `quick`) are
  **unknown**, never safe: a quick fingerprint is not proof of a copy.

The report gives:

- totals of hashed contents, contents below `--min-copies`, contents with one
  copy, and contents with **no valid copy** (only on retired drives, or every
  copy damaged);
- 3-2-1: contents on at least 3 drives, of at least 2 media types, with at
  least one off-site drive, and how many meet each rule;
- per drive, its single point of failure: the contents whose only valid copy
  it holds, and its unhashed files;
- the largest contents below `--min-copies`, with the drives and a path for
  each (`--limit`, default 50).

Different files at the same path on two drives are two different contents,
each with its own copies; neither is a copy of the other.

Exit status: 2 when some content is below `--min-copies`, when some files
have no full SHA-256 (unless `--allow-unhashed`), or when there is no hashed
file at all; 0 otherwise; 1 on error.

`GET /api/redundancy?min_copies=N&limit=N` returns the same report as JSON.
The library view shows a summary.

### Scale

The report is one SQL aggregation over the latest snapshot of every drive,
streamed to the program, which keeps only the largest under-copied contents in
memory. It uses the existing indexes. On a laptop (Intel Core Ultra 5), with
files spread over three drives:

| Files | Report |
|---:|---:|
| 200,000 | 0.6 s |
| 1,000,000 | 3.2 s |

```console
COLDSHELF_BENCH_ENTRIES=1000000 go test -run '^$' -bench '^BenchmarkRedundancyScale$' -benchtime=1x ./internal/catalog
```
