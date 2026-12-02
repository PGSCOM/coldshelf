# Remote copies (rclone)

`coldshelf scan-remote NAME --rclone REMOTE:path [--trust-remote-hashes]`
catalogs a cloud or remote copy as a normal drive, so search, diff and
redundancy see it. Offline: `--from-json FILE` reads the output of
`rclone lsjson -R --hash --files-only REMOTE:path` saved earlier.

## What runs

Only `rclone lsjson -R --hash --files-only -- REMOTE:path` is ever executed
(no shell; the remote may not start with `-`; 6 hour timeout). ColdShelf never
downloads, uploads, deletes or lists anything else, and never calls another
rclone subcommand. The snapshot is written through the batched scan writer: it
is invisible until the listing finishes, and a failed or cut listing leaves no
complete snapshot. A remote listing is not resumable; rerun it.

A new drive gets policy site `remote`, media `cloud` (offsite for the 3-2-1
check); change it with `coldshelf policy` if it is not true.

## What is and is not verified

- Verified: nothing about content. Names, sizes and modification times are what
  the provider reports. `coldshelf verify` cannot read a remote drive.
- Without `--trust-remote-hashes` no hash is stored: the files are Unknown to
  `redundancy` and count as no copy.
- With it, a `sha256:` is stored only when the provider reported SHA-256 for
  the file (snapshot hash mode `imported`). That value was not computed by
  ColdShelf; it is the provider's claim, like `import-catalog
  --trust-full-hashes`. Redundancy counts the remote copy only because of it,
  so trust it only for providers you believe. Other algorithms (MD5, SHA-1,
  CRC32) are ignored.

## Providers that report SHA-256

Local, SFTP (when the server has `sha256sum`), Backblaze B2 (stored SHA-1 only,
so none), S3 and compatibles (usually MD5/ETag only, so none unless a checksum
was uploaded), Google Drive (MD5/SHA-1/SHA-256 for binary files), OneDrive
(varies by account type). Check with `rclone lsjson --hash` on a sample first;
a file without a SHA-256 simply stays unhashed.

Directories absent from a `--files-only` listing are synthesized from file
paths. Paths containing `..` are refused. Odd names (spaces, quotes, Unicode)
are stored as given.
