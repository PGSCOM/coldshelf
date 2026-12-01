# Back up and restore the catalog

The catalog is the only record of what sits on your unplugged drives. Losing it
means rescanning every drive. Back it up like any other irreplaceable file.

## Back up

```console
coldshelf backup --out /backups/coldshelf-2026-11-30.db
coldshelf backup --db /path/to/coldshelf.db --out backup.db --json
```

The command is safe while `coldshelf serve` or a scan is running. It uses
SQLite's `VACUUM INTO`, so the copy is one consistent snapshot of committed data;
a scan still in progress is simply not in it. Before the file appears at
`--out`, ColdShelf:

1. writes it to a hidden temporary file in the same directory;
2. always runs a full `PRAGMA integrity_check` and a `PRAGMA foreign_key_check`
   and checks the schema version; the drive, complete-snapshot, and entry
   counts are compared with the live catalog only when no other connection
   committed during the backup (SQLite's `data_version` unchanged), because a
   scan finishing mid-backup legitimately changes them;
3. flushes it to disk and gives it the final name, refusing if `--out` exists.

An existing file is never overwritten, and a copy that fails any check is
deleted. `--db` must name an existing catalog; a missing path is an error, not
an empty backup. If the process is killed mid-backup, a hidden
`.NAME.partial-*` file may remain next to `--out`; it is an unfinished copy and
safe to delete. The output reports the path, size, SHA-256, counts, and duration. Keep
the SHA-256 next to the backup; it is how you check the copy later.

### Schedule it

With cron (daily at 03:15, one file per day):

```cron
15 3 * * * /usr/local/bin/coldshelf backup --out "$HOME/coldshelf-backups/coldshelf-$(date +\%F).db" >> "$HOME/coldshelf-backups/backup.log" 2>&1
```

With a systemd user timer:

```ini
# ~/.config/systemd/user/coldshelf-backup.service
[Unit]
Description=Back up the ColdShelf catalog

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'exec /usr/local/bin/coldshelf backup --out "%h/coldshelf-backups/coldshelf-$$(date +%%F).db"'

# ~/.config/systemd/user/coldshelf-backup.timer
[Unit]
Description=Daily ColdShelf catalog backup

[Timer]
OnCalendar=daily
Persistent=true

[Install]
WantedBy=timers.target
```

```console
mkdir -p ~/coldshelf-backups
systemctl --user enable --now coldshelf-backup.timer
```

A backup on the same disk as the catalog does not survive that disk. Copy the
backups to another device (a NAS, another computer, cloud storage you trust),
and consider leaving a recent copy on each archive drive when you connect it,
so every drive carries a catalog of the whole collection. Prune old backups
yourself; ColdShelf never deletes them.

## Verify a backup later

Check that the file is unchanged since it was written, then that SQLite still
reads it as a sound database:

```console
sha256sum coldshelf-2026-11-30.db        # compare with the SHA-256 printed at backup time
sqlite3 -readonly coldshelf-2026-11-30.db 'PRAGMA integrity_check'   # must print: ok
```

On Windows use `Get-FileHash -Algorithm SHA256 FILE` in PowerShell. Use
`-readonly`: plain `sqlite3` creates an empty database when the path is wrong.

## Restore

Restoring means copying a backup file into place as the catalog. It keeps
everything: every snapshot with its original ID, failed and incomplete scan
history, full `sha256:` hashes, and import receipts.

1. Stop `coldshelf serve` and any running scan.
2. Move the broken catalog and its `-wal` and `-shm` files (if present) aside.
   Do not delete them; they may hold data the backup lacks.

   ```console
   broken=~/coldshelf-broken-$(date +%Y%m%d-%H%M%S)
   mkdir "$broken"
   mv -n ~/.config/ColdShelf/coldshelf.db* "$broken"/
   ```

   These examples use the Linux default. On macOS it is
   `~/Library/Application Support/ColdShelf/coldshelf.db`, on Windows
   `%AppData%\ColdShelf\coldshelf.db`; if you pass `--db`, use that path.
3. Verify the backup (above), then copy it to the catalog path:

   ```console
   cp -n coldshelf-2026-11-30.db ~/.config/ColdShelf/coldshelf.db
   ```

   `mv -n` and `cp -n` never overwrite; if a file is still in the way, stop and
   find out why instead of forcing it. On Windows PowerShell (`Copy-Item`
   overwrites by default, so guard it; `Move-Item` without `-Force` refuses):

   ```powershell
   $catalog = "$env:APPDATA\ColdShelf\coldshelf.db"
   $broken = "$HOME\coldshelf-broken-$(Get-Date -Format yyyyMMdd-HHmmss)"
   New-Item -ItemType Directory $broken
   Get-ChildItem "$catalog*" | Move-Item -Destination $broken
   if (Test-Path $catalog) { throw "catalog still present" }
   Copy-Item coldshelf-2026-11-30.db $catalog
   ```

4. Check the result: `coldshelf drives` should list your drives.

Drives scanned after the backup was taken are missing from the restored catalog;
rescan them.

## Caveats

- `import-catalog` is for **merging** catalogs, not restoring them. By default it
  removes `sha256:` hashes (unless `--trust-full-hashes`), copies only complete
  snapshots, and renumbers snapshot IDs. See [CATALOG_IMPORT.md](CATALOG_IMPORT.md).
- `export --format json|csv` is not a backup: it contains only each drive's
  latest snapshot. Exports stream row by row, so memory stays flat. With
  `--out`, the file is written to a temporary file and renamed over `--out`
  only after a complete write (an existing export is replaced, as before). The
  web download (`/api/export`) cannot take back bytes already sent: if the
  catalog fails mid-stream, the server logs the error and aborts the
  connection, so the browser reports a failed download instead of saving a
  truncated file.
- Never copy a live catalog with `cp`: the main file without its `-wal` file can
  be inconsistent. Use `coldshelf backup`.
