# Threat model

ColdShelf catalogs file names and paths, which may reveal client names, personal topics, or research projects even though file contents are never copied. The catalog should therefore be treated as private data.

## Protected assets

- the contents and metadata of a mounted source drive;
- the local SQLite catalog and its exported copies;
- the user's browser session and machine;
- the integrity of release binaries.

## Defended boundaries

### Source media

The scanner uses read-only filesystem calls and optional reads for hashing. It has no source-file write, rename, move, chmod, or delete path. Named pipes, sockets and devices are never opened. `coldshelf verify` reads through `os.Root`, read-only, so a cataloged path cannot escape the mount through `..` or symbolic links, and it never rewrites the reference hashes in the catalog. Symbolic links are not followed. The HTTP API rejects empty, relative, and non-directory scan paths.

An absolute scan path is a privileged user choice, not an untrusted file name that ColdShelf confines to an application-owned folder. Cataloging any mounted directory readable by the current OS user is the product's purpose. ColdShelf therefore does not sandbox a selected root; it relies on the user's filesystem permissions and records metadata below that root only.

### Local HTTP API

The server refuses non-loopback listen addresses. It rejects non-loopback Host headers and cross-origin requests, requires JSON for state-changing endpoints, limits JSON bodies to 1 MiB, and sets CSP, frame, referrer, and MIME-sniffing protections.

These controls reduce DNS-rebinding and malicious-web-page attacks, but they do not defend against another process already running as the same OS user. A same-user process can read the database directly.

The "Find on shelf" QR and link point to QRRadar on GitHub Pages (`pgscom.github.io`). Only when the user scans or opens it does the device send the drive's catalog ID, never its name, to GitHub, and to jsDelivr if the browser lacks a native `BarcodeDetector`. The server itself makes no request to either.

### LAN mode (opt-in)

`coldshelf serve --lan` is the only way to listen on a non-loopback address; without it the server refuses one before opening the catalog. LAN mode requires TLS (a provided certificate or one generated in memory, whose SHA-256 fingerprint is printed) and a token file of at least 32 random bytes that must be private to its owner on Unix. Requests that do not come from loopback with a loopback Host header must present the token as a bearer header or hold a session cookie obtained by posting it on the login page (`HttpOnly`, `Secure`, `SameSite=Strict`, `__Host-` prefix, HMAC-signed, 12-hour expiry, revoked on logout). Tokens are compared in constant time and failed attempts back off per IP address. Host and Origin must name loopback or an explicitly allowed host. LAN clients are read-only unless `--lan-allow-writes`: every method other than GET, HEAD and OPTIONS returns 403. Loopback requests are unchanged.

What LAN mode does not defend: a stolen token or session cookie, a hostile device on the same network that can wait out the backoff from many addresses, a user who accepts a self-signed certificate without checking its fingerprint, and exposure of the port to the internet. See [LAN.md](LAN.md).

### Catalog integrity

SQLite foreign keys, uniqueness constraints, enumerated status checks, and atomic snapshot commits prevent a failed scan from replacing the last complete snapshot. A scan also fails, rather than completing with a fraction of the drive, when its root disappears, is replaced by another directory, or stops being readable; isolated read errors under an intact root are counted and the scan completes.

Scans and verifications compare the mount's physical identity (disk WWN or serial, filesystem UUID, volume serial) with the identities recorded for the drive and refuse a mount that belongs to another drive, or a clone carrying the drive's UUIDs on another disk, unless `--force-identity` is passed; a forced run records nothing, a match never skips verify's content check, and identities shared by several drives are shown and never decide. Reading an identity only reads `/proc/self/mountinfo`, `/sys` and `/dev/disk` on Linux, or calls `GetVolumeInformationW` on Windows. See [IDENTITY.md](IDENTITY.md).

Back up the catalog with `coldshelf backup`, which copies a live catalog consistently, verifies the copy and never overwrites an existing file. Do not copy the database and its WAL files one by one while ColdShelf runs. JSON and CSV exports are portable views of each drive's latest snapshot, not complete backups. See [RECOVERY.md](RECOVERY.md).

An imported catalog is treated as untrusted structured data. ColdShelf requires
a closed source without WAL sidecars, opens it in immutable read-only mode,
checks SQLite and foreign-key integrity, rejects newer schemas and unsafe or
inconsistent metadata, detects count overflow, skips incomplete snapshots, and
commits the target migration and merge atomically. Imported complete SHA-256
values are removed by default because ColdShelf has not reread the source files;
preserving those claims requires the explicit `--trust-full-hashes` option.

### Automation hooks

`coldshelf auto` (see [AUTOMATION.md](AUTOMATION.md)) never mounts a drive, writes nothing to the catalog for a drive it cannot identify by its recorded physical identity, and never creates a catalog. Hooks are executables chosen by whoever runs `auto` (`--hook`, `--hooks-dir`): they run with that user's rights, without a shell, with a three-variable environment and a 30-second limit, and get the event as JSON on stdin (never in arguments). A hooks directory writable by another user would let that user run code as the ColdShelf user; keep it root-owned. ColdShelf opens no network connection for hooks; a hook that sends a notification is the user's own network choice.

### Releases

CI tests Windows, macOS, and Linux. Tagged releases contain SHA-256 checksums and a Syft-generated SPDX JSON SBOM. GitHub's release page and workflow history are the distribution source of record.

## Explicit non-goals in v0.1

- defending against a malicious local administrator or compromised OS;
- encrypting the catalog at rest;
- exposing the UI on the public internet, or on a LAN without `--lan` (see [LAN.md](LAN.md));
- verifying that source media is malware-free;
- proving that a quick fingerprint identifies identical content;
- functioning as a backup or recovery system.

## Reporting a vulnerability

Follow [SECURITY.md](../SECURITY.md). Do not attach a real catalog, private path list, or source-media sample to a public issue.
