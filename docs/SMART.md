# SMART and drive events

## SMART is an indicator, not a guarantee

SMART counters can warn that a disk is wearing out. They cannot prove that it
is fine: disks also fail with clean SMART data, and many USB enclosures do not
pass SMART through at all. Only `coldshelf verify` proves that the files are
still intact. Use SMART to decide which drive to check or replace first.

## Reading a drive

```console
sudo coldshelf smart "Archive 03" --device /dev/sdb --db ~/.config/ColdShelf/coldshelf.db
sudo coldshelf smart "Archive 03" --device /dev/sdb --type sat --db ~/.config/ColdShelf/coldshelf.db
```

ColdShelf runs `smartctl --json -a [-d TYPE] DEVICE` from
[smartmontools](https://www.smartmontools.org/) (not bundled; install it with
your package manager). `-a` only reads identity, health, attributes and logs:
ColdShelf never starts a self-test or changes a disk setting. smartctl usually
needs root to open a disk, so pass `--db` with your own catalog when you use
`sudo`.

`--type` is passed to smartctl as `-d`. Leave it at `auto`; if smartctl says
"Unknown USB bridge", use `--type sat`, which works with most USB enclosures.

The output names the device, model and serial number that smartctl read.
ColdShelf cannot tell which `/dev/sdX` belongs to which cataloged drive, so
check that it is the drive you named (`lsblk -o NAME,MODEL,SERIAL`).

Each read stores one report with these values, plus smartctl's whole JSON
output for later inspection:

| Value | Source (ATA attribute) |
|---|---|
| Overall self-assessment | `smart_status.passed` |
| Power-on hours | `power_on_time.hours` |
| Temperature | `temperature.current` |
| Reallocated sectors | 5 `Reallocated_Sector_Ct` |
| Pending sectors | 197 `Current_Pending_Sector` |
| Offline uncorrectable | 198 `Offline_Uncorrectable` |
| UDMA CRC errors | 199 `UDMA_CRC_Error_Count` |

NVMe and SAS disks report the self-assessment, hours and temperature only. A
value smartctl does not report is stored as unknown, never as zero.

### Warnings and exit status

A report has a warning when the self-assessment failed, when reallocated,
pending or offline uncorrectable sectors are above zero, or when the UDMA CRC
count rose since the drive's previous report (that one usually means a bad
cable or USB bridge rather than a bad disk).

| Exit | Meaning |
|---|---|
| 0 | Report stored, no warnings |
| 2 | Report stored with warnings, or the connection gave no SMART data (stored as "not available") |
| 1 | Nothing read: smartctl is missing, could not open the device, or does not know the USB bridge. Nothing is stored |

smartctl's own exit status is a bitmask. Bits 0 and 1 (bad command line,
device not opened) mean nothing was read. Bits 2 to 7 report disk problems or
failed commands and still come with valid JSON, which ColdShelf stores.

### History

```console
coldshelf smart "Archive 03" --history
coldshelf smart "Archive 03" --history --json
```

The API serves the same list at `GET /api/drives/{id}/smart?limit=N`, newest
first, and the drive view shows the latest report. Reading a device is
CLI-only.

## Drive events

Every drive keeps a short history:

| Kind | Recorded when |
|---|---|
| `scanned` | a scan completes or fails |
| `verified` | a verification completes, is interrupted (cancelled, drive unplugged) or fails |
| `smart` | `coldshelf smart` stores a report |

```console
coldshelf events "Archive 03" --limit 20
coldshelf events "Archive 03" --json
```

The API serves them at `GET /api/drives/{id}/events?limit=N`, and the drive
view shows the last few. Each event has a `kind`, a time, a one-line `summary`
and a JSON `detail` (snapshot or run ID, status, counts). The table also
accepts `connected`, `restored`, `retired` and `note` for the features that
record them. `import-catalog` does not copy events or SMART reports; a catalog
backup keeps them.
