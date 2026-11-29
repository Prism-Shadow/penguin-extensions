# Penguin Registry (`cmd/registry`)

Lightweight Go binary serving the PenguinHarness plugin index (`/index/index.json`),
allowlisted release blob accelerator (`/blob/*`), and immutable static landing-page
puller via a single `config.json`.

## Architecture & Guarantees

- **Single authoritative publisher (decoupled from warming):** One background loop
  fetches and strictly validates `index.json` (including explicit empty `[]` deny-all
  generations), persists it durably, and atomically swaps a single `Snapshot` serving
  both `/index/index.json` and `/blob/*` authorization. A separate goroutine warms hot
  blobs and runs GC so revocation polls are never blocked by blob downloads.
- **No allowlist bypass & fail-closed staleness:** Every `/blob/*` request (including
  `/blob/<key>.tgz`) is authorized against the active `Snapshot` before touching disk
  or upstream (`403` for unlisted or revoked entries). If index authority exceeds
  `indexMaxAge`, `/readyz` and `/blob/*` fail closed with `503`.
- **Adaptive bandwidth policy (`golang.org/x/time/rate`):**
  - **Idle / solo large downloads (e.g. 30 GB model binaries):** `rate.Inf` (**unlimited**,
    full line speed). Packages larger than `hotMaxFileBytes` bypass the hot SSD and stream
    cold in O(1) RAM with rolling stall deadlines and direct upstream request cancellation.
  - **Active hot GET bodies:** Only when Go actually writes nonempty `200`/`206` hot
    response body bytes (not `HEAD` or `304`, plus a short monotonic `hotHysteresis`),
    the shared cold `rate.Limiter` yields to `contendedColdBytesPerSec`, then
    automatically restores `rate.Inf`.
  - **Full-object cold delivery:** Hot blobs support `Range`; cold streams deliver full
    objects (`200 OK`, exact `Content-Length`, zero `Content-Encoding`, `application/octet-stream`)
    matching PenguinHarness PR #1952.
- **Graceful shutdown & restarts:** On `SIGTERM`/`SIGINT` (including binary upgrades),
  the server stops accepting new connections immediately and drains in-flight transfers
  for up to `shutdownTimeout` (default `30s`). Long cold downloads still active past
  `shutdownTimeout` will be interrupted and must be retried by the client; schedule
  restarts around active multi-GB transfers if uninterrupted delivery is required.

## Build & Test

```bash
go vet ./...
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/penguin-registry ./cmd/registry
```
