# Penguin Index & Blob Server (`server/`)

A lightweight, zero-dependency Go binary (`penguin-blob-server`) for self-hosting a
PenguinHarness plugin index mirror, release tarball accelerator, and static landing-page
pull syncer on small VPS nodes (including 1 vCPU / 2 GB RAM instances).

## Architecture

- **Single process, background goroutines (`serve`):** Runs the HTTP blob router
  alongside in-process background goroutines for periodic plugin index/hot-blob syncing
  (`PENGUIN_INDEX_SYNC_INTERVAL`, default `10m`) and static landing-page syncing
  (`PENGUIN_LANDING_SYNC_INTERVAL`, default `15m`) — no external cron jobs or shell
  scripts required.
- **Exact allowlist (`index.json`):** Only tarball URLs explicitly listed in the synced
  `index.json` are served. Any unlisted URL returns `403 Forbidden` (never an open proxy).
- **Hot disk (`sync`):** Downloads the latest `N` versions per package under
  `PENGUIN_HOT_MAX_FILE_BYTES` (default `128 MiB`) and `PENGUIN_HOT_DISK_BUDGET_BYTES`
  (default `12 GiB`), resolves GitHub `302` redirects server-side, streams directly to a
  `.tmp` file while hashing `sha512`, and atomically `rename()`s to
  `/blob/<sha512-base64url>.tgz` only after verifying `integrity`.
- **Cold stream (`serve`):** Allowlisted older versions or oversized packages (e.g.
  multi-GB model plugins) stream directly with O(1) memory (`64 KiB` pooled buffers),
  internal HTTPS-only redirect resolution, exact `Content-Length`, no double compression,
  global/per-IP concurrency caps, smooth per-connection rate pacing, and a persistent
  daily egress circuit breaker (`429`/`503` on saturation so clients fall back cleanly).
- **Static landing-page sync (`sync-landing`):** Pulls pre-built static site archives
  (`.tar.gz` with `ETag` `304` skip + optional `.sha256` verification, extracted in pure
  Go with path-traversal protection) or a static git branch (`git ls-remote` SHA
  short-circuit), atomically flips `<landing-root>/current`, and prunes old releases.
- **Static fast path:** Behind Caddy, hot blob hits return a same-origin `302` to
  `/blob/<sha512-base64url>.tgz` so Caddy serves them via kernel `sendfile()` and Linux
  Page Cache with near-zero CPU.

## Routes

| Route                                           | Purpose                                                                             |
| ----------------------------------------------- | ----------------------------------------------------------------------------------- |
| `GET /healthz`, `GET /readyz`                   | JSON status, loaded entry count, active cold streams, daily egress, sync timestamps |
| `GET/HEAD /blob/gh/<path>`                      | Allowlisted mirror for `https://github.com/<path>`                                  |
| `GET/HEAD /blob/npm/<path>`                     | Allowlisted mirror for `https://registry.npmjs.org/<path>`                          |
| `GET/HEAD /blob/mirror/<url>`                   | Allowlisted mirror for any exact indexed `https://` channel URL                     |
| `GET/HEAD /blob/<key>.tgz`                      | Content-addressed verified hot blob (falls back to cold stream if allowlisted)      |
| `GET/HEAD /index/index.json`, `/index/assets/*` | Enabled when `PENGUIN_SERVE_STATIC=true` (standalone / localhost mode)              |

## Quick Local Test

```bash
cd server
go test -race ./...
go build -o bin/penguin-blob-server ./cmd/penguin-blob-server

# Run server with in-process background index & landing sync goroutines on localhost
PENGUIN_DATA_DIR=/tmp/penguin-blob-test \
PENGUIN_SERVE_STATIC=true \
  ./bin/penguin-blob-server serve --listen 127.0.0.1:8787
```

## Static Linux Build

```bash
cd server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o bin/penguin-blob-server ./cmd/penguin-blob-server
```
