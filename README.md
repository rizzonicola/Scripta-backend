# Scripta Backend

Self-hosted Go backend for **Scripta**, a local-first Markdown notes app.
It provides delta sync, JWT authentication with rotating refresh tokens,
per-user storage quotas, resumable PDF/image attachments, and a built-in web
admin dashboard. Application metadata lives in SQLite/libSQL; attachment bytes
are stored separately under `BLOB_DIR` with user-scoped SHA-256 paths.

- **Local-first sync**: ID-based delta protocol with last-write-wins conflict
  resolution and a server-stamped pull cursor.
- **SQLite / libSQL**: WAL mode, CGO driver `go-libsql`, optional Turso
  embedded-replica mode.
- **Authentication**: HS256 access tokens, single-use rotating refresh tokens,
  persistent revocation, per-device logout and logout-all.
- **Admin dashboard**: create/block/delete users, reset passwords, set storage
  quotas, toggle the sync rate limit.
- **Allegati**: PDF e immagini con metadati nel delta sync e byte su file system,
  upload riprendibile a blocchi, download HTTP Range e quota per utente.
- **Operations:** health endpoints, graceful shutdown, automatic tombstone
  purge, WAL checkpointing and space reclaim.

## Requirements

- **Go 1.26.12** exactly (see [Toolchain pin](#toolchain-pin)).
- **CGO enabled** and a C compiler (`gcc`) plus glibc headers. The official
  `go-libsql` prebuilt library is glibc-based: Debian/Ubuntu work, Alpine/musl
  does not.
- For Docker: any recent Docker or Podman with Compose.

### Toolchain pin

`go.mod` declares `go 1.26.0` / `toolchain go1.26.12`, and CI, the Dockerfile and
the documented commands all pin **1.26.12**. The pin keeps builds reproducible
and includes the standard-library security fixes that `govulncheck` reports for
older patches (`GO-2026-6859`, `GO-2026-7037`, `GO-2026-7039`,
`GO-2026-7052`). The official `go-libsql` prebuilt archive links successfully
with this toolchain; the previous 1.26.10 pin is no longer needed.

CI runs `govulncheck` without an allowlist: any reachable vulnerability fails
the build.

## Project layout

```
notes-server/
├── main.go                          # entrypoint, config, routing, maintenance loops
├── go.mod / go.sum
├── Dockerfile                       # multi-stage Debian bookworm, CGO_ENABLED=1
├── docker-compose.yml
├── internal/
│   ├── auth/                        # JWT, refresh tokens, bcrypt, admin sessions
│   ├── db/                          # SQLite open/migrations and repositories
│   │   ├── notes_repo.go            # notes (LWW, tombstones)
│   │   ├── attachments_repo.go      # allegati (LWW, tombstones)
│   │   ├── blobs_repo.go            # blob e sessioni di upload
│   │   ├── folders_repo.go          # folders
│   │   ├── ordering_repo.go         # opaque per-account ordering blob
│   │   ├── storage_repo.go          # per-account storage usage
│   │   ├── refresh_tokens_repo.go   # refresh-token families and rotation
│   │   ├── revocations_repo.go      # persistent JWT revocations
│   │   ├── sync_state_repo.go       # monotonic server stamp / cursor
│   │   └── maintenance.go           # tombstone purge, vacuum, WAL checkpoint
│   ├── blobs/                       # validazione, MIME sniffing e store su disco
│   ├── handlers/                    # auth, sync, blob, settings, notes, admin
│   ├── httpx/                       # JSON helpers and stable error codes
│   ├── middleware/                  # JWT, rate limit, CSRF, gzip, headers, request ID, timing, IP
│   └── models/                      # API DTOs and protocol capabilities
├── scripts/
│   ├── check-govulncheck.py         # CI vulnerability gate (no allowlist)
│   └── record_golden_contract.sh    # regenerate golden contract fixtures
├── testdata/                        # contract and golden fixtures
└── web/templates/                   # admin login and user-management UI
```

The database (users, folders, notes, attachment metadata, blob index, settings,
ordering and tokens) lives in SQLite/libSQL. Completed attachment bytes and
resumable upload parts live under `BLOB_DIR`. With Docker both are stored in the
`notes-data` volume (`/data/app.db` and `/data/blobs`).

## Quick start (local)

```bash
export JWT_SECRET="$(openssl rand -base64 48)"
export ADMIN_USER=admin
export ADMIN_PASS='change-me-with-a-real-password'  # placeholder: the server refuses it, replace it (e.g. openssl rand -base64 24)
export CGO_ENABLED=1

go build -o notes-server .
./notes-server
```

The server listens on `127.0.0.1:8080` only (loopback): the bare binary
does not expose itself on the LAN by default. Set `HOST=0.0.0.0` to
listen on all interfaces (for example behind a reverse proxy on
another host, or in a container — the Docker image already sets
`HOST=0.0.0.0`, and Compose publishes it on `127.0.0.1` of the host). The admin dashboard is at
`http://localhost:8080/admin`. There is no self-registration: the
administrator creates user accounts from the dashboard.

`JWT_SECRET` must be at least 32 characters and `ADMIN_PASS` at least 12,
they must differ from each other, and placeholder values (including
examples from older documentation and variants with numeric suffixes
such as `password1234`) or near-constant values are rejected at startup.
Generate real secrets with `openssl rand -base64 48`.

> The admin session cookie is `Secure`. Browsers treat `localhost` as a secure
> context, so local development works over plain HTTP; any other host needs
> HTTPS (reverse proxy or tunnel), otherwise the browser will not send the
> cookie.

## Docker

```bash
cp .env.example .env    # then fill in JWT_SECRET, ADMIN_USER, ADMIN_PASS
docker compose up -d --build
```

Compose binds the service to `127.0.0.1:8080` only and persists `/data` in the
`notes-data` volume. Put a TLS-terminating reverse proxy (Cloudflare Tunnel,
Caddy, nginx) in front of it. The container runs as a non-root user with a
read-only root filesystem (`read_only`, `cap_drop: [ALL]`,
`no-new-privileges`, tmpfs `/tmp`; only `/data` is writable) and uses
`/readyz` (database ping) as its healthcheck; `/healthz` remains a
DB-independent liveness probe.

A prebuilt multi-arch image (`linux/amd64` + `linux/arm64` under the same
tag) is published to the GitHub Container Registry as
`ghcr.io/rizzonicola/scripta-backend:latest` (version tags `vX.Y.Z` publish
the matching image tag); Docker automatically pulls the variant for your
architecture. The Compose file builds locally by default — point `image:` at
the GHCR image and drop `build:` to use the prebuilt one instead.

### Memory

`GOMEMLIMIT` is not set by the server: the right value depends on the
container's memory limit. Set `mem_limit` in `docker-compose.yml` and
`GOMEMLIMIT` to 80–90% of it (for example `mem_limit: 768m` and
`GOMEMLIMIT=640MiB`). `SYNC_MEMORY_BUDGET_BYTES` already bounds the memory of
in-flight sync bodies; `GOMEMLIMIT` makes the Go runtime collect earlier so the
container is not OOM-killed by the rest of the heap. Measured (SCR-15): a
60.5 MiB push adds ~68 MiB of heap (1.1× the body); a 195 MiB full resync adds
~320 MiB of heap right after the response is built.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `DB_PATH` | `data/app.db` | SQLite database file for users, sync metadata, blob index and upload sessions. File bytes live separately under `BLOB_DIR`. |
| `JWT_SECRET` | **required** (≥ 32 chars) | HMAC key for access tokens. Missing, short or placeholder values block startup. |
| `JWT_TTL` | `1h` | Access-token lifetime (Go duration). Maximum `720h` (30 days), matching the revocation retention. |
| `REFRESH_TOKEN_TTL` | `2160h` (90 days) | Sliding refresh-token lifetime; each rotation renews it. Maximum `8760h` (1 year). |
| `ADMIN_SESSION_TTL` | `8h` | Admin dashboard cookie lifetime. Maximum `168h` (7 days). |
| `ADMIN_USER` | **required** | Dashboard login username. |
| `ADMIN_PASS` | **required** (≥ 12 chars) | Dashboard login password. |
| `SYNC_MAX_BODY_BYTES` | `67108864` (64 MiB) | Maximum body size for `POST /api/v1/sync`. |
| `SYNC_MEMORY_BUDGET_BYTES` | `201326592` (192 MiB) | Total in-flight memory budget for sync bodies. Requests are weighted by `Content-Length`; a request waits at most 15 s for budget, then gets `503` with `Retry-After: 1`. |
| `GOMEMLIMIT` | *(unset)* | Soft heap limit read by the Go runtime. Set it to 80–90% of the container memory limit (e.g. `640MiB` with `mem_limit: 768m`); `SYNC_MEMORY_BUDGET_BYTES` bounds only the sync bodies, not the rest of the heap. |
| `ACCOUNT_CACHE_TTL` | `5s` | In-process TTL for account status and server settings. Writes through the repositories invalidate immediately; `0` disables the cache (one DB read per authenticated request). |
| `TRUSTED_PROXIES` | *(empty)* | Comma-separated IPs/CIDRs of trusted reverse proxies. Forwarding headers are honored only from these peers. |
| `TRUSTED_CLIENT_IP_HEADER` | `none` | Single forwarding header trusted from `TRUSTED_PROXIES`: `cf-connecting-ip`, `x-forwarded-for`, or `none`. Set `cf-connecting-ip` only when the proxy overwrites it (Cloudflare Tunnel does); stock nginx/Caddy forward the client-supplied value. Any other value blocks startup. |
| `TURSO_SYNC_URL` | *(empty)* | libSQL/Turso primary for embedded-replica mode (`libsql://`, `https://`, `wss://`; `http://`/`ws://` only for loopback). Empty = pure local database. |
| `TURSO_AUTH_TOKEN` | *(empty)* | Auth token for `TURSO_SYNC_URL`. |
| `TURSO_SYNC_INTERVAL` | `0` | Automatic replica sync interval (Go duration). `0` = sync only on open. |
| `ATTACHMENTS_ENABLED` | `true` | `false`, `0`, `no` or `off` disables attachment routes and sync capability. |
| `BLOB_DIR` | `<directory of DB_PATH>/blobs` (Docker: `/data/blobs`) | Root directory for completed blobs and resumable upload parts. A missing/unwritable directory disables attachments without stopping the server. |
| `ATTACHMENT_MAX_BYTES` | `104857600` (100 MiB) | Maximum size of one attachment; accepted range is 1 byte to 2 GiB. Out-of-range values block startup. |
| `ATTACHMENT_CHUNK_BYTES` | `4194304` (4 MiB) | Recommended upload chunk size, clamped to 256 KiB–16 MiB. |
| `HOST` | `127.0.0.1` (Docker image: `0.0.0.0`) | HTTP listen address: an IP or hostname, without port. The bare binary binds loopback only; set `0.0.0.0` explicitly for LAN/container exposure. |
| `PORT` | `8080` | HTTP listen port. |

Configuration is fail-closed: any variable that is set but invalid
(unparseable duration or number, negative/zero where a positive value is
required, TTL above its maximum, malformed `HOST`) blocks startup with an
explicit error instead of silently falling back to the default. The only
clamp is `ATTACHMENT_CHUNK_BYTES`, which is coerced into 256 KiB–16 MiB.

## API

Base URL: `http://<host>:8080/api/v1`

All responses are JSON (`application/json; charset=utf-8`) except the Markdown
download. Sync timestamps (`created_at`, `updated_at`, `deleted_at`,
`last_synced_at`, `server_time`) are Unix **milliseconds**. `expires_at` and
`refresh_expires_at` are Unix **seconds**.

Errors use HTTP status codes plus a stable `code` field where applicable.

### Authentication

Users are created by an administrator. Usernames are **case-sensitive**
(`Mario` and `mario` are different accounts), 3–64 ASCII characters
(letters, digits, dot, hyphen, underscore). User passwords are hashed with
bcrypt.

#### `POST /api/v1/auth/login`

```json
{
  "username": "mario.rossi",
  "password": "plain-text-password"
}
```

Response `200`:

```json
{
  "token": "eyJhbGciOiJIUzI1NiIs...",
  "expires_at": 1767225600,
  "refresh_token": "opaque-single-use-token",
  "refresh_expires_at": 1775001600,
  "user_id": "b3f1c2...",
  "username": "mario.rossi"
}
```

Send the access token as `Authorization: Bearer <token>`.

Errors: `400` (missing fields), `401` (`invalid_credentials`), `403`
(`account_blocked`, only after a correct password), `429` (`rate_limited`,
with `Retry-After`). Login is rate-limited per client IP (0.5 req/s, burst 5)
and uses a minimum response time to reduce user-enumeration timing leaks.

#### `POST /api/v1/auth/refresh`

```json
{ "refresh_token": "opaque-single-use-token" }
```

Returns the same shape as login with a new access token and a new refresh
token. Refresh tokens are single-use and rotate on every call. Reusing an
already-rotated token revokes the entire token family and returns `401`
(`invalid_grant`). Rate limit: 2 req/s, burst 20 per client IP.

#### `POST /api/v1/auth/logout`

Public route. Accepts either a valid Bearer access token, a refresh token in the
body, or both:

```json
{ "refresh_token": "opaque-single-use-token" }
```

Revokes the presented access token and/or the refresh-token family. If a refresh token is presented but is unknown or belongs to another account, the access token is still revoked but the response is `401` (`invalid_grant`), so the client knows the refresh family was not closed by this call. Works even
when the access token has expired, as long as the refresh token is presented.
Response: `{"status":"ok"}` when the presented credentials are valid and coherent; `401` (`invalid_grant`) if a presented refresh token is unknown or belongs to another account, or if neither credential is valid. Rate limit:
2 req/s, burst 20 per client IP.

#### `POST /api/v1/auth/logout-all`

Requires a valid access token. Revokes every refresh-token family and every
access token for the user, including the current session. Response:
`{"status":"ok"}`.

### `POST /api/v1/sync`

Requires JWT. The only synchronization endpoint: the client pushes locally
modified folders/notes and receives everything changed on the server since its
cursor. Conflicts are resolved per row with **last-write-wins** on
`updated_at`.

Request:

```json
{
  "last_synced_at": 1756900000000,
  "folders": [
    {
      "id": "f-1",
      "name": "Work",
      "parent_id": null,
      "updated_at": 1756900000000,
      "deleted_at": null
    }
  ],
  "notes": [
    {
      "id": "n-1",
      "title": "Meeting",
      "content": "# Meeting\n\n...",
      "folder_id": "f-1",
      "is_favorite": false,
      "is_pinned": false,
      "order_index": 0,
      "created_at": 1756800000000,
      "updated_at": 1756900000000,
      "deleted_at": null
    }
  ],
  "ordering": {
    "base_version": 3,
    "data": { "folder_order": ["f-1"], "note_order": { "f-1": ["n-1"] } }
  }
}
```

- `last_synced_at`: the `server_time` of the last successful sync (`0` on the
  first sync).
- `folders` / `notes`: only dirty entities. A non-null `deleted_at` is a
  tombstone.
- `attachments`: optional opt-in array. Omit the key to preserve legacy behavior;
  send `[]` to opt in and receive an `attachments` array in the response. Active
  rows are pushed only after their blob upload has completed.
- `ordering` is optional. It carries the complete, server-opaque positioning
  blob (folder order, per-view sorting, manual note order) plus the version it
  was built from. Maximum 1 MiB.

Limits: `id` ≤ 64 bytes without control characters; folder `name` is truncated
to 255 characters (empty becomes `Senza nome`); note `title` is truncated to
1024 characters; at most 100,000 entities per request.

Server behavior, in one transaction:

1. **Push** — conditional upsert per row: applied only if the client
   `updated_at` is ≥ the stored value. Client timestamps later than
   *now + 5 minutes* are clamped to server time. Notes require a positive
   `created_at` that does not exceed `updated_at`.
2. **Cascade** — deleting a folder soft-deletes its active subfolders, notes
   and attachments.
3. **Ordering** — the blob is applied only when `base_version` matches the
   current version. A stale push is ignored; the response always carries the
   authoritative state.
4. **Pull** — returns the user's entities with `synced_at` in
   `(last_synced_at, server_time]`, computed after the push. This includes the
   echo of accepted changes and the winning server row when the client lost the
   LWW comparison.
5. **Quota** — if the account has a storage quota and the push would increase
   usage beyond it, the whole batch is rejected with `409` (`quota_exceeded`).
   Deletions that free space remain possible.

Folder parents must exist in the batch or on the server, and cycles are
rejected. Active notes/attachments pushed into a deleted (tombstone) or
missing folder are rejected with `invalid_folder_id` so the client can repair
them (for example by moving them to the root) instead of creating invisible
rows. An active row with a missing/zero `updated_at` is rejected with
`invalid_updated_at` rather than being promoted to server time. Tombstones
are accepted even when legacy fields are no longer valid (for example an old
attachment MIME type), so deletions can always propagate. A row that would
lose last-write-wins against a newer server version never blocks the batch:
the winning version is returned in the pull instead (rows rejected for malformed identifiers or timestamps still reject the batch). The batch is atomic: any `422` or error rolls back everything and no
`server_time` is returned, so the client does not advance its cursor.

Response `200`:

```json
{
  "server_time": 1756900001234,
  "full_resync": false,
  "folders": [],
  "notes": [],
  "caps": { "proto": 2 },
  "ordering": { "version": 4, "data": { "folder_order": ["f-1"] } },
  "storage": { "usage_bytes": 123456, "quota_bytes": 0 }
}
```

- `server_time` is the next cursor. The client stores it only after applying
  the response.
- `full_resync: true` means the cursor was negative, in the future, or older
  than the 30-day tombstone retention. The response then contains the complete
  active state, and the client must drop local clean rows that are absent.
- `ordering` is always present on servers that support it. `version` is the
  authoritative version after any accepted push.
- `storage.quota_bytes = 0` means unlimited.
- `caps.proto` is the contract version (`2`). The same value is sent in the
  `X-Scripta-Proto` header on `/healthz` and on sync `200` responses.
  `caps.attachments` is present and `true` only when blob storage is active.
- Deletions travel as tombstones for 30 days from server acceptance.

Optional request header: `X-Scripta-Client: scripta/<version>`. It is used only
in server logs.

Errors:

| Status | When | Body |
|---|---|---|
| `400` | Invalid JSON | `{"error":"..."}` |
| `401` | Missing, expired or revoked token | `{"error":"...","code":"missing_token\|invalid_token\|revoked_token\|invalid_account"}` |
| `403` | Account blocked by an administrator | `{"error":"...","code":"account_blocked"}` |
| `405` | Method other than `POST` | `{"error":"..."}` |
| `409` | Push would exceed the storage quota | `{"error":"...","code":"quota_exceeded"}` |
| `413` | Body over `SYNC_MAX_BODY_BYTES`, or more than 100,000 entities | `{"error":"..."}` |
| `422` | At least one entity rejected; entire batch rolled back | `{"error":"...","rejected":[{"kind":"folder\|note\|attachment","id":"...","reason":"invalid_id\|invalid_parent_id\|invalid_folder_id\|invalid_created_at\|invalid_updated_at\|invalid_kind\|invalid_mime\|invalid_size\|invalid_sha256\|blob_missing"}]}` |
| `429` | Per-user sync rate limit exceeded | `{"error":"...","code":"rate_limited"}` with `Retry-After` |
| `500` | Internal error | `{"error":"..."}` |
| `503` | Database busy; retry | `{"error":"..."}` with `Retry-After: 1` |

Sync is **idempotent**: resending the same body after a network failure
produces the same final state.

Rate limit: 2 req/s, burst 60 per authenticated user. It is enabled by default,
can be toggled globally, and can be exempted per user from the admin dashboard.

### Allegati

Gli allegati sono un'estensione opt-in e additiva del protocollo di sync. Un
client invia la chiave `attachments` (anche come array vuoto `[]`) per ricevere
la corrispondente pull; senza la chiave il server non restituisce il campo. I
metadati (nome, cartella, tipo, SHA-256, dimensione, preferito/fissato e date)
seguono LWW e tombstone come le note. I byte non transitano mai nel JSON di
sync.

Le rotte autenticate sono:

| Rotta | Metodi | Funzione |
|---|---|---|
| `/api/v1/blobs/config` | `GET` | capability e limiti effettivi |
| `/api/v1/blobs/upload` | `POST`, `HEAD`, `PATCH`, `DELETE` | crea/riprende, interroga, accoda blocchi o annulla una sessione |
| `/api/v1/blobs/download?sha256=<hex64>` | `GET`, `HEAD` | scarica il blob con supporto `Range`/`If-Range` |

Il server verifica SHA-256 e firma MIME sui byte finali, applica limiti di
file/blocco/sessioni, quota e rate limit per utente. Il namespace è per utente:
non esiste deduplicazione fra account. I download sono `attachment`, con CSP
sandbox e senza gzip. Se la funzione non è attiva tutte le rotte blob rispondono
`404 attachments_disabled`; in modalità replica Turso la funzione viene
spenta automaticamente.

Il contratto completo, incluse DTO, codici d'errore, sequenza di upload,
validazioni e regole di tolleranza, è in [`docs/ATTACHMENTS.md`](docs/ATTACHMENTS.md).

### `POST /api/v1/ordering/reset`

Requires JWT. Clears the account's positioning blob and increments its version,
so every client applies the empty state on the next sync instead of restoring a
stale local copy. Response: `{"version": 5}`.

### `GET /api/v1/user/settings`

Requires JWT. Returns the authenticated user's preferences. If nothing was ever
saved, returns defaults without writing to the database.

```json
{
  "theme": "system",
  "color_scheme": "dark_teal",
  "language": "it",
  "font_family": "Inter",
  "font_size": 16,
  "line_spacing": 1.6,
  "layout": "split",
  "updated_at": 1756950000000
}
```

### `PUT /api/v1/user/settings`

Requires JWT. Replaces the full settings object (not a partial patch): every field except `updated_at` must be present, otherwise `400` and nothing is saved.
`font_size` must be between 8 and 48, `line_spacing` between 0.8 and 3.0, and
enum fields must use supported values. `updated_at` is ignored on input and
recomputed by the server. Errors: `400`, `401`, `500`.

### `GET /api/v1/notes/download?id=<note-id>`

Requires JWT. Downloads the Markdown content of one note owned by the
authenticated user. This is not part of the sync protocol.

Response `200`:

```
Content-Type: text/markdown; charset=utf-8
Content-Disposition: attachment; filename="Meeting.md"
                         filename*=UTF-8''Meeting.md
```

The filename is derived from the note title: path separators, quotes and
characters invalid in filenames are replaced with `-`, while control
characters are removed. `filename*` carries the UTF-8 name for clients that
support RFC 5987; the legacy `filename` parameter remains available. If
nothing remains, `nota` is used. Errors: `400` (missing
`id`), `401`, `404` (not found, owned by another user, or deleted), `405`,
`500`. Since note content is a database column, there is no filesystem path and
no path-traversal risk.

### Health

`GET /healthz` and `GET /health` are equivalent liveness endpoints. They always
return `200` with server metadata and never query the database:

```json
{
  "status": "ok",
  "name": "Scripta Notes Server",
  "version": "2.2.0",
  "architecture": "local-first delta-sync (id-based, last-write-wins, server-stamped cursor)",
  "license": "GPL-3.0",
  "credits": {
    "database": "github.com/tursodatabase/go-libsql",
    "jwt": "github.com/golang-jwt/jwt/v5",
    "security": "golang.org/x/crypto/bcrypt",
    "uuid": "github.com/google/uuid"
  },
  "caps": { "proto": 2 }
}
```

`GET /readyz` is the readiness endpoint. It runs a `PingContext` against the
database with a 2-second timeout and returns `200 {"status":"ready"}` or a
generic `503` without leaking database details. If the timeout expires while
the single connection is in use by a long transaction, it returns
`200 {"status":"ready","busy":true}`: the process is alive and merely busy, so
Docker/orchestrators must not restart it. Docker and Compose use `/readyz` for
their healthcheck (`start-period` 120 s, to survive the first full `VACUUM` on
a large database); raise it further for multi-GB databases. In embedded-replica
mode the ping verifies the local libSQL database only; it does not guarantee
that the remote primary is reachable or synchronized.

## Admin dashboard

Available at `/admin`, protected by a form-based login using `ADMIN_USER` /
`ADMIN_PASS` and a signed `HttpOnly`, `Secure`, `SameSite=Strict` session
cookie (default lifetime 8 hours). Logout is explicit at `/admin/logout`.

The dashboard supports:

- User list with search by username/ID (`?q=`), account status, storage usage
  and rate-limit state.
- **Create user** — 3–64 ASCII username, case-sensitive; password is bcrypt
  hashed immediately and never logged or displayed.
- **Reset password** — overwrites the bcrypt hash and revokes existing tokens.
- **Block / unblock** — blocking takes effect immediately on already-issued
  JWTs (`403 account_blocked`) and revokes active tokens. Unblocking does not
  restore revoked tokens, so the client must log in again.
- **Delete user** — removes the account and, via `ON DELETE CASCADE`, all
  folders, notes and settings; revokes tokens.
- **Global sync rate-limit toggle** — default enabled; per-user exemptions take
  precedence.
- **Per-user rate-limit exemption** — exempt one account from the sync limit.
- **Storage quota** — set a per-account limit in MB (decimal values accepted,
  `0` = unlimited).

The dashboard UI is available in Italian, English and French, with system,
light and dark themes.

All state-changing admin forms are POST-only and protected by a same-origin
check (CSRF defense). Admin pages use a CSP nonce and standard security
headers.

## Data, backups and maintenance

Application metadata is stored in one SQLite/libSQL database in WAL mode. Notes
remain database rows; completed attachment bytes and resumable upload parts are
stored separately under `BLOB_DIR`, using per-user SHA-256 paths. The server:

- purges tombstones 30 days after server acceptance (plus a 5-minute safety
  margin),
- reclaims freed pages with `incremental_vacuum` and truncates the WAL with
  `wal_checkpoint(TRUNCATE)` (local mode only; embedded replicas leave space
  management to the primary),
- prunes expired and revoked tokens and reloads JWT revocations every 30
  seconds.

For a consistent backup, stop the service first and copy the whole data
directory (including any `-wal` and `-shm` files) **together with the `blobs`
folder**, or use SQLite's online backup API for the database and copy `blobs`
while the service is stopped. In Docker both are in the `/data` volume. The
backup must always contain both the database and the matching `blobs` folder. Copying only `app.db` while the server is running can miss WAL
content. Test a restore on a copy before relying on it.

Run a single server process per `BLOB_DIR`: upload/download locks are
process-local, so multiple instances sharing the same blob directory are not
supported.

In embedded-replica mode (`TURSO_SYNC_URL` set), the local file is a replica of
a remote libSQL/Turso primary; local maintenance is skipped to avoid
desynchronizing the replica. Attachments are disabled in this mode because
files on the local disk are not replicated.

## Development

```bash
export GOTOOLCHAIN=go1.26.12
export CGO_ENABLED=1

gofmt -l .
go vet ./...
go test -race -count=1 ./...
go build ./...
```

Regenerate the golden contract fixtures after intentional protocol changes:

```bash
bash scripts/record_golden_contract.sh
```

CI runs on Ubuntu with Go 1.26.12: module verification, tidy check, gofmt, vet,
race tests, and `govulncheck` through `scripts/check-govulncheck.py`.

When using a reverse proxy, allow request bodies of at least 16 MiB for blob
PATCH requests and configure request/read timeouts accordingly. The default
chunk recommendation is 4 MiB: each request stays well below the 100 MB body
limit and the 100-second idle-response window documented for Cloudflare Free.
Also set a hard global body limit at the ingress (for example nginx
`client_max_body_size 128m;` or the equivalent WAF rule) as defense in depth
against oversized requests.
Cloudflare Tunnel needs `TRUSTED_CLIENT_IP_HEADER=cf-connecting-ip`; with
nginx/Caddy, leave it at `none` unless the ingress overwrites the header.

## Security notes

- Access tokens are HS256 JWTs with a mandatory `uid` and expiry. Revocations
  are persisted, so logout, password reset and account deletion survive a
  restart.
- Refresh tokens are opaque, stored only as hashes, single-use, and grouped
  into families. Reuse revokes the whole family.
- `JWT_TTL` cannot exceed the 30-day revocation retention;
  `REFRESH_TOKEN_TTL` is capped at 1 year and `ADMIN_SESSION_TTL` at 7 days.
- `TRUSTED_PROXIES` containing `0.0.0.0/0` or `::/0` logs an explicit
  startup warning: every peer would be trusted to state the client IP.
- Account blocking is checked on every authenticated request, alongside
  revocation and user existence.
- Login, refresh and logout are rate-limited per client IP; sync and ordering
  reset are rate-limited per user.
- Every response carries a server-generated `X-Request-ID`; slow-request logs
  include `req=` so responses can be correlated with logs. Inbound values are
  ignored, preventing log injection or ID spoofing.
- Forwarding headers are trusted only from `TRUSTED_PROXIES`.
- Request bodies are size-limited; sync batches are atomic.
- Authentication and admin actions are audit-logged (event, result, username,
  client IP; never passwords or tokens). Login rate limiting aggregates IPv6
  clients by /64 so address rotation does not bypass it.
- The admin CSRF origin check accepts an `http://` Origin only for loopback
  hosts; other hosts must use `https://`.
- The service does not terminate TLS. Always deploy it behind HTTPS.

## License

GPL-3.0. See [LICENSE](LICENSE).
