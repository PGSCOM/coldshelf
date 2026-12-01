# SMART and drive events

## SMART is an indicator, not a guarantee

SMART counters can warn that a disk is wearing out. They cannot prove that it
is fine: disks also fail with clean SMART data, and many USB enclosures do not
pass SMART through at all. Only `coldshelf verify` proves that the files are
still intact. Use SMART to decide which drive to check or replace first.

## Reading a drive

ColdShelf uses `smartctl` from [smartmontools](https://www.smartmontools.org/)
(not bundled; install it with your package manager). smartctl usually needs
root to open a disk, so the recommended form runs only smartctl as root and
lets ColdShelf store its output as you:

```console
sudo smartctl --json -a /dev/sdb | coldshelf smart "Archive 03" --from-json -
sudo smartctl --json -a -d sat /dev/sdb | coldshelf smart "Archive 03" --from-json -
```

`--from-json FILE` reads a saved output instead of stdin. If your user can
open the disk (for example through a udev rule), ColdShelf can run smartctl
itself:

```console
coldshelf smart "Archive 03" --device /dev/sdb
coldshelf smart "Archive 03" --device /dev/sdb --type sat
```

Avoid `sudo coldshelf ...`: the catalog would be opened, and its WAL files
possibly created, as root.

ColdShelf runs `smartctl --json -a [-d TYPE] DEVICE`. `-a` only reads identity,
health, attributes and logs: ColdShelf never starts a self-test or changes a
disk setting. `--type` is passed as `-d` and must be one of the types that
only send read commands: `auto` (the default), `ata`, `scsi`, `nvme`, `sat`,
`sat,12`, `sat,16`, `sat,auto`, `usbcypress`, `usbjmicron` (`,0`, `,1`, `,p`,
`,p,0`, `,p,1`), `usbprolific`, `usbsunplus`, `usbasm1352r,0|1`, `sntasmedia`,
`sntjmicron`, `sntrealtek`. If smartctl says "Unknown USB bridge", use
`--type sat`, which works with most USB enclosures. The JMicron RAID types
`jmb39x` and `jms56x` are refused because smartctl passes their commands by
writing a sector of the disk, and so are `intelliprop` (switches the
controller's port), `usbjmicron,x` (may disconnect the drive) and RAID
controller types. Pipe `smartctl` yourself if you really need one of them.

### Is it the right disk?

`/dev/sdX` names change on every replug, so ColdShelf compares the serial
number and WWN that smartctl reports with the disk identities that scans and
verifications recorded (see [IDENTITY.md](IDENTITY.md)):

| Result | What happens |
|---|---|
| The serial or WWN is recorded for this drive | stored |
| It is recorded for another drive only | refused (exit 1), naming that drive; `--force-identity` stores it anyway |
| This drive has disk identities and none match, or the serial differs from its previous SMART report | stored with a warning (exit 2) |
| Nothing to compare with | stored; check `lsblk -o NAME,MODEL,SERIAL` yourself |

`usb-...` names in `/dev/disk/by-id` carry the USB bridge's serial, not the
disk's, and are not compared.

### What is stored

Each read stores one report with smartctl's whole JSON output. The values
shown and checked are:

| Value | Source |
|---|---|
| Overall self-assessment | `smart_status.passed` |
| Power-on hours, temperature | `power_on_time.hours`, `temperature.current` |
| Reallocated, pending, offline uncorrectable sectors | ATA attributes 5, 197, 198 |
| UDMA CRC errors | ATA attribute 199 |
| Attributes at or below threshold | ATA attributes whose `when_failed` is `now` or `past` |
| Media errors, critical warning, spare, wear | NVMe health log |
| Grown defects | SCSI grown defect list |
| smartctl's own verdicts | its exit status bits 2 to 7 |

A value smartctl does not report is unknown, never zero. Warnings are
computed from the stored output each time it is shown, so old reports benefit
from later checks.

### Warnings and exit status

A report has a warning when:

- the self-assessment failed (or smartctl exit bit 3, "DISK FAILING");
- an attribute is at or below its threshold now (bit 4), or was in the past (bit 5);
- the device error log has records (bit 6), or the self-test log has errors (bit 7);
- some SMART command failed, so the report may be incomplete (bit 2);
- reallocated, pending or offline uncorrectable sectors, NVMe media errors or
  SCSI grown defects are above zero;
- the NVMe critical warning is set, its spare is below threshold, or its
  rated endurance is used up;
- the UDMA CRC count rose since the drive's previous report (that one usually
  means a bad cable or USB bridge rather than a bad disk).

A connection that gives no health data at all is stored as "not available",
never as "no warnings", and does not replace the drive's last report with
data: the drive view and the CLI keep showing that one, and say that the
latest read had no data.

| Exit | Meaning |
|---|---|
| 0 | Report stored, no warnings |
| 2 | Report stored with warnings, no SMART data through this connection, or the disk may not be this drive |
| 1 | Nothing read or stored: smartctl is missing, could not open the device, does not know the USB bridge, the type is refused, or the disk belongs to another drive |

smartctl's exit status is a bitmask. Bits 0 and 1 (bad command line, device
not opened) mean nothing was read, also in a `--from-json` input. Bits 2 to 7
come with valid JSON, which ColdShelf stores.

### History

```console
coldshelf smart "Archive 03" --history
coldshelf smart "Archive 03" --history --json
```

The API serves the same list at `GET /api/drives/{id}/smart?limit=N`, newest
first, and the drive view shows the latest report with data. Reading a device
is CLI-only.

## Drive events

Every drive keeps a short history:

| Kind | Recorded when |
|---|---|
| `scanned` | a scan completes or fails |
| `verified` | a verification completes, is interrupted (cancelled, drive unplugged, or found abandoned by the next verify) or fails |
| `smart` | `coldshelf smart` stores a report |

```console
coldshelf events "Archive 03" --limit 20
coldshelf events "Archive 03" --json
```

The API serves them at `GET /api/drives/{id}/events?limit=N`, and the drive
view shows the last few. Each event has a `kind`, a time, a one-line `summary`
and a JSON `detail` (snapshot or run ID, status, counts). The table also
accepts `connected`, `restored`, `retired` and `note` for the features that
record them. A scan left `scanning` by a crash is marked failed when the
catalog is next opened, without an event. `import-catalog` does not copy
events or SMART reports; a catalog backup keeps them.
