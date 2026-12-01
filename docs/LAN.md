# LAN mode

By default `coldshelf serve` listens on loopback only and refuses any other
address. LAN mode is an explicit opt-in that shares the interface and the API
with other devices on your network (a laptop browsing the catalog of the
machine the drives plug into), behind TLS and a secret token. Nothing changes
unless you pass `--lan`.

## Quick start

```console
coldshelf token new --out ~/.config/ColdShelf/lan-token
coldshelf serve --lan --listen 192.168.1.10:4877 \
  --token-file ~/.config/ColdShelf/lan-token --tls-self-signed
```

The server prints the URL, whether LAN clients may change anything, the host
names it accepts, and the SHA-256 fingerprint of its certificate:

```text
Open:    https://192.168.1.10:4877
LAN:     on, TLS, token required for non-loopback clients
Access:  read-only (start with --lan-allow-writes to allow changes)
Hosts:   192.168.1.10
SHA-256: 3A:9F:...:C4
```

Open the URL on the other device, compare the fingerprint the browser shows
for the certificate with the one printed by the server, and paste the token on
the login page.

## Flags

| Flag | Meaning |
|---|---|
| `--lan` | Turn LAN mode on. Every other flag in this table requires it. |
| `--listen ADDR:PORT` | Any address. A concrete IP is accepted as a host name automatically. Listening on all interfaces (`0.0.0.0:4877`, `:4877`) requires at least one `--allowed-host`. |
| `--token-file FILE` | Required. Hex of at least 32 random bytes, created by `coldshelf token new` (or `openssl rand -hex 32`). On Unix the file must not be accessible by group or others (`chmod 600`). |
| `--tls-cert C --tls-key K` | Serve your own PEM certificate and key. |
| `--tls-self-signed` | Generate a certificate in memory at start-up (ECDSA P-256, valid one year, names: loopback, the listen IP, every `--allowed-host`). It is never written to disk, so its fingerprint changes on every start. |
| `--allowed-host NAME` | A host name or IP that LAN browsers use, repeatable (`--allowed-host nas.lan --allowed-host 192.168.1.10`). |
| `--lan-allow-writes` | Let LAN clients use mutating routes. Off by default. |

One of the two TLS forms is required: LAN mode never serves plain HTTP.

`coldshelf token new --out FILE` writes a new token with mode 0600 and refuses
to replace an existing file. To rotate the token, create a new file and restart
the server with it; every session ends with the restart.

## Who must authenticate

A request is **local** when the connection comes from a loopback address and
its Host header names loopback (`localhost`, `127.0.0.1`, `[::1]`). Local
requests behave exactly as without `--lan`: no token, writes allowed. This
keeps the CLI-adjacent workflow on the ColdShelf machine unchanged and matches
the threat model, where a same-user process can read the catalog file anyway.

Every other request must authenticate, including a loopback connection that
names a LAN host (a local reverse proxy forwarding LAN traffic is treated as
LAN, not as local):

- API clients send `Authorization: Bearer <token>`.
- Browsers are sent to `/login`, where posting the token sets a session
  cookie: `__Host-coldshelf_session`, `HttpOnly`, `Secure`,
  `SameSite=Strict`, signed with HMAC-SHA-256 under a per-process key, valid
  for 12 hours. **Sign out** in the top bar (`POST /logout`) revokes it.
  Restarting the server ends every session.
- Tokens are compared in constant time. After three failed attempts from one
  IP address, that address waits 1 s, then 2 s, 4 s and so on up to 5 minutes
  between attempts (`429` with `Retry-After`), even with the right token. A
  success, or an hour without failures, clears the count.
- Requests without credentials get `401` on `/api/` and a redirect to
  `/login` elsewhere. Only `/login`, `/styles.css` and `/mark.svg` are served
  before authentication.

```console
curl --cacert cert.pem -H "Authorization: Bearer $(cat lan-token)" \
  https://nas.lan:4877/api/drives
```

## Read-only by default

Unless the server was started with `--lan-allow-writes`, an authenticated LAN
request may only use `GET`, `HEAD` and `OPTIONS`. Every other method returns
`403`: starting scans and verifications, cancelling jobs, editing drives,
policies, projects and labels, and any route added later. The interface hides
the scan, rescan and verify controls on a read-only connection. Local requests
can still write.

Even with `--lan-allow-writes`, LAN clients cannot do more than the local
interface can: scans and verifications only read the drives, and the HTTP API
has no restore, delete or retire route.

## Host and Origin checks

Host and Origin headers must name loopback or one of the allowed hosts
(case-insensitive). This blocks DNS rebinding: a web page on another name
cannot make a browser talk to ColdShelf. Cross-origin requests from other
sites, including a cross-site login form, are refused before any token check.

## Limits

- Anyone who has the token has the catalog: file names and paths across every
  drive. Keep the token file private and the network trusted.
- LAN mode is meant for a home or office LAN, not for the internet. Do not
  forward the port through a router.
- The self-signed certificate is only as good as your fingerprint check on
  the first connection.
- On Windows the token file's permissions are not checked; keep it in your
  user profile.
